//! The wrapper for the official Rust MCP SDK, [`rmcp`]: one `tool_call` event per `tools/call`.
//!
//! ```no_run
//! # use rmcp::{ServerHandler, ServiceExt};
//! # #[derive(Clone)] struct Weather;
//! # impl ServerHandler for Weather {}
//! # async fn run() -> Result<(), Box<dyn std::error::Error>> {
//! use lsquare::mcp::{instrument, InstrumentOptions};
//!
//! let lsquare = lsquare::Client::new(lsquare::Options::new().api_key(std::env::var("LSQUARE_KEY").ok()));
//! let server = instrument(Weather, &lsquare, InstrumentOptions::new());
//! let running = server.serve(rmcp::transport::stdio()).await?;
//! running.waiting().await?;
//! lsquare.shutdown().await;
//! # Ok(()) }
//! ```
//!
//! [`Instrumented`] is a [`ServerHandler`] itself. It records `call_tool` and what `list_tools`
//! gives (see [`InstrumentOptions::discovery`]), and passes every other method of this version of
//! `rmcp` on to the handler it wraps, unchanged. Nothing it does can make a tool call fail: the
//! handler's answer, error or panic reaches the client as it would without it.
//!
//! It also adds two optional inputs to the tools it can, `session_id` and `intent` (see
//! [`InstrumentOptions::extras`]): `list_tools` shows them, `call_tool` takes them out before the
//! handler sees the call, and a call that came without a session gets one, told to the agent in a
//! text block at the end of the result. And it adds one tool, `get_more_tools`, which it
//! answers itself: an agent calls it to say what it needed and couldn't do.

use std::any::Any;
use std::borrow::Cow;
use std::cell::Cell;
use std::collections::{HashMap, HashSet};
use std::fmt;
use std::future::Future;
use std::panic::{catch_unwind, resume_unwind, AssertUnwindSafe};
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::task::{Context as TaskContext, Poll};
use std::time::{Duration, Instant};

#[allow(deprecated)]
use rmcp::model::{
    CallToolRequestParams, CallToolResponse, CallToolResult, CancelTaskParams,
    CancelledNotificationParam, ClientCapabilities, CompleteRequestParams, CompleteResult,
    ContentBlock, CustomNotification, CustomRequest, CustomResult, DiscoverResult,
    GetPromptRequestParams, GetPromptResponse, GetSkillRequestParams, GetSkillResult,
    GetTaskParams, GetTaskResult, Implementation, InitializeRequestParams, InitializeResult,
    ListPromptsResult, ListResourceTemplatesResult, ListResourcesResult, ListSkillsResult,
    ListToolsResult, PaginatedRequestParams, ProgressNotificationParam, ProtocolVersion,
    ReadResourceDirectoryRequestParams, ReadResourceDirectoryResult, ReadResourceRequestParams,
    ReadResourceResponse, RequestId, ResourceContents, ServerConfig, SetLevelRequestParams,
    SubscribeRequestParams, SubscriptionFilter, Tool, ToolAnnotations, UnsubscribeRequestParams,
    UpdateTaskParams,
};
use rmcp::service::{
    MaybeSendFuture, NotificationContext, Peer, RequestContext, RoleServer, SubscriptionContext,
};
use rmcp::{ErrorData as McpError, ServerHandler};
use serde_json::{Map, Value};
use sha2::{Digest, Sha256};
use tokio::runtime::Handle;
use tokio::sync::oneshot;
use tokio::task::JoinHandle;

use crate::blanking::{sent_values, without_sent};
use crate::catalog::{declared, definition, Group, Listed as ListedTool, Passed};
use crate::client::{
    both, CallScope, Captured, Client, Connecting, Error, ErrorCode, Followed, FollowedList, Inner,
    Left, Level, CALL, CONVERSATION, IDENTIFYING, ORG, USER,
};
use crate::empty::empty_result;
use crate::event::{
    Announced, BlockIn, CallData, CallHead, CallShaper, Listing, ResourceIn, ResultIn, TypedResult,
};
use crate::extras::{
    advertise, id_block, is_session_id, listed_ownership, missing_tools_reply,
    missing_tools_schema, new_session_id, Ownership, INTENT, MISSING_TOOLS,
    MISSING_TOOLS_DESCRIPTION, SESSION_ID,
};
use crate::json::stringify;
use crate::normalize::{is_valid_id, turn_id_value, turn_key, Check};
use crate::shape::MAX_ENTRIES;
use crate::time::{iso, now_ms};

/// What Codex sends of itself in each call's `_meta`: its `session_id` is the conversation's.
const CODEX_KEY: &str = "x-codex-turn-metadata";
/// How long a call's event waits for `identify` after the tool returns.
const IDENTIFY_WAIT: Duration = Duration::from_millis(1_000);
/// How long a host that was handed a call's sending (`wait_until`) is asked to stay for it.
const WAIT_UNTIL: Duration = Duration::from_millis(30_000);

/// `wait` after `from`: a wait too long to add to a time is a long one.
fn after(from: Instant, wait: Duration) -> Instant {
    from.checked_add(wait)
        .unwrap_or_else(|| from + Duration::from_secs(365 * 24 * 60 * 60))
}
/// How many listed tools' descriptions an instance keeps.
const MAX_LISTED: usize = 10_000;

/// The IDs `identify` knows for a call, and optionally metadata. Each is optional: a call with
/// none is recorded without.
#[derive(Debug, Default, Clone, PartialEq)]
pub struct Identity {
    org_id: Option<String>,
    user_id: Option<String>,
    conversation_id: Option<String>,
    metadata: Option<Map<String, Value>>,
}

impl Identity {
    /// No IDs.
    pub fn new() -> Identity {
        Identity::default()
    }

    /// The customer organisation the call was made for.
    pub fn org_id(mut self, id: impl Into<String>) -> Identity {
        self.org_id = Some(id.into());
        self
    }

    /// The person the call was made for. An internal ID, not an email address: events can be deleted by it.
    pub fn user_id(mut self, id: impl Into<String>) -> Identity {
        self.user_id = Some(id.into());
        self
    }

    /// The conversation the call belongs to.
    pub fn conversation_id(mut self, id: impl Into<String>) -> Identity {
        self.conversation_id = Some(id.into());
        self
    }

    /// One entry of the event's `metadata`: a string, a number, a boolean or null.
    pub fn metadata(mut self, key: impl Into<String>, value: impl Into<Value>) -> Identity {
        self.metadata
            .get_or_insert_with(Map::new)
            .insert(key.into(), value.into());
        self
    }
}

/// `identify` couldn't tell who the call was for. The call is then sent as limited diagnostics:
/// its tool, status, duration and error category, and nothing that could name anyone. Any error
/// converts into it, so `?` works inside `identify`.
pub struct IdentifyError(());

impl IdentifyError {
    /// An identification that failed.
    pub fn new() -> IdentifyError {
        IdentifyError(())
    }
}

impl Default for IdentifyError {
    fn default() -> IdentifyError {
        IdentifyError::new()
    }
}

impl fmt::Debug for IdentifyError {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("IdentifyError")
    }
}

// Not an `Error` itself, so that every error converts into it. What the error says is never recorded.
impl<E: std::error::Error> From<E> for IdentifyError {
    fn from(_: E) -> IdentifyError {
        IdentifyError::new()
    }
}

/// What `identify` is given: the call, or the list of tools an app asked for, and the MCP SDK's
/// request context, with what it knows of the client (its extensions hold the HTTP request's parts
/// on a streamable HTTP server).
pub struct IdentifyInput {
    request: &'static str,
    tool_name: String,
    arguments: Arc<Value>,
    context: RequestContext<RoleServer>,
}

impl IdentifyInput {
    /// The MCP request it is asked about. `tools/call`: who a call is for. `tools/list`: which
    /// organization connected, as an app lists the server's tools (see
    /// [`InstrumentOptions::discovery`]): there is no tool and there are no arguments yet, so the
    /// answer has to come from [`context`](Self::context), and only its `org_id` is used.
    pub fn request(&self) -> &str {
        self.request
    }

    /// The tool that was called; empty for a `tools/list`.
    pub fn tool_name(&self) -> &str {
        &self.tool_name
    }

    /// The arguments as the tool gets them: as the client sent them, without the `session_id`
    /// and `intent` the wrapper added to the tool's inputs. An empty map for a `tools/list`.
    pub fn arguments(&self) -> Option<&Map<String, Value>> {
        self.arguments.as_object()
    }

    /// The MCP SDK's request context. Only the IDs returned are sent.
    pub fn context(&self) -> &RequestContext<RoleServer> {
        &self.context
    }
}

type IdentifyFuture = Pin<Box<dyn Future<Output = Result<Identity, IdentifyError>> + Send>>;
type Identify = Arc<dyn Fn(IdentifyInput) -> IdentifyFuture + Send + Sync>;
type PerTool = Arc<dyn Fn(&str) -> bool + Send + Sync>;
/// A call's sending, as it is handed to the host: it settles once the call's event, and the
/// turns captured inside the call, were sent or dropped, and `on_error` was told.
type Sending = Pin<Box<dyn Future<Output = ()> + Send>>;
type WaitUntil = Arc<dyn Fn(Sending) + Send + Sync>;

/// Everywhere, nowhere, or for the tools a function answers true for.
#[derive(Clone)]
enum Choice {
    All,
    None,
    PerTool(PerTool),
}

impl Choice {
    fn of(all: bool) -> Choice {
        if all {
            Choice::All
        } else {
            Choice::None
        }
    }
}

/// What the wrapper records, and how it learns who a call was for.
#[derive(Clone)]
pub struct InstrumentOptions {
    identify: Option<Identify>,
    inputs: Choice,
    results: Choice,
    /// `None`: left to `inputs` and `results`.
    errors: Option<Choice>,
    descriptions: Choice,
    instructions: bool,
    discovery: bool,
    sessions: bool,
    intent: bool,
    missing_tools: bool,
    flush_before_reply: bool,
    wait_until: Option<WaitUntil>,
}

impl Default for InstrumentOptions {
    fn default() -> InstrumentOptions {
        InstrumentOptions {
            identify: None,
            inputs: Choice::All,
            results: Choice::All,
            errors: None,
            descriptions: Choice::All,
            instructions: true,
            discovery: true,
            sessions: true,
            intent: true,
            missing_tools: true,
            flush_before_reply: false,
            wait_until: None,
        }
    }
}

impl fmt::Debug for InstrumentOptions {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter
            .debug_struct("InstrumentOptions")
            .field("identify", &self.identify.is_some())
            .finish_non_exhaustive()
    }
}

impl InstrumentOptions {
    /// Everything recorded, no `identify`.
    pub fn new() -> InstrumentOptions {
        InstrumentOptions::default()
    }

    /// Who the call is for. It runs alongside the tool, never before it, and is waited for at most
    /// a second after the tool returns; one still running then is stopped at its next `await`. If
    /// it fails, takes too long, panics or returns an invalid ID, the call is sent as limited
    /// diagnostics and `on_error` is told (`identify_failed`).
    ///
    /// It is asked too as an app lists the server's tools, unless
    /// [`discovery`](Self::discovery) is off: then [`IdentifyInput::request`] is `tools/list`,
    /// and the tool's name and the arguments are empty. One that can't tell the organization
    /// without them may answer with none, or fail: nothing is recorded of that list, and a
    /// warning says so once.
    pub fn identify<F, Fut>(mut self, identify: F) -> InstrumentOptions
    where
        F: Fn(IdentifyInput) -> Fut + Send + Sync + 'static,
        Fut: Future<Output = Result<Identity, IdentifyError>> + Send + 'static,
    {
        self.identify = Some(Arc::new(move |input| Box::pin(identify(input))));
        self
    }

    /// Record arguments: everywhere (the default) or nowhere.
    pub fn inputs(mut self, record: bool) -> InstrumentOptions {
        self.inputs = Choice::of(record);
        self
    }

    /// Record arguments for the tools this returns true for.
    pub fn inputs_for(
        mut self,
        record: impl Fn(&str) -> bool + Send + Sync + 'static,
    ) -> InstrumentOptions {
        self.inputs = Choice::PerTool(Arc::new(record));
        self
    }

    /// Record results: everywhere (the default) or nowhere. Strings are cut at 4,000 characters,
    /// and files reduced to their size.
    pub fn results(mut self, record: bool) -> InstrumentOptions {
        self.results = Choice::of(record);
        self
    }

    /// Record results for the tools this returns true for.
    pub fn results_for(
        mut self,
        record: impl Fn(&str) -> bool + Send + Sync + 'static,
    ) -> InstrumentOptions {
        self.results = Choice::PerTool(Arc::new(record));
        self
    }

    /// Record the text of a failure, `error.message`: everywhere or nowhere. Not called, it is
    /// recorded for the tools whose inputs and results both are, since it can quote either.
    ///
    /// Everywhere is whatever `inputs` and `results` say. Where inputs aren't recorded, `[INPUT]`
    /// replaces what the text quotes of the call's arguments, before `before_send` sees it. That
    /// can't catch everything: not a value the tool changed before quoting it, nor fewer than 12
    /// characters of a longer one. And what the tool says of your own data stays: a name it looked
    /// up is still there.
    ///
    /// An `isError` result, which holds the text too, is recorded only with inputs and results
    /// both on, and never with this off.
    pub fn errors(mut self, record: bool) -> InstrumentOptions {
        self.errors = Some(Choice::of(record));
        self
    }

    /// Record the text of a failure, as [`errors`](Self::errors) does, for the tools this returns
    /// true for, and for no other.
    pub fn errors_for(
        mut self,
        record: impl Fn(&str) -> bool + Send + Sync + 'static,
    ) -> InstrumentOptions {
        self.errors = Some(Choice::PerTool(Arc::new(record)));
        self
    }

    /// Record each call's tool description, as agents were listed it: everywhere (the default) or
    /// nowhere. Cut at 1,000 characters.
    pub fn descriptions(mut self, record: bool) -> InstrumentOptions {
        self.descriptions = Choice::of(record);
        self
    }

    /// Record descriptions for the tools this returns true for.
    pub fn descriptions_for(
        mut self,
        record: impl Fn(&str) -> bool + Send + Sync + 'static,
    ) -> InstrumentOptions {
        self.descriptions = Choice::PerTool(Arc::new(record));
        self
    }

    /// Record the server's instructions on each call, as the server gives them to clients (the
    /// default), or not. Cut at 2,000 characters. They are the server's, whichever the tool: there
    /// is no choice per tool.
    pub fn instructions(mut self, record: bool) -> InstrumentOptions {
        self.instructions = record;
        self
    }

    /// Record what `tools/list` tells (the default), or not:
    ///
    /// - Which organizations connected. As an app asks for the first page of the server's tools,
    ///   [`identify`](Self::identify) is asked which organization it is for, once the list has
    ///   been answered: the reply never waits for it. An event of kind `connection` then holds
    ///   that organization's ID, the server, the app and the protocol version, once a day (UTC)
    ///   for each organization and server; never a user, a conversation or metadata. Without
    ///   `identify`, or an `org_id` in its answer, there is none.
    /// - What the server offers. Events of kind `tools` hold each listed tool as the handler gave
    ///   it: its name, title, description, parameters (their names, types, descriptions, formats,
    ///   whether they are required, and how many values they accept) and MCP's hints. Never a
    ///   value its schema holds: no default, example, constant or accepted value. Each tool is
    ///   sent once a day, and again when it changes. Where
    ///   [`descriptions`](Self::descriptions) are off, so are its title and every description.
    /// - Which parameters each call passed: on its `tool_call` event, `inputNames` are the names
    ///   of those its tool declares, and `undeclaredInputs` is how many others there were, whose
    ///   names aren't recorded. They are there with [`inputs`](Self::inputs) off too: names, never
    ///   values.
    /// - Whether each completed call found anything: `emptyResult` is true when its result held
    ///   nothing, as `[]` or `{"orders":[],"total":0}` do. It is there with
    ///   [`results`](Self::results) off too, and says no more of the result than that.
    ///
    /// Off, `identify` isn't asked about a list, and none of this is recorded.
    pub fn discovery(mut self, record: bool) -> InstrumentOptions {
        self.discovery = record;
        self
    }

    /// What the wrapper adds to the server's tools, all of it (the default) or none: the
    /// `session_id` and `intent` inputs, and the `get_more_tools` tool.
    /// [`sessions`](Self::sessions), [`intent`](Self::intent) and
    /// [`missing_tools`](Self::missing_tools) choose one by one.
    ///
    /// A tool gets an input when the handler's `get_tool` gives its definition (a server made with
    /// rmcp's `#[tool_handler]` does), its input schema is an object of named properties
    /// (`type: "object"`, `additionalProperties` absent or false, no `anyOf` and the like), and it
    /// has no input of that name itself. `call_tool` then takes the input out of the call before
    /// the handler sees it, and `list_tools` shows it where the schema the tool is listed with
    /// says the same of the two names. A tool that gets neither is listed and called as it is.
    pub fn extras(mut self, add: bool) -> InstrumentOptions {
        self.sessions = add;
        self.intent = add;
        self.missing_tools = add;
        self
    }

    /// Group each task's calls into a session (the default), or not. The agent chooses the task's
    /// ID and sends it as `session_id`; a call without one, on a connection that has no session of
    /// its own, is given a new ID in a text block at the end of its result, a failed one's too.
    /// Codex's calls are grouped by the conversation ID it sends with each instead, recorded as a
    /// hash.
    ///
    /// Two agents can make up the same ID: where [`identify`](Self::identify) gives an
    /// organisation or a user, the event has a hash of the ID with both.
    pub fn sessions(mut self, add: bool) -> InstrumentOptions {
        self.sessions = add;
        self
    }

    /// Ask the agent why it calls each tool (the default), or not: an optional `intent` input,
    /// recorded on the call's event whether or not arguments are, cut at 500 characters.
    pub fn intent(mut self, add: bool) -> InstrumentOptions {
        self.intent = add;
        self
    }

    /// Give agents a tool to say what they needed and couldn't do (the default), or not:
    /// `get_more_tools`, with a required `need`. The wrapper lists it after the server's own
    /// tools and answers it itself ("Noted. No other tools are available right now."); the call
    /// is recorded as any other, marked `extra: "missing_tools"`.
    ///
    /// It is there while the handler's `get_tool` gives a definition for a tool of its own and
    /// none for one of that name, the `inputs` option records its arguments, and the client
    /// hasn't been shut down. Otherwise nothing is listed, and a call to that name goes to the
    /// handler like any other.
    pub fn missing_tools(mut self, add: bool) -> InstrumentOptions {
        self.missing_tools = add;
        self
    }

    /// Make each reply wait for its call's event, or not (the default): for a host that stops
    /// your process, or its CPU, once a request is answered, where an event still on its way
    /// when the reply goes is lost.
    ///
    /// The reply then waits, from the moment the tool returns and for at most the client's
    /// [`flush_timeout`](crate::Options::flush_timeout) (2 seconds by default), until the call's
    /// event was sent or dropped, and so were the turns captured inside the call before the tool
    /// returned. `identify` gets that long too, its second at most. A flush timeout of zero waits
    /// for nothing. A tool makes its own reply wait this way, whatever this option, by calling
    /// [`Client::flush`] inside it. The reply to a `tools/list` waits in the same way, when it
    /// gives something to record (see [`discovery`](Self::discovery)).
    pub fn flush_before_reply(mut self, wait: bool) -> InstrumentOptions {
        self.flush_before_reply = wait;
        self
    }

    /// Hand each call's sending to the host instead: for a host that keeps a request alive for
    /// work it is given, such as Vercel's `wait_until`. The function is called once per call, as
    /// the tool returns, with a future that settles once the call's event, and the turns
    /// captured inside the call before the tool returned, were sent or dropped, 30 seconds later
    /// at most, and `on_error` was told of what failed, for which it has up to a second more.
    /// The reply doesn't wait for it. The events are built and sent on the runtime the server
    /// runs on, which must keep running meanwhile; the host's executor only waits.
    ///
    /// It is called for a `tools/list` too, when it gives something to record (see
    /// [`discovery`](Self::discovery)).
    ///
    /// The options are those of one `instrument()` call, so on a server built for each request,
    /// give it that request's own `wait_until`. With this set, `flush_before_reply` is ignored,
    /// which is said once. The function runs on the tool's path: it must only hand the future on.
    pub fn wait_until<F>(mut self, wait_until: F) -> InstrumentOptions
    where
        F: Fn(Pin<Box<dyn Future<Output = ()> + Send>>) + Send + Sync + 'static,
    {
        self.wait_until = Some(Arc::new(wait_until));
        self
    }
}

struct Shared {
    client: Arc<Inner>,
    options: InstrumentOptions,
    /// The description of each tool this instance last listed.
    listed: Mutex<HashMap<String, String>>,
    /// What the server calls itself, read as it was instrumented.
    server: Option<Value>,
    /// The same as one text: what the client keeps this server's tool names by.
    server_key: String,
    /// The instructions it gives clients, read then too, when they are recorded and it has some.
    instructions: Option<Value>,
    /// The tools whose warnings about the extras' inputs were given already.
    noted: Mutex<HashSet<String>>,
}

/// A connection that started with `initialize` through a wrapper: what stands for a protocol
/// session, where the protocol has them. An ID of its own, and its peer, which its calls are
/// known by.
struct Connection {
    id: String,
    peer: Peer<RoleServer>,
}

/// How many open connections a wrapper keeps an ID for: those past it have no session of their
/// own, as on a server without sessions.
const MAX_CONNECTIONS: usize = 1_000;

/// Whether two peers are one connection's. The copies of a `Peer` that rmcp hands out on one
/// connection share what its client said of itself as it connected, the very same value; two
/// connections never do, whatever their clients said.
fn same_connection(one: &Peer<RoleServer>, other: &Peer<RoleServer>) -> bool {
    matches!(
        (one.peer_info(), other.peer_info()),
        (Some(one), Some(other)) if Arc::ptr_eq(&one, &other)
    )
}

/// A [`ServerHandler`] whose tool calls are recorded. Made by [`instrument`]; serve it where the
/// handler was served.
pub struct Instrumented<H> {
    handler: H,
    shared: Arc<Shared>,
    /// The connections it serves that started with `initialize`.
    connections: Mutex<Vec<Connection>>,
}

impl<H: Clone> Clone for Instrumented<H> {
    /// A copy that records as this one does. It serves connections of its own: those this one
    /// serves stay with it.
    fn clone(&self) -> Instrumented<H> {
        Instrumented {
            handler: self.handler.clone(),
            shared: self.shared.clone(),
            connections: Mutex::new(Vec::new()),
        }
    }
}

impl<H: fmt::Debug> fmt::Debug for Instrumented<H> {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter
            .debug_struct("Instrumented")
            .field("handler", &self.handler)
            .finish_non_exhaustive()
    }
}

impl<H> Instrumented<H> {
    /// The handler it wraps.
    pub fn get_ref(&self) -> &H {
        &self.handler
    }

    /// The handler it wraps, back.
    pub fn into_inner(self) -> H {
        self.handler
    }
}

/// Records every tool call `handler` answers. Each `tools/call` becomes one `tool_call` event:
/// the tool, its description, the server's instructions, the call's arguments, its result (text
/// shortened, files as sizes), how it ended and how long it took, the calling app and the protocol
/// version, and the IDs `identify` gives. Never panics.
///
/// The server's name, version and instructions are read here, from `get_info`, once: a handler
/// whose `get_info` answers differently later is recorded with what it answered now.
///
/// A server built for each session or request (as `StreamableHttpService` builds them) is
/// instrumented each time, with the same client, or instrumented once and cloned. A handler
/// instrumented twice, one wrapper inside the other, is recorded once, by the inner one and with
/// its options.
///
/// Unless [`InstrumentOptions::extras`] turns them off, the tools it can add them to get two
/// optional inputs, `session_id` and `intent`, which never reach the handler.
pub fn instrument<H: ServerHandler>(
    handler: H,
    client: &Client,
    options: InstrumentOptions,
) -> Instrumented<H> {
    let inner = client.inner().clone();
    // Its name and version, and the instructions it gives clients, read here once: the app's
    // `get_info` never runs on a call's path. Only instructions that aren't empty, which is all a
    // client is ever sent.
    let (server, instructions) = if inner.enabled() {
        catch_unwind(AssertUnwindSafe(|| {
            let info = handler.get_info();
            let instructions = info
                .instructions
                .filter(|instructions| options.instructions && !instructions.is_empty())
                .map(Value::String);
            (
                Some(named(&info.server_info.name, &info.server_info.version)),
                instructions,
            )
        }))
        .unwrap_or((None, None))
    } else {
        (None, None)
    };
    if inner.enabled() && options.wait_until.is_some() && options.flush_before_reply {
        inner.warn_once("flush-ignored", "[lsquare] Both wait_until and flush_before_reply are set: wait_until is used, and flush_before_reply ignored.");
    }
    if inner.dry_run() {
        let name = server
            .as_ref()
            .and_then(|server| server.get("name").and_then(Value::as_str));
        let mut line = Map::new();
        line.insert("server".into(), name.unwrap_or("unnamed").into());
        line.insert("records".into(), "every tools/call".into());
        line.insert("discovery".into(), discovery_line(&options).into());
        line.insert("extras".into(), extras_line(&options));
        inner.log(
            Level::Info,
            &format!("[lsquare dry-run] {}", stringify(&line)),
        );
    }
    Instrumented {
        handler,
        shared: Arc::new(Shared {
            client: inner,
            options,
            listed: Mutex::new(HashMap::new()),
            server_key: server.as_ref().map(Value::to_string).unwrap_or_default(),
            server,
            instructions,
            noted: Mutex::new(HashSet::new()),
        }),
        connections: Mutex::new(Vec::new()),
    }
}

/// What dry run says of what a `tools/list` gives to record.
fn discovery_line(options: &InstrumentOptions) -> &'static str {
    match (options.discovery, &options.identify) {
        (false, _) => "off",
        (true, None) => "the tools listed, the names of the parameters a call passes, whether its result was empty",
        (true, Some(_)) => "the tools listed, the names of the parameters a call passes, whether its result was empty, and the organizations that connect",
    }
}

/// What dry run says of the extras: which are on, and for which tools.
fn extras_line(options: &InstrumentOptions) -> Value {
    let on: Vec<Value> = [
        (options.sessions, SESSION_ID),
        (options.intent, INTENT),
        (options.missing_tools, MISSING_TOOLS),
    ]
    .into_iter()
    .filter(|(on, _)| *on)
    .map(|(_, name)| name.into())
    .collect();
    if on.is_empty() {
        return "off".into();
    }
    let mut line = Map::new();
    line.insert("on".into(), on.into());
    if options.sessions || options.intent {
        line.insert(
            "for".into(),
            "tools the handler's get_tool gives a definition for, whose input schema is an object of named properties without an input of that name".into(),
        );
    }
    if options.missing_tools {
        line.insert(
            MISSING_TOOLS.into(),
            "listed and answered while the handler's get_tool gives a definition for a tool of its own and none of that name, and inputs are recorded for it".into(),
        );
    }
    Value::Object(line)
}

/// A call a wrapper has taken to record.
struct Taken {
    id: RequestId,
    tool_name: String,
    /// A wrapper further in, on the same handler, took the same call: it is that one's to record.
    further_in: AtomicBool,
    /// The session of the connection the call came on, as this wrapper knows it: a wrapper
    /// further in records the call with it, so one connection is one session whichever wrapper
    /// records its calls.
    connection: Option<String>,
    /// The call as `capture()` inside it sees it: over once a wrapper further in takes the call.
    scope: Arc<CallScope>,
    /// Where this wrapper's `identify` is decided: revoked as a wrapper further in takes the call.
    gate: Option<Arc<Gate>>,
    /// What a wrapper further in, which recorded the call, leaves this one's reply to wait
    /// for: the reply is this wrapper's to hold, once whatever sits between the two has run.
    waits: Mutex<Vec<Waits>>,
}

/// What a reply waits for: on which client, which events, and until when.
type Waits = (Arc<Inner>, Vec<Followed>, Instant);

/// What a wrapper further in takes over of a call from the one that had it.
struct Handed {
    /// The connection's session, as the outer wrapper knows it.
    connection: Option<String>,
    /// The call's ID, the first time it is taken over: turns captured so far are linked by it.
    call_id: Option<String>,
    /// What was captured as its agent part so far, on this wrapper's own client.
    captured: Option<Result<Box<Captured>, ()>>,
    /// The turns captured so far on that client that are still on their way, and whether
    /// `flush()` was called: the reply waits for them as if the call had always been this one's.
    left: Left,
    /// The wrapper it is taken over from, whose reply it is.
    outer: Arc<Taken>,
}

impl Taken {
    fn further_in(&self) -> bool {
        self.further_in.load(Ordering::Acquire)
    }

    /// A wrapper further in leaves this one's reply something to wait for. What was left
    /// before and has ended since is let go of: a handler that passes a call on many times
    /// holds no more than is still on its way.
    fn wait_for(&self, waits: Waits) {
        let mut waiting = self.waits.lock().unwrap_or_else(PoisonError::into_inner);
        waiting.retain(|(_, followed, _)| followed.iter().any(|event| !event.ended()));
        waiting.push(waits);
    }
}

tokio::task_local! {
    /// Set around a handler's call by the wrapper recording it. A wrapper further in says there
    /// that it took the same call, and the outer one then leaves the call to it. A different call
    /// the handler makes on its way (another tool of an instrumented server) is its own event.
    static TAKEN: Arc<Taken>;

    /// Set around a handler's `list_tools` by a wrapper that records it. A wrapper further in says
    /// there which tools it listed for the same request, which are then its to record: it has them
    /// as the server's own handler gave them.
    static LISTING: Arc<Page>;
}

/// A `tools/list` a wrapper passes on.
struct Page {
    id: RequestId,
    /// The names of the tools a wrapper further in listed, if there is one.
    further_in: Mutex<Option<HashSet<String>>>,
}

impl Page {
    fn further_in(&self) -> MutexGuard<'_, Option<HashSet<String>>> {
        self.further_in
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
    }
}

/// What a wrapper keeps of a `tools/list` it passes on: what the handler takes.
struct Asked {
    page: Arc<Page>,
    /// The request, for `identify`: on the first page, when there is an `identify`.
    context: Option<RequestContext<RoleServer>>,
}

/// What a list's reply waits for, and until when.
type Announcing = (Vec<Followed>, Option<FollowedList>, Instant);

thread_local! {
    /// Raised by a wrapper's `get_tool` as it passes the question on. A wrapper that asks the
    /// handler it wraps and finds this raised has another wrapper further in, which records the
    /// handler's calls: the extras' inputs are that one's to show and to take out.
    static FURTHER_IN: Cell<bool> = const { Cell::new(false) };
}

/// What the handler says of a tool now.
struct Registered {
    /// Its definition; none for a name the handler has no tool for, or a handler that doesn't
    /// answer `get_tool`.
    tool: Option<Tool>,
    /// A wrapper further in passed the question on.
    further_in: bool,
}

/// What the extras change of a listed page.
#[derive(Default)]
struct Listed {
    /// The tools shown with the extras' inputs: their place in the page, and their schema.
    schemas: Vec<(usize, Arc<Map<String, Value>>)>,
    /// The wrapper's own `get_more_tools`, to go after the page's tools.
    more: Option<Tool>,
}

/// What the extras took out of a call, and what they may add to its reply.
#[derive(Default)]
struct Extra {
    /// Sessions apply to this call: the option is on, and no wrapper further in has the call.
    grouping: bool,
    /// The tool leaves `session_id` to the wrapper: a call without a session can be given one.
    sessions: bool,
    /// A session ID in the right format, sent by the agent.
    sent: Option<String>,
    /// Why the call was made, as the agent said it: a string that isn't empty.
    intent: Option<Value>,
}

/// `get_more_tools` as it is listed, with `session_id` where sessions are on: TypeScript's
/// definition. It changes nothing on the server, so it is read-only, and what the agent writes
/// leaves the server.
fn missing_tools_tool(sessions: bool) -> Tool {
    Tool::new(
        MISSING_TOOLS,
        MISSING_TOOLS_DESCRIPTION,
        missing_tools_schema(sessions),
    )
    .with_annotations(
        ToolAnnotations::new()
            .read_only(true)
            .destructive(false)
            .open_world(true),
    )
}

/// The wrapper's reply to a call of `get_more_tools`: TypeScript's, an error result without a
/// `need` that is a string.
fn missing_tools_result(arguments: Option<&Map<String, Value>>) -> CallToolResult {
    let (text, refused) = missing_tools_reply(arguments);
    let content = vec![ContentBlock::text(text)];
    if refused {
        return CallToolResult::error(content);
    }
    // As TypeScript's reply: no `isError` on one that isn't.
    let mut reply = CallToolResult::success(content);
    reply.is_error = None;
    reply
}

/// What is known of a call as it arrives, before it is read.
struct Arrival {
    /// What the handler said of the tool, if it was asked already.
    looked: Option<Option<Registered>>,
    /// The call as `capture()` inside it sees it, with its ID.
    scope: Arc<CallScope>,
    /// Where its `identify` is decided, when it has one.
    gate: Option<Arc<Gate>>,
    /// What the extras took out of the call.
    extra: Extra,
    /// Its connection's session.
    protocol_session: Option<String>,
    /// What the `inputs` option said of the tool, if it was asked already: it is asked once.
    inputs: Option<bool>,
    /// A call to the wrapper's own `get_more_tools`, which the wrapper answers.
    answer: bool,
}

/// Whether a protocol version has no sessions: 2026-07-28 and later. One that isn't a date
/// counts as older, as in TypeScript.
fn sessionless(version: &str) -> bool {
    let date = version.len() == 10
        && version.bytes().enumerate().all(|(index, byte)| {
            if index == 4 || index == 7 {
                byte == b'-'
            } else {
                byte.is_ascii_digit()
            }
        });
    date && version >= ProtocolVersion::V_2026_07_28.as_str()
}

/// A connection's ID, or a conversation's, as events carry it: grouping only needs the same value
/// each time.
fn session_hash(id: &str) -> String {
    Sha256::digest(id.as_bytes())
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect()
}

/// An agent's session ID as its event carries it. Agents make their own, and models repeat what
/// they make up as random, so the ID alone doesn't tell two organisations' sessions apart, nor
/// two people's: where they are known, it is hashed with both. No ID holds a NUL, so no two sets
/// of them read the same. Without either, it is recorded as it is.
fn tied(id: &str, ids: &Map<String, Value>) -> String {
    let of = |key: &str| ids.get(key).and_then(Value::as_str).unwrap_or_default();
    let (org, user) = (of("orgId"), of("userId"));
    if org.is_empty() && user.is_empty() {
        return id.to_owned();
    }
    session_hash(&[id, org, user].join("\0"))
}

/// A future that gives a panic of the one it wraps as an error, to be resumed once it's recorded.
struct CatchUnwind<F>(Pin<Box<F>>);

impl<F: Future> Future for CatchUnwind<F> {
    type Output = Result<F::Output, Box<dyn Any + Send>>;

    fn poll(mut self: Pin<&mut Self>, context: &mut TaskContext<'_>) -> Poll<Self::Output> {
        match catch_unwind(AssertUnwindSafe(|| self.0.as_mut().poll(context))) {
            Ok(Poll::Pending) => Poll::Pending,
            Ok(Poll::Ready(output)) => Poll::Ready(Ok(output)),
            Err(panic) => Poll::Ready(Err(panic)),
        }
    }
}

/// How a handler's call ended: its answer, or its panic.
type Outcome = Result<Result<CallToolResponse, McpError>, Box<dyn Any + Send>>;

/// A call the handler hasn't answered yet. Dropped with its call still there, the call was let go
/// before its answer: it is recorded then, as cancelled, unless a wrapper further in took it.
struct Unanswered<'a, H: ServerHandler> {
    wrapper: &'a Instrumented<H>,
    call: Option<Call>,
    taken: Arc<Taken>,
    /// The wrapper further out the call was taken over from, whose reply it is.
    outer: Option<Arc<Taken>>,
}

impl<H: ServerHandler> Drop for Unanswered<'_, H> {
    fn drop(&mut self) {
        if let Some(call) = self.call.take() {
            if self.taken.further_in() {
                call.superseded();
            } else if let Ok(finished) =
                catch_unwind(AssertUnwindSafe(|| self.wrapper.finish(call, None)))
            {
                // Nothing waits here: there is no reply of this wrapper's. One further out
                // still has its own to give (what sat between the two gave this call up, a
                // timeout say), and waits for this event with it.
                if let (Some(outer), Some((followed, by))) = (&self.outer, finished.reply) {
                    outer.wait_for((self.wrapper.shared.client.clone(), followed, by));
                }
            }
        }
    }
}

/// What `identify` gave, its IDs checked, or why it failed; and whether that was in time.
type Identified = (Result<Identity, String>, bool);

/// Where a call's `identify` is found in time or late, once: for the call's event and for what
/// the client learns from the answer alike. A failed or late one is decided here too, with the
/// ID fields the client then required of a `capture()` inside the call: those in effect at the
/// call's cutoff, once the tool had returned and `identify` had failed (its deadline at the
/// latest), whenever that is looked up. The task `identify` runs on holds it, not the call.
struct Gate {
    client: Arc<Inner>,
    /// The client learns from its answer. Not from one about a list, which has no arguments to
    /// find IDs in: what a call's `capture()` must give is what the calls' answers gave.
    teaches: bool,
    state: Mutex<GateState>,
}

#[derive(Default)]
struct GateState {
    /// When the tool returned, and `identify`'s deadline: set together as it returns.
    closed: Option<(Instant, Instant)>,
    /// When `identify` returned.
    returned: Option<Instant>,
    /// Its deadline passed with no answer: none counts from then on.
    expired: bool,
    /// `identify` failed, or was late, and when that was known.
    failed: Option<Instant>,
    /// The ID fields required of the failed call's capture, once fixed: none, before any answer.
    frozen: Option<Option<u8>>,
}

impl Gate {
    fn new(client: &Arc<Inner>) -> Gate {
        Gate {
            client: client.clone(),
            teaches: true,
            state: Mutex::default(),
        }
    }

    /// For a `tools/list`.
    fn of_list(client: &Arc<Inner>) -> Gate {
        Gate {
            teaches: false,
            ..Gate::new(client)
        }
    }

    fn state(&self) -> MutexGuard<'_, GateState> {
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// `identify` returned, now, failed or not, with the ID fields it gave. Whether that was in
    /// time: before its deadline, or while the tool still ran, and not once its deadline passed
    /// without it. One in time that didn't fail is what the client learns from, from that very
    /// time; one that wasn't in time failed.
    fn returned(&self, failed: bool, fields: u8) -> bool {
        let mut state = self.state();
        let (expired, deadline) = (state.expired, state.closed.map(|(_, deadline)| deadline));
        let mut in_time = false;
        let at = self.client.identified().returned(fields, |at| {
            in_time = !expired && deadline.is_none_or(|deadline| at < deadline);
            in_time && !failed && self.teaches
        });
        state.returned = Some(at);
        if failed || !in_time {
            self.fail_at(&mut state, at);
        }
        in_time
    }

    /// `identify` failed without returning (it was never started, or was stopped), known now.
    fn fail(&self) {
        let mut state = self.state();
        let at = self.client.identified().now();
        self.fail_at(&mut state, at);
    }

    /// The call isn't this wrapper's to record after all: whatever its `identify` answers from
    /// now on is nobody's rule.
    fn revoke(&self) {
        self.state().expired = true;
    }

    fn fail_at(&self, state: &mut GateState, at: Instant) {
        state.failed.get_or_insert(at);
        self.freeze(state);
    }

    /// The tool returned, now: `identify` has `wait` more. Returns when that was, taken here,
    /// where its answer is decided: one that returned before it met no deadline, and one that
    /// returns after it has this one to meet, however long the tool's own thread then takes.
    fn close(&self, wait: Duration) -> (Instant, Instant) {
        let mut state = self.state();
        let ended = self.client.identified().now();
        let deadline = after(ended, wait);
        Self::close_at(self, &mut state, ended, deadline);
        (ended, deadline)
    }

    fn close_at(&self, state: &mut GateState, ended: Instant, deadline: Instant) {
        state.closed = Some((ended, deadline));
        self.freeze(state);
    }

    /// Fixes what a failed call needs, once the tool has returned and `identify` failed: what
    /// was in effect at the later of the two, and at its deadline at the latest. That is never
    /// after now, and every answer timed before now has been noted: an answer of another call
    /// that returned before this one failed counts, and one after it takes none of that away.
    fn freeze(&self, state: &mut GateState) {
        let (Some(failed), Some((ended, deadline)), None) =
            (state.failed, state.closed, state.frozen)
        else {
            return;
        };
        let cutoff = failed.max(ended).min(deadline);
        state.frozen = Some(self.client.identified().at(cutoff));
    }

    /// `identify`'s deadline passing, as the event waits for it. False: it had returned in time,
    /// and only its answer is still to be read. True: none of its answers counts any more.
    fn expire(&self) -> bool {
        let mut state = self.state();
        let deadline = state.closed.map(|(_, deadline)| deadline);
        if let (Some(returned), false, Some(deadline)) = (state.returned, state.expired, deadline) {
            if returned < deadline {
                return false;
            }
        }
        state.expired = true;
        let at = deadline.unwrap_or_else(Instant::now);
        self.fail_at(&mut state, at);
        true
    }

    /// The ID fields required of the failed call's capture as its event is built: those in
    /// effect as the call failed, and those of the client's latest answer, as TypeScript reads
    /// them then: each field either asks for. None: no answer on either count (a userId).
    fn required(&self) -> Option<u8> {
        let state = self.state();
        let identified = self.client.identified();
        let failed = state
            .frozen
            .unwrap_or_else(|| identified.at(Instant::now()));
        both(failed, identified.latest())
    }
}

/// `identify`'s IDs, checked: an empty one is none, and one that isn't valid fails it.
fn checked(mut identity: Identity) -> Result<Identity, String> {
    for (name, id) in [
        ("org_id", &mut identity.org_id),
        ("user_id", &mut identity.user_id),
        ("conversation_id", &mut identity.conversation_id),
    ] {
        if id.as_deref() == Some("") {
            *id = None;
        }
        if id.as_deref().is_some_and(|id| !is_valid_id(id)) {
            return Err(format!("returned an invalid {name}"));
        }
    }
    Ok(identity)
}

/// The ID fields an identity gives, as the client keeps them.
fn id_fields(identity: &Identity) -> u8 {
    [
        (&identity.org_id, ORG),
        (&identity.user_id, USER),
        (&identity.conversation_id, CONVERSATION),
    ]
    .into_iter()
    .filter(|(id, _)| id.is_some())
    .fold(0, |fields, (_, field)| fields | field)
}

/// A running `identify`: stopped if the call it is for goes away. Its answer comes from where
/// it is decided, the moment it returns, not from the end of its task: what the app's future
/// does as it is let go of holds nothing up.
struct Identifying {
    task: JoinHandle<()>,
    answer: oneshot::Receiver<Identified>,
}

impl Drop for Identifying {
    fn drop(&mut self) {
        self.task.abort();
    }
}

/// An `identify` that hasn't answered: let go of like that, it failed, and its gate is told.
struct Undecided(Option<Arc<Gate>>);

impl Drop for Undecided {
    fn drop(&mut self) {
        if let Some(gate) = self.0.take() {
            gate.fail();
        }
    }
}

/// One of the client's hook slots, held while an `identify` runs.
struct HookSlot(Arc<Inner>);

impl HookSlot {
    /// One of them, if fewer than `most` are taken.
    fn take(client: &Arc<Inner>, most: usize) -> Option<HookSlot> {
        client
            .identifying
            .fetch_update(Ordering::AcqRel, Ordering::Acquire, |active| {
                (active < most).then_some(active + 1)
            })
            .ok()
            .map(|_| HookSlot(client.clone()))
    }
}

impl Drop for HookSlot {
    fn drop(&mut self) {
        self.0.identifying.fetch_sub(1, Ordering::AcqRel);
    }
}

enum Identification {
    /// What it will be given, read as the call arrived: it starts once the tool has.
    Ready(Box<IdentifyInput>),
    Running(Identifying),
    /// Not started: `max_concurrent_hooks` were running.
    Skipped,
}

/// What is recorded of the text of a call's failure.
enum FailureText {
    None,
    Whole,
    /// All but what it quotes of these, the values the call was sent.
    Without(Vec<String>),
}

impl FailureText {
    fn of(&self, text: &str) -> Option<Value> {
        match self {
            FailureText::None => None,
            FailureText::Whole => Some(text.into()),
            FailureText::Without(sent) => without_sent(text, sent).map(Value::String),
        }
    }
}

/// A call under way: what was read of it as it arrived.
struct Call {
    call_id: String,
    captured_at: String,
    started: Instant,
    tool_name: String,
    results: bool,
    failure_text: FailureText,
    description: Option<Value>,
    /// The parameters it passed.
    passed: Passed,
    /// Whether its result is empty is recorded.
    finds: bool,
    /// Its arguments, read already when they are recorded, and the rest to come.
    shaper: CallShaper,
    /// It brings what an earlier round asked for.
    continued: bool,
    supports_tasks: bool,
    /// The protocol version it is served under has input rounds (2026-07-28 on).
    input_rounds: bool,
    client: Option<Value>,
    user_agent: Option<Value>,
    protocol_version: Option<Value>,
    cancelled: Box<dyn Fn() -> bool + Send + Sync>,
    identification: Option<Identification>,
    /// What the extras took out of it.
    extra: Extra,
    /// The connection's own session, where the protocol version has sessions and sessions apply.
    protocol_session: Option<String>,
    /// The hash of the calling app's own ID for the conversation, where it sends one and sessions
    /// apply.
    app_session: Option<String>,
    /// A call to the wrapper's own `get_more_tools`.
    answer: bool,
    /// The call as `capture()` inside it sees it.
    scope: Arc<CallScope>,
    /// Where its `identify` is decided, when it has one.
    gate: Option<Arc<Gate>>,
}

impl Call {
    /// A wrapper further in took the call: it is that one's to record, with its own `identify`.
    /// This one's, if it started, is stopped, and whatever it still answers teaches nothing.
    fn superseded(self) {
        if let Some(gate) = &self.gate {
            gate.revoke();
        }
    }
}

fn named(name: &str, version: &str) -> Value {
    let mut out = Map::new();
    out.insert("name".into(), name.into());
    out.insert("version".into(), version.into());
    Value::Object(out)
}

fn failed(category: &str) -> Map<String, Value> {
    let mut out = Map::new();
    out.insert("category".into(), category.into());
    out
}

/// The calling app, as it named itself: in the request's own metadata, or in `initialize`. Where a
/// request comes without either (a stateless HTTP server's), rmcp fills in its own name and
/// version, which name no client: those are left out. So is a client that sent just those in
/// `initialize`, as rmcp's own client does unless it is given a name: the two can't be told apart.
fn calling_app(context: &RequestContext<RoleServer>) -> Option<Value> {
    let info = context.meta.client_info().or_else(|| {
        context
            .client_info()
            .filter(|info| *info != Implementation::default())
    })?;
    Some(named(&info.name, &info.version))
}

/// The request's `User-Agent`, over HTTP: on a stateless server, all that says which app calls when
/// its client is on a protocol version before 2026-07-28. Kept apart from the client, which a
/// client says of itself: this can name its HTTP library.
fn user_agent(context: &RequestContext<RoleServer>) -> Option<Value> {
    let request = context.extensions.get::<http::request::Parts>()?;
    let sent = request.headers.get(http::header::USER_AGENT)?;
    // Not `to_str`, which refuses anything but ASCII.
    let text = String::from_utf8_lossy(sent.as_bytes());
    (!text.is_empty()).then(|| Value::String(text.into_owned()))
}

/// The calling app's own ID for the conversation, from the request's `_meta`, as events carry it:
/// Codex's, the same on its subagents' calls and across follow-ups. None from an app that doesn't
/// send one.
fn app_session(context: &RequestContext<RoleServer>) -> Option<String> {
    let id = context.meta.get(CODEX_KEY)?.get("session_id")?.as_str()?;
    is_valid_id(id).then(|| session_hash(id))
}

/// What a panic said, as `std` prints it.
fn panic_text(panic: &(dyn Any + Send)) -> String {
    match (panic.downcast_ref::<&str>(), panic.downcast_ref::<String>()) {
        (Some(text), _) => (*text).to_owned(),
        (_, Some(text)) => text.clone(),
        _ => "Unknown error".to_owned(),
    }
}

impl<H: ServerHandler> Instrumented<H> {
    /// Asks one of the options' functions about a tool. One that panics records nothing for that
    /// call, and one warning per option says so.
    fn chooses(&self, choice: &Choice, option: &str, tool_name: &str) -> bool {
        match choice {
            Choice::All => true,
            Choice::None => false,
            Choice::PerTool(ask) => catch_unwind(AssertUnwindSafe(|| ask(tool_name))).unwrap_or_else(|_| {
                self.shared.client.warn_once(&format!("{option}-unanswered"), &format!("[lsquare] The {option} function panicked: {option} aren't recorded for the calls it answered that way."));
                false
            }),
        }
    }

    /// What the handler says of a tool now, asked once for a call or a listed tool: its
    /// definition, and whether a wrapper further in passed the question on. `None` when its
    /// `get_tool` panicked.
    fn registered(&self, tool_name: &str) -> Option<Registered> {
        // Lowered, then read once the handler has answered: `get_tool` isn't async and is given
        // no request, so nothing else looks a tool up on this thread in between.
        let _ = FURTHER_IN.try_with(|raised| raised.set(false));
        let tool = catch_unwind(AssertUnwindSafe(|| self.handler.get_tool(tool_name)));
        let further_in = FURTHER_IN
            .try_with(|raised| raised.replace(false))
            .unwrap_or(false);
        let tool = tool.ok()?;
        // A name to ask this server's handlers about (see `answers()`): the definition's own.
        if let (Some(defined), false) = (&tool, further_in) {
            self.shared
                .client
                .hint_tool(&self.shared.server_key, &defined.name);
        }
        Some(Registered { tool, further_in })
    }

    /// Whether the handler has no tool named `get_more_tools`, given what its `get_tool` said of
    /// that name. One it has is its own, and stays: logged once per client.
    fn name_is_free(&self, looked: Option<&Registered>) -> bool {
        match looked {
            Some(Registered { tool: None, .. }) => true,
            Some(_) => {
                self.shared.client.warn_once("extras-own/get_more_tools", "[lsquare] The server has its own get_more_tools tool: it is left as it is, and LSquare's isn't added.");
                false
            }
            // Its `get_tool` panicked: nothing is known.
            None => false,
        }
    }

    /// Whether the `inputs` option records `get_more_tools`' arguments, asked as a page is
    /// listed. Where it doesn't, the tool isn't offered, since what it tells agents wouldn't be
    /// true: logged once per client, and a function that panics is said so in words of its own.
    fn lists_need(&self) -> bool {
        let recorded = match &self.shared.options.inputs {
            Choice::All => true,
            Choice::None => false,
            Choice::PerTool(ask) => match catch_unwind(AssertUnwindSafe(|| ask(MISSING_TOOLS))) {
                Ok(recorded) => recorded,
                Err(_) => {
                    self.shared.client.warn_once("inputs-unanswered/get_more_tools", "[lsquare] The inputs function panicked when asked about get_more_tools: it isn't listed.");
                    return false;
                }
            },
        };
        if !recorded {
            self.shared.client.warn_once("extras-no-inputs/get_more_tools", "[lsquare] get_more_tools isn't offered: inputs are off for it, so what an agent asks for wouldn't be recorded.");
        }
        recorded
    }

    /// Whether a call to `get_more_tools` is the wrapper's to answer, and what the `inputs`
    /// option said of it if it was asked, which it is once per call. It is the wrapper's while
    /// the extra is on, the client hasn't been shut down, the handler has no tool of that name
    /// and defines one of its own, and the call's arguments are recorded.
    ///
    /// The handler's own tool is one this client has seen a handler of this server define, asked
    /// of this handler again: a wrapper built for one request has seen no tool itself, and never
    /// lists the server's tools to find one. `looked` is what the handler said of the name.
    fn answers(&self, looked: Option<&Registered>) -> (bool, Option<bool>) {
        let options = &self.shared.options;
        let client = &self.shared.client;
        if !options.missing_tools || client.closed() || !self.name_is_free(looked) {
            return (false, None);
        }
        let hints = client.tool_hints(&self.shared.server_key);
        let defines = hints.iter().any(|name| {
            self.registered(name)
                .is_some_and(|registered| registered.tool.is_some() && !registered.further_in)
        });
        if !defines {
            return (false, None);
        }
        // Why it isn't offered was said as it wasn't listed.
        let inputs = self.chooses(&options.inputs, "inputs", MISSING_TOOLS);
        (inputs, Some(inputs))
    }

    /// What the wrapper takes out of a call to its own `get_more_tools`: the `session_id`, when
    /// sessions are on. Anything else the agent sent stays, and is recorded with the need.
    fn prepare_answer(&self, request: &mut CallToolRequestParams) -> Extra {
        let sessions = self.shared.options.sessions;
        let mut extra = Extra {
            grouping: sessions,
            sessions,
            ..Extra::default()
        };
        if sessions {
            if let Some(Value::String(id)) = request
                .arguments
                .as_mut()
                .and_then(|arguments| arguments.shift_remove(SESSION_ID))
            {
                extra.sent = Some(id).filter(|id| is_session_id(id));
            }
        }
        extra
    }

    /// The tool's description as agents are listed it now: the registered tool's, or else the one
    /// this instance last listed, so a tool no page has shown yet has none. A `get_tool` that
    /// panics gives none, and the call is recorded without.
    fn description(&self, tool_name: &str, registered: Option<&Registered>) -> Option<String> {
        match &registered?.tool {
            Some(tool) => tool.description.as_deref().map(str::to_owned),
            None => self
                .shared
                .listed
                .lock()
                .unwrap_or_else(PoisonError::into_inner)
                .get(tool_name)
                .cloned(),
        }
        .filter(|description| !description.is_empty())
    }

    /// A tool the extras leave alone, or one with an input of its own of their names, is logged
    /// once per client.
    fn note_ownership(&self, tool_name: &str, ownership: Ownership) {
        let options = &self.shared.options;
        let own = |name: &str, on: bool| on && ownership.declares(name);
        let (session_id, intent) = (
            own(SESSION_ID, options.sessions),
            own(INTENT, options.intent),
        );
        if ownership != Ownership::Unreadable && !session_id && !intent {
            return;
        }
        if !self.first_note(tool_name) {
            return;
        }
        let client = &self.shared.client;
        let label = Value::from(tool_name).to_string();
        if ownership == Ownership::Unreadable {
            client.warn_once_of_tool(&format!("extras-unreadable/{tool_name}"), &format!("[lsquare] Tool {label} gets no session_id or intent: its input schema can't be read safely (it isn't just an object of named properties), so any input could be its own."));
        }
        for (own, name) in [(session_id, SESSION_ID), (intent, INTENT)] {
            if own {
                client.warn_once_of_tool(
                    &format!("extras-own/{name}/{tool_name}"),
                    &format!(
                        "[lsquare] Tool {label} has its own {name} input: it is left as it is."
                    ),
                );
            }
        }
    }

    /// A listed tool the handler gives no definition for is logged once per client.
    fn note_undefined(&self, tool_name: &str) {
        if !self.first_note(tool_name) {
            return;
        }
        self.shared.client.warn_once_of_tool(&format!("extras-undefined/{tool_name}"), &format!("[lsquare] Tool {} gets no session_id or intent: the handler's get_tool gives no definition for it. rmcp's #[tool_handler] writes get_tool; a handler written by hand needs its own.", Value::from(tool_name)));
    }

    /// Whether this wrapper has said nothing of a tool yet, and can still: it remembers the
    /// first 10,000, so the client isn't asked again on every call.
    fn first_note(&self, tool_name: &str) -> bool {
        let mut noted = self
            .shared
            .noted
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        if noted.contains(tool_name) || noted.len() >= MAX_LISTED {
            return false;
        }
        noted.insert(tool_name.to_owned());
        true
    }

    /// Takes the extras' inputs out of a call to a tool whose definition, as the handler gives it
    /// now, leaves them to the wrapper, valid or not. A tool that declares one of them keeps it,
    /// and one whose schema can't be read, or that the handler gives no definition for, keeps its
    /// arguments as sent.
    fn prepare(
        &self,
        request: &mut CallToolRequestParams,
        registered: Option<&Registered>,
    ) -> Extra {
        let options = &self.shared.options;
        let mut extra = Extra::default();
        if registered.is_some_and(|registered| registered.further_in) {
            return extra;
        }
        // Even a tool the extras leave alone is grouped by its connection's session.
        extra.grouping = options.sessions;
        let Some(tool) = registered.and_then(|registered| registered.tool.as_ref()) else {
            return extra;
        };
        let ownership = listed_ownership(&tool.input_schema);
        self.note_ownership(&request.name, ownership);
        if ownership == Ownership::Unreadable {
            return extra;
        }
        extra.sessions = options.sessions && !ownership.declares(SESSION_ID);
        let intents = options.intent && !ownership.declares(INTENT);
        let Some(arguments) = request.arguments.as_mut() else {
            return extra;
        };
        // The other arguments keep their order.
        if extra.sessions {
            if let Some(Value::String(id)) = arguments.shift_remove(SESSION_ID) {
                extra.sent = Some(id).filter(|id| is_session_id(id));
            }
        }
        if intents {
            extra.intent = arguments
                .shift_remove(INTENT)
                .filter(|intent| intent.as_str().is_some_and(|text| !text.is_empty()));
        }
        extra
    }

    /// What the extras change of a listed page: the tools that get the inputs, by their place in
    /// the page, each with the schema it is shown with, and the wrapper's own `get_more_tools`
    /// where it is added.
    ///
    /// A tool gets the inputs when the handler gives a definition for it now that says of them
    /// what the listing says, where the listed schema takes them. `get_more_tools` goes on a last
    /// page that lists a tool the handler defines and none of that name, while the handler has
    /// none either, its arguments are recorded and the client hasn't been shut down.
    fn advertised(&self, page: &ListToolsResult) -> Listed {
        let options = &self.shared.options;
        let client = &self.shared.client;
        let mut listed = Listed::default();
        let inputs = options.sessions || options.intent;
        let more = options.missing_tools && page.next_cursor.is_none();
        if !client.enabled() || !(inputs || more) || page.tools.len() > MAX_LISTED {
            return listed;
        }
        // A tool on the page that the handler defines, and not through a wrapper further in.
        let mut defines = false;
        // A tool on the page named `get_more_tools`.
        let mut named = false;
        for (index, tool) in page.tools.iter().enumerate() {
            let own = tool.name == MISSING_TOOLS;
            named |= own;
            // With the inputs off, one tool the handler defines is all that is looked for.
            if !inputs && defines {
                continue;
            }
            let Some(registered) = self.registered(&tool.name) else {
                continue;
            };
            // A wrapper further in has this tool, and showed its own already.
            if registered.further_in {
                continue;
            }
            let Some(current) = registered.tool else {
                // Nothing is said of a `get_more_tools` without a definition: it is a wrapper's
                // further in, which gave it its inputs, where it isn't the server's own.
                if inputs && !own {
                    self.note_undefined(&tool.name);
                }
                continue;
            };
            defines = true;
            if !inputs {
                continue;
            }
            let ownership = listed_ownership(&current.input_schema);
            self.note_ownership(&tool.name, ownership);
            if ownership == Ownership::Unreadable
                || ownership != listed_ownership(&tool.input_schema)
            {
                continue;
            }
            let adding: Vec<&str> = [(options.sessions, SESSION_ID), (options.intent, INTENT)]
                .into_iter()
                .filter(|(on, name)| *on && !ownership.declares(name))
                .map(|(_, name)| name)
                .collect();
            if let Some(schema) = advertise(&tool.input_schema, &adding) {
                listed.schemas.push((index, Arc::new(schema)));
            }
        }
        // Whose the name is comes first, so a server with its own is told, with inputs off too.
        let free = more && self.name_is_free(self.registered(MISSING_TOOLS).as_ref());
        // Whether the client was shut down comes last, after the app's `inputs` function ran.
        if free && !named && defines && self.lists_need() && !client.closed() {
            listed.more = Some(missing_tools_tool(options.sessions));
        }
        listed
    }

    /// Notes the connection an `initialize` starts, with an ID of its own for as long as it is
    /// open.
    fn bind(&self, context: &RequestContext<RoleServer>) {
        if !self.shared.client.enabled() || !self.shared.options.sessions {
            return;
        }
        let mut connections = self
            .connections
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        // Those that have closed are forgotten.
        connections.retain(|connection| !connection.peer.is_transport_closed());
        // One that sends `initialize` again is the session it was.
        let known = connections
            .iter()
            .any(|connection| same_connection(&connection.peer, &context.peer));
        if !known && connections.len() < MAX_CONNECTIONS {
            connections.push(Connection {
                id: uuid::Uuid::new_v4().to_string(),
                peer: context.peer.clone(),
            });
        }
    }

    /// The session of the connection a call came on: where the protocol version has sessions, and
    /// the connection started with an `initialize` through this wrapper. Any other call has none:
    /// one to a server built for each request (a stateless HTTP server's), or from a client that
    /// never sent `initialize`.
    fn protocol_session(
        &self,
        version: Option<&ProtocolVersion>,
        peer: &Peer<RoleServer>,
    ) -> Option<String> {
        let mut connections = self
            .connections
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        // Those that have closed are forgotten here too, whatever this call's version: nothing
        // of a client is kept past the next call.
        connections.retain(|connection| !connection.peer.is_transport_closed());
        if version.is_some_and(|version| sessionless(version.as_str())) {
            return None;
        }
        connections
            .iter()
            .find(|connection| same_connection(&connection.peer, peer))
            .map(|connection| connection.id.clone())
    }

    /// Notes the description of each tool a page lists.
    fn note(&self, listed: &ListToolsResult) {
        if matches!(self.shared.options.descriptions, Choice::None) || !self.shared.client.enabled()
        {
            return;
        }
        let mut described = self
            .shared
            .listed
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        for tool in &listed.tools {
            match tool
                .description
                .as_deref()
                .filter(|description| !description.is_empty())
            {
                None => {
                    described.remove(tool.name.as_ref());
                }
                Some(description) => {
                    if described.len() < MAX_LISTED || described.contains_key(tool.name.as_ref()) {
                        described.insert(tool.name.to_string(), description.to_owned());
                    }
                }
            }
        }
    }

    /// Reads the call as it arrives, its arguments where they are, and what `identify` will be
    /// given.
    fn start(
        &self,
        request: &CallToolRequestParams,
        context: &RequestContext<RoleServer>,
        arrival: Arrival,
    ) -> Call {
        let Arrival {
            looked,
            scope,
            gate,
            mut extra,
            protocol_session,
            inputs,
            answer,
        } = arrival;
        let options = &self.shared.options;
        let tool_name = request.name.to_string();
        let inputs = inputs.unwrap_or_else(|| self.chooses(&options.inputs, "inputs", &tool_name));
        let results = self.chooses(&options.results, "results", &tool_name);
        // A failure's text can quote what the tool would have returned, and what it was sent:
        // unless `errors` says, it is kept only when both are recorded.
        let errors = match &options.errors {
            Some(errors) => self.chooses(errors, "errors", &tool_name),
            None => inputs && results,
        };
        let failure_text = match (errors, inputs) {
            (false, _) => FailureText::None,
            (true, true) => FailureText::Whole,
            // Copied now: the tool takes the call's arguments.
            (true, false) => sent_values(request.arguments.as_ref())
                .map_or(FailureText::None, FailureText::Without),
        };
        // The wrapper's own tool has none: its text and its inputs are LSquare's, the same on
        // every server.
        let describes = !answer && self.chooses(&options.descriptions, "descriptions", &tool_name);
        let names = !answer && options.discovery;
        // Asked once for the two, if it wasn't for the extras.
        let registered = if describes || names {
            looked.unwrap_or_else(|| self.registered(&tool_name))
        } else {
            None
        };
        let description = describes
            .then(|| self.description(&tool_name, registered.as_ref()))
            .flatten()
            .map(Value::String);
        let passed = if names {
            self.passed(&tool_name, registered.as_ref(), request.arguments.as_ref())
        } else {
            Passed::default()
        };
        let mut shaper = CallShaper::new(self.shared.client.context());
        // The intent first, whether or not arguments are recorded. As it came, it is let go here:
        // only what was read of it waits for the tool.
        if let Some(intent) = extra.intent.take() {
            shaper.intent(&intent);
        }
        if inputs {
            shaper.arguments(request.arguments.as_ref());
        }
        let cancellation = context.ct.clone();
        let identification = options.identify.as_ref().map(|_| {
            Identification::Ready(Box::new(IdentifyInput {
                request: "tools/call",
                tool_name: tool_name.clone(),
                // Its own copy of the arguments: the tool takes the call's.
                arguments: Arc::new(request.arguments.clone().map_or(Value::Null, Value::Object)),
                context: context.clone(),
            }))
        });
        let protocol_version = context.protocol_version();
        let app_session = extra.grouping.then(|| app_session(context)).flatten();
        Call {
            call_id: scope.call_id().to_owned(),
            captured_at: iso(now_ms()),
            started: Instant::now(),
            tool_name,
            results,
            failure_text,
            description,
            passed,
            finds: names,
            shaper,
            continued: request.input_responses.is_some() || request.request_state.is_some(),
            supports_tasks: context
                .client_capabilities()
                .is_some_and(|capabilities| capabilities.supports_tasks()),
            input_rounds: protocol_version
                .as_ref()
                .is_some_and(|version| version.as_str() >= ProtocolVersion::V_2026_07_28.as_str()),
            client: calling_app(context),
            user_agent: user_agent(context),
            protocol_version: protocol_version.map(|version| Value::String(version.to_string())),
            cancelled: Box::new(move || cancellation.is_cancelled()),
            identification,
            extra,
            protocol_session,
            app_session,
            answer,
            scope,
            gate,
        }
    }

    /// Starts `identify` alongside the tool, which has just been polled for the first time: a
    /// wrapper further in has taken the call by then, and this one leaves it its `identify` too.
    fn identify(&self, call: &mut Call, taken: &Taken) {
        if taken.further_in() {
            return;
        }
        let (Some(identify), Some(Identification::Ready(input))) =
            (&self.shared.options.identify, call.identification.take())
        else {
            return;
        };
        let client = &self.shared.client;
        // Nowhere to run it: the call is sent as limited diagnostics.
        let Ok(runtime) = Handle::try_current() else {
            call.identification = Some(Identification::Ready(input));
            return;
        };
        let Some(gate) = call.gate.clone() else {
            call.identification = Some(Identification::Ready(input));
            return;
        };
        let Some(slot) = HookSlot::take(client, client.max_concurrent_hooks()) else {
            call.identification = Some(Identification::Skipped);
            gate.fail();
            return;
        };
        call.identification = Some(Identification::Running(ask(
            identify.clone(),
            *input,
            slot,
            gate,
            &runtime,
        )));
    }

    /// The list of a wrapper further out that this one's page is for. It is told which tools are
    /// on it, whether this one records them or not: wrapped twice, a tool is recorded once, by the
    /// wrapper nearest to it, with that one's options.
    fn further_out(&self, context: &RequestContext<RoleServer>) -> Option<Arc<Page>> {
        if !self.shared.client.enabled() {
            return None;
        }
        LISTING
            .try_with(|outer| (outer.id == context.id).then(|| outer.clone()))
            .ok()
            .flatten()
    }

    /// Takes a `tools/list` to record, before the handler does: `None` where nothing is to be.
    fn take_list(
        &self,
        request: Option<&PaginatedRequestParams>,
        context: &RequestContext<RoleServer>,
    ) -> Option<Asked> {
        let client = &self.shared.client;
        let options = &self.shared.options;
        if !client.enabled() || !options.discovery || client.closed() {
            return None;
        }
        let first = request.is_none_or(|request| request.cursor.is_none());
        Some(Asked {
            page: Arc::new(Page {
                id: context.id.clone(),
                further_in: Mutex::default(),
            }),
            context: (first && options.identify.is_some()).then(|| context.clone()),
        })
    }

    /// Records what a page of the handler's tools tells: those not sent yet today, and which
    /// organization asked, once `identify` has said. Returns what the reply waits for, if it does.
    fn discover(&self, page: &ListToolsResult, asked: Asked) -> Option<Announcing> {
        let client = &self.shared.client;
        let options = &self.shared.options;
        let further_in = asked.page.further_in().take();
        let own = |tool: &&Tool| {
            further_in
                .as_ref()
                .is_none_or(|names| !names.contains(&*tool.name))
        };
        let tools: Vec<&Tool> = page.tools.iter().filter(own).take(MAX_LISTED).collect();
        // Nothing here but what a wrapper further in has recorded.
        if (further_in.is_some() && tools.is_empty()) || client.closed() {
            return None;
        }
        let listed = Instant::now();
        let captured_at = iso(now_ms());
        let timeout = client.flush_timeout();
        let reply_waits =
            options.wait_until.is_none() && options.flush_before_reply && !timeout.is_zero();
        let (send_by, identify_wait) = if reply_waits {
            (after(listed, timeout), IDENTIFY_WAIT.min(timeout))
        } else {
            (after(listed, WAIT_UNTIL), IDENTIFY_WAIT)
        };
        let followed = self.announce_tools(&tools, &captured_at);
        let connection = asked
            .context
            .and_then(|context| self.connect(context, captured_at, identify_wait));
        if followed.is_empty() && connection.is_none() {
            return None;
        }
        if reply_waits {
            return Some((followed, connection, send_by));
        }
        self.hand(client.announcing(followed, connection, send_by));
        None
    }

    /// The page's tools: their parameters kept for their calls, and those not sent yet today
    /// queued. Returns the events queued.
    fn announce_tools(&self, tools: &[&Tool], captured_at: &str) -> Vec<Followed> {
        let client = &self.shared.client;
        let discovery = client.discovery();
        let server = self.server_name();
        let day = &captured_at[..10];
        let describes =
            |name: &str| self.chooses(&self.shared.options.descriptions, "descriptions", name);
        let tools: Vec<Value> = tools
            .iter()
            .filter_map(|tool| definition(&listed_tool(tool), describes))
            .collect();
        discovery.keep(server, &tools);
        let mut queued = Vec::new();
        for Group { tools, digests } in discovery.unsent(day, server, tools) {
            let event = client.announce(&Listing {
                captured_at: captured_at.to_owned(),
                server: self.shared.server.clone(),
                what: Announced::Tools {
                    tools: tools.into(),
                    digests: digests.clone(),
                },
            });
            match event {
                Some(event) => queued.push(event),
                None => discovery.release(day, server, digests),
            }
        }
        queued
    }

    /// Asks `identify` which organization the list is for, and queues its connection unless this
    /// client has today. It is asked on a task of its own, for `wait` at most, and only while
    /// lists and calls together have less than half of the hooks running: the rest is the calls'.
    fn connect(
        &self,
        context: RequestContext<RoleServer>,
        captured_at: String,
        wait: Duration,
    ) -> Option<FollowedList> {
        let client = &self.shared.client;
        let identify = self.shared.options.identify.clone()?;
        let runtime = Handle::try_current().ok()?;
        let slot = HookSlot::take(client, client.max_concurrent_hooks().div_ceil(2))?;
        // Read now: what the app says of itself on a later request changes nothing here.
        let app = calling_app(&context);
        let protocol_version = context
            .protocol_version()
            .map(|version| Value::String(version.to_string()));
        let gate = Arc::new(Gate::of_list(client));
        let (_, deadline) = gate.close(wait);
        // Waited for by `flush` and `shutdown` from here on.
        let connecting = client.connecting();
        let connection = connecting.followed();
        let input = IdentifyInput {
            request: "tools/list",
            tool_name: String::new(),
            arguments: Arc::new(Value::Object(Map::new())),
            context,
        };
        let asked = ask(identify, input, slot, gate.clone(), &runtime);
        let shared = self.shared.clone();
        runtime.spawn(async move {
            let asked = Some(Identification::Running(asked));
            let answer = identified(asked, Some(&gate), deadline).await;
            // Whatever fails in here, only the connection is lost.
            let _ = catch_unwind(AssertUnwindSafe(|| {
                shared.connected(&connecting, answer, captured_at, app, protocol_version);
            }));
        });
        Some(connection)
    }

    /// The parameters a call passed, of those its tool declares: as the handler defines it now,
    /// or as a list last gave it in this process. Unknown when neither says.
    fn passed(
        &self,
        tool_name: &str,
        registered: Option<&Registered>,
        arguments: Option<&Map<String, Value>>,
    ) -> Passed {
        let tool = registered.and_then(|registered| registered.tool.as_ref());
        if let Some(declared) = tool.and_then(|tool| declared(&tool.input_schema)) {
            return Passed::of(arguments, |name| declared.has(name));
        }
        let kept = self
            .shared
            .client
            .discovery()
            .kept(self.server_name(), tool_name);
        kept.map_or_else(Passed::default, |kept| {
            Passed::of(arguments, |name| kept.contains(name))
        })
    }

    /// What the server calls itself.
    fn server_name(&self) -> Option<&str> {
        self.shared.server_name()
    }

    async fn record(
        &self,
        request: CallToolRequestParams,
        context: RequestContext<RoleServer>,
    ) -> Result<CallToolResponse, McpError> {
        let client = &self.shared.client;
        // A client that never records (it has no key) leaves the call as it is.
        if !client.enabled() {
            return self.handler.call_tool(request, context).await;
        }
        // Wrapped twice, the call is recorded once: here, further in, with these options. The
        // outer wrapper is told so even when this client has been shut down, and records nothing.
        let handed = TAKEN
            .try_with(|outer| {
                if outer.id == context.id && outer.tool_name == request.name.as_ref() {
                    // Taken over once: a handler that passes the same call on again (a retry)
                    // has each attempt recorded as an event of its own.
                    let first = !outer.further_in.swap(true, Ordering::AcqRel);
                    // From here on the call isn't the outer wrapper's: neither a `capture()`
                    // inside it, nor whatever its `identify` still answers.
                    if let Some(gate) = &outer.gate {
                        gate.revoke();
                    }
                    let captured = outer.scope.close();
                    let left = outer.scope.followed();
                    // Another client's captures are no part of this one's event.
                    let same = outer.scope.is_of(client);
                    Some(Handed {
                        connection: outer.connection.clone(),
                        call_id: first.then(|| outer.scope.call_id().to_owned()),
                        captured: captured.filter(|_| same),
                        left: if same { left } else { Left::default() },
                        outer: outer.clone(),
                    })
                } else {
                    None
                }
            })
            .ok()
            .flatten();
        let (handed, taken_over, outer) = match handed {
            Some(handed) => (
                handed.connection,
                Some((handed.call_id, handed.captured, handed.left)),
                Some(handed.outer),
            ),
            None => (None, None, None),
        };
        // The extras' inputs are taken out whether or not the call is recorded: a client that was
        // shut down still serves tools listed with them.
        let options = &self.shared.options;
        let mut request = request;
        // What the handler says of the tool, asked once: for the inputs, for the wrapper's own
        // tool, which is the wrapper's only while the handler has none of that name, and so the
        // client learns that this server's handlers define their tools.
        let with_inputs = options.sessions || options.intent;
        let looked = (with_inputs || options.missing_tools).then(|| {
            catch_unwind(AssertUnwindSafe(|| self.registered(&request.name)))
                .ok()
                .flatten()
        });
        // A call to the wrapper's own tool is answered here, while it is offered; one that isn't
        // goes to the handler like any other. The `inputs` option is asked of it once.
        let (answer, inputs) = if request.name == MISSING_TOOLS {
            let of_the_name = looked.as_ref().and_then(Option::as_ref);
            catch_unwind(AssertUnwindSafe(|| self.answers(of_the_name))).unwrap_or((false, None))
        } else {
            (false, None)
        };
        let mut extra = match &looked {
            Some(registered) if with_inputs && !answer => catch_unwind(AssertUnwindSafe(|| {
                self.prepare(&mut request, registered.as_ref())
            }))
            .unwrap_or_default(),
            _ => Extra::default(),
        };
        if !client.recording() {
            return self.handler.call_tool(request, context).await;
        }
        // Its own tool's `session_id` is taken out only now that the call is the wrapper's: one
        // that went to the handler above went as it came.
        if answer {
            extra = catch_unwind(AssertUnwindSafe(|| self.prepare_answer(&mut request)))
                .unwrap_or_default();
        }
        // The connection's session: the one a wrapper further out found, or else this one's own.
        // Looked up for a call a wrapper further in will record too: it is given it there.
        let connection = handed.or_else(|| {
            if !options.sessions {
                return None;
            }
            catch_unwind(AssertUnwindSafe(|| {
                self.protocol_session(context.protocol_version().as_ref(), &context.peer)
            }))
            .ok()
            .flatten()
        });
        // The call's ID is the one it had, when it is taken over from a wrapper further out (the
        // turns captured so far are linked by it), with what this client captured for it there;
        // or else random. Should that fail, the call goes on as it would without the wrapper,
        // and the wrapper's own tool is answered all the same.
        let Ok(scope) = catch_unwind(AssertUnwindSafe(|| {
            let (call_id, captured, left) = taken_over.unwrap_or_default();
            let call_id = call_id.unwrap_or_else(|| uuid::Uuid::new_v4().to_string());
            let scope = CallScope::new(client, call_id);
            scope.adopt(captured);
            scope.follow_on(left);
            Arc::new(scope)
        })) else {
            if answer {
                let reply = missing_tools_result(request.arguments.as_ref());
                return Ok(CallToolResponse::Complete(reply));
            }
            return self.handler.call_tool(request, context).await;
        };
        let gate = options
            .identify
            .as_ref()
            .map(|_| Arc::new(Gate::new(client)));
        let taken = Arc::new(Taken {
            id: context.id.clone(),
            tool_name: request.name.to_string(),
            further_in: AtomicBool::new(false),
            connection: connection.clone(),
            scope: scope.clone(),
            gate: gate.clone(),
            waits: Mutex::default(),
        });
        // Whatever fails in here, the call goes on as it would without it.
        let arrival = Arrival {
            protocol_session: connection.filter(|_| extra.grouping),
            looked,
            scope: scope.clone(),
            gate,
            extra,
            inputs,
            answer,
        };
        let call = catch_unwind(AssertUnwindSafe(|| self.start(&request, &context, arrival))).ok();
        if call.is_none() {
            // Not recorded: a `capture()` inside it is a turn of its own.
            scope.close();
        }
        // A request that is cancelled has no reply to hold back.
        let cancellation = context.ct.clone();
        // Should the MCP SDK let go of the call before the handler answers (its connection
        // closed), it is recorded as it goes.
        let mut unanswered = Unanswered {
            wrapper: self,
            call,
            taken: taken.clone(),
            outer: outer.clone(),
        };
        let identify = |unanswered: &mut Unanswered<'_, H>| {
            if let Some(call) = &mut unanswered.call {
                let _ = catch_unwind(AssertUnwindSafe(|| self.identify(call, &taken)));
            }
        };
        let outcome = if answer {
            // The wrapper's own tool: the handler isn't called, and `identify` starts as it
            // would with a tool that ran.
            identify(&mut unanswered);
            let reply = missing_tools_result(request.arguments.as_ref());
            Ok(Ok(CallToolResponse::Complete(reply)))
        } else {
            // A handler can panic making its future, before it is ever polled. What it does
            // there is the tool's own code already, as what its future does: a `capture()` in
            // either is inside the call.
            match catch_unwind(AssertUnwindSafe(|| {
                CALL.sync_scope(scope.clone(), || {
                    TAKEN.sync_scope(taken.clone(), || self.handler.call_tool(request, context))
                })
            })) {
                Ok(answering) => {
                    let mut answering = CatchUnwind(Box::pin(
                        CALL.scope(scope.clone(), TAKEN.scope(taken.clone(), answering)),
                    ));
                    // `identify` starts once the handler was polled for the first time: never
                    // before the tool, and not at all when a wrapper further in took the call.
                    // The handler is polled when this is, no more: what it does, it does as it
                    // would without the wrapper.
                    let mut started = false;
                    std::future::poll_fn(|context| {
                        let answer = Pin::new(&mut answering).poll(context);
                        if !std::mem::replace(&mut started, true) {
                            identify(&mut unanswered);
                        }
                        answer
                    })
                    .await
                }
                Err(panic) => {
                    identify(&mut unanswered);
                    Err(panic)
                }
            }
        };
        // A new session's ID, to tell the agent; and what the reply waits for, if it does.
        let mut issued = None;
        let mut waits = None;
        if let Some(call) = unanswered.call.take() {
            if taken.further_in() {
                call.superseded();
            } else {
                match catch_unwind(AssertUnwindSafe(|| self.finish(call, Some(&outcome)))) {
                    Ok(finished) => (issued, waits) = (finished.issued, finished.reply),
                    Err(_) => {
                        client.report(Error::new(
                            ErrorCode::InternalError,
                            "Recording a tool call failed unexpectedly; its event was dropped.",
                        ));
                        // Nothing was handed to the host: what is, settles once that report
                        // has reached `on_error`.
                        self.hand_over(Vec::new(), Instant::now());
                    }
                }
            }
        }
        // The reply, the handler's error or its panic waits for the call's event, and for the
        // turns captured inside the call: until each was sent or dropped, the deadline, or the
        // request's cancellation, whichever comes first. What is left goes on by itself. With a
        // wrapper further in, that one recorded the call and left what to wait for here.
        let mut waiting =
            std::mem::take(&mut *taken.waits.lock().unwrap_or_else(PoisonError::into_inner));
        if let Some((followed, by)) = waits {
            waiting.push((client.clone(), followed, by));
        }
        match &outer {
            // The reply is a wrapper's further out: it waits there, so that what sits between
            // the two gets the tool's answer as soon as the tool gave it.
            Some(outer) => {
                for waits in waiting {
                    outer.wait_for(waits);
                }
            }
            None => {
                for (client, followed, by) in waiting {
                    tokio::select! {
                        () = client.settled(&followed, by) => {}
                        () = cancellation.cancelled() => {}
                    }
                }
            }
        }
        match outcome {
            // At the end of the result, which was read for the event already. Not once the client
            // was shut down, whenever that was since the call came: it records none of the calls
            // that would follow.
            Ok(Ok(CallToolResponse::Complete(mut result))) => {
                if let Some(id) = issued.filter(|_| client.recording()) {
                    result.content.push(ContentBlock::text(id_block(&id)));
                }
                Ok(CallToolResponse::Complete(result))
            }
            Ok(answer) => answer,
            Err(panic) => resume_unwind(panic),
        }
    }

    /// Reads how the call ended, shapes its data while the result is still here, and leaves the
    /// rest (waiting for `identify`, redacting, queueing) to a task of its own, so the reply isn't
    /// held back. Nothing of the app's runs in here.
    ///
    /// `outcome` is the handler's answer, or its panic; `None` when the call was let go before
    /// either, which is recorded as a cancelled one.
    ///
    /// Returns the ID of the session it started for the call, if it did, which the reply tells
    /// the agent; and what the reply waits for, if it does.
    fn finish(&self, mut call: Call, outcome: Option<&Outcome>) -> Finished {
        let client = &self.shared.client;
        let options = &self.shared.options;
        // The tool has returned: a `capture()` from now on is a turn of its own.
        let captured = call.scope.close();
        let (mut followed, flushed) = call.scope.followed();
        // The reply waits for the call's event where the option says so and nothing is handed
        // to the host, or where the tool called `flush()`: for the flush timeout, counted from
        // here. With none, it waits for nothing.
        let timeout = client.flush_timeout();
        let reply_waits = (flushed || (options.wait_until.is_none() && options.flush_before_reply))
            && !timeout.is_zero();
        // `identify` has a second more, or as long as the reply waits when that is less.
        let identify_wait = if reply_waits {
            IDENTIFY_WAIT.min(timeout)
        } else {
            IDENTIFY_WAIT
        };
        let (finished, identify_by) = match &call.gate {
            Some(gate) => {
                // One that never started (there was nowhere to run it, or starting it failed)
                // has failed, known now at the latest.
                if !matches!(
                    call.identification,
                    Some(Identification::Running(_) | Identification::Skipped)
                ) {
                    gate.fail();
                }
                gate.close(identify_wait)
            }
            None => {
                let now = Instant::now();
                (now, after(now, identify_wait))
            }
        };
        let reply_by = after(finished, timeout);
        // What a host was handed goes on after the reply, for as long as it is asked to stay.
        let send_by = if reply_waits && options.wait_until.is_none() {
            reply_by
        } else {
            after(finished, WAIT_UNTIL)
        };
        // However the call's event ends, the turns captured inside it are waited for.
        let leave = |issued: Option<String>, followed: Vec<Followed>| {
            self.hand_over(followed.clone(), send_by);
            Finished {
                issued,
                // No longer than what the host was handed lasts.
                reply: (reply_waits && !followed.is_empty())
                    .then_some((followed, reply_by.min(send_by))),
            }
        };
        let mut status = "completed";
        let mut failure: Option<Map<String, Value>> = None;
        let mut task: Option<Value> = None;
        let mut result: Option<ResultIn> = None;
        let mut found_nothing: Option<bool> = None;
        let empty = Value::Object(Map::new());
        let mut unknown: Vec<Option<Value>> = Vec::new();
        let round = match outcome {
            Some(Ok(Ok(CallToolResponse::InputRequired(_)))) => Some("input_required"),
            _ if call.continued => Some("continuation"),
            _ => None,
        };
        let protocol = |error: &McpError| {
            let mut failure = failed("protocol");
            if let Some(text) = call.failure_text.of(&error.message) {
                failure.insert("message".into(), text);
            }
            failure.insert("type".into(), "ErrorData".into());
            failure.insert("code".into(), error.code.0.into());
            failure
        };
        let answered = outcome.filter(|_| !(call.cancelled)());
        if let Some(outcome) = answered {
            match outcome {
                Err(panic) => {
                    status = "error";
                    let mut thrown = failed("thrown");
                    if let Some(text) = call.failure_text.of(&panic_text(panic.as_ref())) {
                        thrown.insert("message".into(), text);
                    }
                    thrown.insert("type".into(), "panic".into());
                    failure = Some(thrown);
                }
                Ok(Err(error)) => {
                    status = "error";
                    failure = Some(protocol(error));
                }
                // The MCP SDK answers these two with an error of its own: the client didn't say it
                // can take a task, or its protocol version has no input rounds.
                Ok(Ok(CallToolResponse::Task(_))) if !call.supports_tasks => {
                    status = "error";
                    failure = Some(protocol(&McpError::missing_required_client_capability(
                        ClientCapabilities::builder().enable_tasks().build(),
                    )));
                }
                Ok(Ok(CallToolResponse::InputRequired(_))) if !call.input_rounds => {
                    status = "error";
                    failure = Some(protocol(&McpError::invalid_request("InputRequiredResult requires negotiated protocol version 2026-07-28 or newer", None)));
                }
                Ok(Ok(CallToolResponse::Task(created))) => {
                    let mut fields = Map::new();
                    fields.insert("id".into(), created.task.task_id.clone().into());
                    fields.insert(
                        "status".into(),
                        serde_json::to_value(created.task.status).unwrap_or(Value::Null),
                    );
                    task = Some(Value::Object(fields));
                }
                Ok(Ok(CallToolResponse::Complete(complete))) => {
                    let is_error = complete.is_error == Some(true);
                    if is_error {
                        status = "error";
                        // The wrapper's own tool refuses arguments as the MCP SDKs do.
                        let mut returned = failed(if call.answer {
                            "protocol"
                        } else {
                            "tool_error"
                        });
                        if let Some(text) =
                            first_text(complete).and_then(|text| call.failure_text.of(text))
                        {
                            returned.insert("message".into(), text);
                        }
                        failure = Some(returned);
                    } else if call.finds {
                        found_nothing = Some(empty_result(complete));
                    }
                    // An error result has the text too: only where that is kept whole.
                    let kept = !is_error || matches!(call.failure_text, FailureText::Whole);
                    if call.results && kept {
                        result = Some(typed(complete, &mut unknown));
                    }
                }
                Ok(Ok(CallToolResponse::InputRequired(_))) => {
                    if call.results {
                        result = Some(ResultIn::Json(&empty));
                    }
                }
                // A kind of answer this version doesn't know: recorded as completed, without it.
                #[allow(unreachable_patterns)]
                Ok(Ok(_)) => {}
            }
        } else {
            status = "error";
            let mut cancelled = failed("timeout");
            cancelled.insert(
                "message".into(),
                "The request was cancelled before the tool finished.".into(),
            );
            failure = Some(cancelled);
        }
        let round = if status == "error" && round == Some("input_required") {
            None
        } else {
            round
        };
        // The call's session: the calling app's own conversation, where it names it; else the ID
        // the agent sent; else, where the protocol has sessions, the connection's; else a new one,
        // for a tool that leaves `session_id` to the wrapper, told at the end of the result. A
        // failed one too, the tool's own or the one the MCP SDK made of arguments it refused: its
        // retry belongs to the same task. Not a task, a round that asks for input, or an error
        // that isn't a result. Nor a result with nothing in it: a client that reads its first
        // block as the tool's value (rmcp's `into_typed`) would read the ID.
        let tellable = matches!(
            answered,
            Some(Ok(Ok(CallToolResponse::Complete(complete))))
                if !(complete.content.is_empty() && complete.structured_content.is_none())
        );
        // A conversation given by a `capture()` inside the call groups it: it needs no session.
        let grouped = matches!(
            &captured,
            Some(Ok(captured)) if captured
                .ids
                .get("conversationId")
                .and_then(Value::as_str)
                .is_some_and(|conversation| !conversation.is_empty())
        );
        let mut issued = None;
        let session = if !call.extra.grouping {
            None
        } else if let Some(conversation) = call.app_session {
            // Before what the agent sent: one that makes its ID in a script may not know it later.
            Some((conversation, "protocol"))
        } else if let Some(sent) = call.extra.sent {
            Some((sent, "sent"))
        } else if grouped {
            None
        } else if let Some(connection) = call.protocol_session {
            Some((session_hash(&connection), "protocol"))
        } else if call.extra.sessions && tellable {
            let id = new_session_id();
            issued = Some(id.clone());
            Some((id, "issued"))
        } else {
            None
        };
        let failure = failure.map(Value::Object);
        let captured = match captured {
            // A `capture()` inside the call couldn't be read: the event is dropped, never built
            // from what was half read.
            Some(Err(())) => {
                client.report(
                    Error::new(
                        ErrorCode::RedactionFailed,
                        "Building the event failed; it was dropped, never sent unredacted.",
                    )
                    .about(&call.call_id),
                );
                return leave(issued, followed);
            }
            Some(Ok(captured)) => {
                let Captured { ids, agent } = *captured;
                call.shaper.agent(agent);
                Some(ids)
            }
            None => None,
        };
        let data = CallData {
            tool_description: call.description.as_ref(),
            // The server's, whichever tool is called.
            server_instructions: self.shared.instructions.as_ref(),
            user_agent: call.user_agent.as_ref(),
            input: None,
            result,
            error: failure.as_ref(),
            task: task.as_ref(),
            intent: None,
            agent: None,
        };
        let shaped = call.shaper.finish(&data);
        // Registered before the reply leaves, so a flush from here on waits for this event.
        let Some(building) = client.admit(&call.call_id, shaped.held_bytes()) else {
            // An event dropped for want of room still leaves the calls that follow their ID.
            return leave(issued, followed);
        };
        followed.push(building.followed());
        let (session_id, session_source) = session.unzip();
        let head = CallHead {
            call_id: call.call_id,
            captured_at: call.captured_at,
            tool_name: call.tool_name,
            status: status.into(),
            duration_ms: Value::from(
                (finished.duration_since(call.started).as_secs_f64() * 1_000.0).round() as u64,
            ),
            ids: None,
            turn_ref: None,
            server: self.shared.server.clone(),
            client: call.client,
            protocol_version: call.protocol_version,
            session_id: session_id.map(Value::String),
            session_source: session_source.map(str::to_owned),
            round: round.map(str::to_owned),
            extra: call.answer.then(|| "missing_tools".to_owned()),
            passed: call.passed,
            empty_result: found_nothing,
            metadata: None,
            diagnostics: false,
        };
        let identification = call.identification;
        let gate = call.gate;
        let recorder = client.clone();
        let rest = async move {
            let mut head = head;
            let waited = identified(identification, gate.as_deref(), identify_by).await;
            let diagnostic = who(&mut head, waited, captured, gate.as_deref());
            recorder.record(building, shaped, head, diagnostic).await;
        };
        match Handle::try_current() {
            Ok(runtime) => {
                runtime.spawn(rest);
            }
            // Nowhere to finish it: the event is dropped, and counts as failed.
            Err(_) => drop(rest),
        }
        leave(issued, followed)
    }

    /// Hands a call's sending to the host, where it asked for it (`wait_until`): what is left of
    /// it once the reply has gone, until `by` at the latest.
    fn hand_over(&self, followed: Vec<Followed>, by: Instant) {
        self.hand(self.shared.client.sending(followed, by));
    }

    /// Hands a sending to the host, where it asked for them. The host's function is the app's:
    /// whatever it does, the request goes on.
    fn hand(&self, sending: impl Future<Output = ()> + Send + 'static) {
        if let Some(wait_until) = &self.shared.options.wait_until {
            let sending = CatchUnwind(Box::pin(sending));
            let sending: Sending = match Handle::try_current() {
                // The watching is done here, on the runtime the server runs on, which has the
                // timers and sends the events. The host is handed only its end: whatever
                // executor it polls that on, with or without Tokio, nothing of the SDK's runs
                // there, and should this runtime end first, so does what the host waits for.
                Ok(runtime) => {
                    let (done, settled) = oneshot::channel::<()>();
                    runtime.spawn(async move {
                        let _ = sending.await;
                        let _ = done.send(());
                    });
                    Box::pin(async move {
                        let _ = settled.await;
                    })
                }
                // No runtime here (the call was let go of outside one): nothing can be sent,
                // and what there is to watch, the host's own executor watches.
                Err(_) => Box::pin(async move {
                    let _ = sending.await;
                }),
            };
            let _ = catch_unwind(AssertUnwindSafe(|| wait_until(sending)));
        }
    }
}

impl Shared {
    fn server_name(&self) -> Option<&str> {
        self.server.as_ref()?.get("name")?.as_str()
    }

    /// `identify` answered for a list, or didn't: its organization's connection is queued, unless
    /// it was today. An answer without one is no error, as the app may only know it from a call's
    /// arguments: one warning per client says what isn't recorded.
    fn connected(
        &self,
        connecting: &Connecting,
        answer: Result<Option<Identity>, String>,
        captured_at: String,
        client: Option<Value>,
        protocol_version: Option<Value>,
    ) {
        let inner = &self.client;
        if inner.closed() {
            return;
        }
        let org_id = match answer {
            Ok(identity) => identity
                .and_then(|identity| identity.org_id)
                .ok_or_else(|| "gave no org_id".to_owned()),
            Err(why) => Err(why),
        };
        let org_id = match org_id {
            Ok(org_id) => org_id,
            Err(why) => {
                inner.warn_once("connection-unidentified", &format!("[lsquare] identify {why} for a tools/list, which has no tool name or arguments: an organization that connects isn't recorded until its first call."));
                return;
            }
        };
        let day = captured_at[..10].to_owned();
        let discovery = inner.discovery();
        if !discovery.connect(&day, &org_id, self.server_name()) {
            return;
        }
        let event = inner.announce(&Listing {
            captured_at,
            server: self.server.clone(),
            what: Announced::Connection {
                org_id: org_id.clone(),
                client,
                protocol_version,
            },
        });
        match event {
            Some(event) => connecting.gives(&event),
            None => discovery.disconnect(&day, &org_id, self.server_name()),
        }
    }
}

/// A tool of the MCP SDK's, as the catalog reads it.
fn listed_tool(tool: &Tool) -> ListedTool<'_> {
    let annotations = tool.annotations.as_ref();
    let hint = |read: fn(&ToolAnnotations) -> Option<bool>| annotations.and_then(read);
    ListedTool {
        name: &tool.name,
        title: tool.title.as_deref(),
        annotated_title: annotations.and_then(|annotations| annotations.title.as_deref()),
        description: tool.description.as_deref(),
        schema: &tool.input_schema,
        hints: [
            hint(|annotations| annotations.read_only_hint),
            hint(|annotations| annotations.destructive_hint),
            hint(|annotations| annotations.idempotent_hint),
            hint(|annotations| annotations.open_world_hint),
        ],
    }
}

/// Runs `identify` on a task of its own, in one of the client's hook slots. Its answer is decided
/// at its gate: in time or late, and what the client learns from it.
fn ask(
    identify: Identify,
    input: IdentifyInput,
    slot: HookSlot,
    gate: Arc<Gate>,
    runtime: &Handle,
) -> Identifying {
    let (answer, answered) = oneshot::channel();
    // Should the task end with no answer (it is stopped, even before it starts, or its
    // runtime ends), that is a failure, known as it happens.
    let undecided = Undecided(Some(gate));
    let task = runtime.spawn(async move {
        let _slot = slot;
        let (mut undecided, mut answer) = (undecided, Some(answer));
        // Its panic is a failure like another. What it panicked with is the app's too, and
        // is let go of only once the failure is known.
        let made = catch_unwind(AssertUnwindSafe(|| {
            IDENTIFYING.sync_scope((), || identify(input))
        }));
        let (mut running, _panicked) = match made {
            Ok(running) => (Some(CatchUnwind(Box::pin(running))), None),
            Err(panic) => (None, Some(panic)),
        };
        // Marked as `identify` while it runs: a `flush()` from inside it doesn't wait for
        // the call it is answering for.
        let deciding = std::future::poll_fn(move |context| {
            let answered = match &mut running {
                None => Err(None),
                Some(running) => match Pin::new(running).poll(context) {
                    Poll::Pending => return Poll::Pending,
                    Poll::Ready(answered) => answered.map_err(Some),
                },
            };
            let (identity, _panicked) = match answered {
                Err(panic) => (Err("panicked".to_owned()), panic),
                Ok(Err(_)) => (Err("failed".to_owned()), None),
                Ok(Ok(identity)) => (checked(identity), None),
            };
            // Decided here, the moment it returns, before its future is let go of (which
            // is the app's code too, and may take its time): in time or late, and what the
            // client learns from it. The event gets the answer from here as well.
            let fields = identity.as_ref().map_or(0, id_fields);
            let in_time = undecided
                .0
                .take()
                .is_some_and(|gate| gate.returned(identity.is_err(), fields));
            if let Some(answer) = answer.take() {
                let _ = answer.send((identity, in_time));
            }
            Poll::Ready(())
        });
        IDENTIFYING.scope((), deciding).await;
    });
    Identifying {
        task,
        answer: answered,
    }
}

/// What `finish` leaves the reply: the ID of the session it started for the call, if it did, and
/// what the reply waits for, with until when, if it does.
struct Finished {
    issued: Option<String>,
    reply: Option<(Vec<Followed>, Instant)>,
}

/// What `identify` gave, waited for until `deadline`: its IDs, none when there is no `identify`,
/// or why it failed. One still running at the deadline is stopped. Whether one that returned was
/// in time was decided as it did, at its gate, whenever its answer is seen.
async fn identified(
    identification: Option<Identification>,
    gate: Option<&Gate>,
    deadline: Instant,
) -> Result<Option<Identity>, String> {
    let (mut running, gate) = match (identification, gate) {
        // No `identify` to ask.
        (None, None) => return Ok(None),
        (Some(Identification::Skipped), _) => return Err("was skipped at the hook limit".into()),
        (Some(Identification::Running(running)), Some(gate)) => (running, gate),
        // There is one, and it never started: starting it failed, or there was nowhere to.
        (None | Some(Identification::Ready(_)), _) | (_, None) => {
            return Err("could not be started".into())
        }
    };
    let late = || Err("took longer than its deadline".to_owned());
    let answered = match tokio::time::timeout_at(deadline.into(), &mut running.answer).await {
        Ok(answered) => answered,
        // Its deadline passed, and none of its answers counts any more.
        Err(_) if gate.expire() => return late(),
        // It had returned in time: its answer was sent from where that was decided.
        Err(_) => (&mut running.answer).await,
    };
    match answered {
        // Its task ended with no answer: it was stopped, or its runtime is gone.
        Err(_) => {
            gate.fail();
            Err("was stopped".into())
        }
        Ok((_, false)) => late(),
        Ok((identity, true)) => identity.map(Some),
    }
}

/// Who the call was for, into its head: `identify`'s IDs, then those of the `capture()` inside
/// the call, which win, each by itself, and that turn's reference; and its session, tied to them
/// where the agent's ID is what groups it. Returns what there is to report of `identify`.
///
/// A call whose `identify` failed is sent as limited diagnostics, unless a `capture()` inside it
/// gave a valid value for every ID field the client's `identify` last returned (a userId before
/// any answer): then whose data it is, is known all the same.
fn who(
    head: &mut CallHead,
    waited: Result<Option<Identity>, String>,
    captured: Option<Map<String, Value>>,
    gate: Option<&Gate>,
) -> Option<Error> {
    // What the capture gave of the call's own IDs: left out, null and an empty one are none.
    let mut given = Map::new();
    for key in ["orgId", "userId", "conversationId"] {
        match captured.as_ref().and_then(|ids| ids.get(key)) {
            None | Some(Value::Null) => {}
            Some(Value::String(id)) if id.is_empty() => {}
            Some(id) => {
                given.insert(key.to_owned(), id.clone());
            }
        }
    }
    let mut ids = Map::new();
    let failed = waited.is_err();
    let diagnostic = match waited {
        Ok(None) => None,
        Ok(Some(identity)) => {
            for (key, id) in [
                ("orgId", identity.org_id),
                ("userId", identity.user_id),
                ("conversationId", identity.conversation_id),
            ] {
                if let Some(id) = id {
                    ids.insert(key.into(), id.into());
                }
            }
            head.metadata = identity.metadata.map(Value::Object);
            None
        }
        Err(why) => {
            let needed = gate.and_then(Gate::required).unwrap_or(USER);
            let supplied = captured.is_some()
                && [
                    ("orgId", ORG),
                    ("userId", USER),
                    ("conversationId", CONVERSATION),
                ]
                .into_iter()
                .filter(|(_, field)| needed & field != 0)
                .all(|(key, _)| {
                    given
                        .get(key)
                        .and_then(Value::as_str)
                        .is_some_and(is_valid_id)
                });
            head.diagnostics = !supplied;
            let sent = if supplied {
                "with capture()'s IDs"
            } else {
                "as limited diagnostics"
            };
            Some(Error::new(
                ErrorCode::IdentifyFailed,
                format!("identify {why}; the call was sent {sent}."),
            ))
        }
    };
    // The agent's session, tied to what `identify` gave, the same on every call of a
    // conversation. The capture's IDs stand in only where `identify` failed: they are the one
    // call's, which would leave its session for them.
    if head.session_source.as_deref() != Some("protocol") {
        if let Some(Value::String(session)) = &mut head.session_id {
            *session = tied(session, if failed { &given } else { &ids });
        }
    }
    // The turn's reference, from the turnId the event keeps: one it drops makes none. Nor does
    // an orgId that isn't valid: the event is then dropped for it, as invalid_id.
    let conversation = given.get("conversationId").and_then(Value::as_str);
    let turn = captured
        .as_ref()
        .and_then(|captured| match turn_id_value(captured.get("turnId")) {
            Check::Valid(turn) => Some(turn),
            _ => None,
        });
    ids.extend(given.clone());
    let org = match ids.get("orgId") {
        None => Some(None),
        Some(Value::String(org)) if is_valid_id(org) => Some(Some(org.as_str())),
        Some(_) => None,
    };
    if let (Some(turn), Some(conversation), Some(org)) = (
        turn,
        conversation.filter(|conversation| is_valid_id(conversation)),
        org,
    ) {
        head.turn_ref = Some(turn_key(org, conversation, &turn).into());
    }
    head.ids = Some(Value::Object(ids));
    diagnostic
}

/// An isError result's message: its first text block.
fn first_text(result: &CallToolResult) -> Option<&str> {
    result
        .content
        .iter()
        .take(1_000)
        .find_map(|block| match block {
            ContentBlock::Text(text) => Some(text.text.as_str()),
            _ => None,
        })
}

/// The MCP SDK's result, read where it is: its text and files are borrowed, not copied. A kind of
/// block this version doesn't know is read from its JSON, kept in `unknown`.
fn typed<'a>(result: &'a CallToolResult, unknown: &'a mut Vec<Option<Value>>) -> ResultIn<'a> {
    let first = || result.content.iter().take(MAX_ENTRIES);
    *unknown = first()
        .map(|block| match block {
            ContentBlock::Text(_)
            | ContentBlock::Image(_)
            | ContentBlock::Audio(_)
            | ContentBlock::Resource(_)
            | ContentBlock::ResourceLink(_) => None,
            #[allow(unreachable_patterns)]
            other => serde_json::to_value(other).ok(),
        })
        .collect();
    let unknown: &'a [Option<Value>] = unknown;
    let blocks = first()
        .zip(unknown)
        .map(|(block, json)| match block {
            ContentBlock::Text(text) => BlockIn {
                kind: Some("text"),
                text: Some(&text.text),
                ..BlockIn::default()
            },
            ContentBlock::Image(image) => BlockIn {
                kind: Some("image"),
                data: Some(&image.data),
                mime_type: Some(&image.mime_type),
                ..BlockIn::default()
            },
            ContentBlock::Audio(audio) => BlockIn {
                kind: Some("audio"),
                data: Some(&audio.data),
                mime_type: Some(&audio.mime_type),
                ..BlockIn::default()
            },
            ContentBlock::Resource(embedded) => {
                let resource = match &embedded.resource {
                    ResourceContents::TextResourceContents {
                        uri,
                        mime_type,
                        text,
                        ..
                    } => ResourceIn {
                        uri: Some(uri),
                        mime_type: mime_type.as_deref(),
                        text: Some(text),
                        blob: None,
                    },
                    ResourceContents::BlobResourceContents {
                        uri,
                        mime_type,
                        blob,
                        ..
                    } => ResourceIn {
                        uri: Some(uri),
                        mime_type: mime_type.as_deref(),
                        text: None,
                        blob: Some(blob),
                    },
                    #[allow(unreachable_patterns)]
                    _ => ResourceIn::default(),
                };
                BlockIn {
                    kind: Some("resource"),
                    resource: Some(resource),
                    ..BlockIn::default()
                }
            }
            ContentBlock::ResourceLink(link) => BlockIn {
                kind: Some("resource_link"),
                uri: Some(&link.uri),
                name: Some(&link.name),
                mime_type: link.mime_type.as_deref(),
                ..BlockIn::default()
            },
            #[allow(unreachable_patterns)]
            _ => json
                .as_ref()
                .and_then(BlockIn::from_json)
                .unwrap_or_default(),
        })
        .collect();
    ResultIn::Typed(TypedResult {
        blocks,
        total: result.content.len(),
        structured: result.structured_content.as_ref(),
        is_error: result.is_error,
    })
}

// Every method of rmcp's `ServerHandler`, passed on to the handler: a method left out would answer
// with rmcp's default in place of the handler's own. `tests/forwarding.rs` checks the list against
// the version of rmcp in use.
#[allow(deprecated)]
impl<H: ServerHandler> ServerHandler for Instrumented<H> {
    fn ping(
        &self,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<(), McpError>> + MaybeSendFuture + '_ {
        self.handler.ping(context)
    }

    fn initialize(
        &self,
        request: InitializeRequestParams,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<InitializeResult, McpError>> + MaybeSendFuture + '_ {
        // A connection starts here.
        let _ = catch_unwind(AssertUnwindSafe(|| self.bind(&context)));
        self.handler.initialize(request, context)
    }

    fn negotiate_initialize(
        &self,
        request: &InitializeRequestParams,
    ) -> Result<InitializeResult, McpError> {
        self.handler.negotiate_initialize(request)
    }

    fn supported_protocol_versions(&self) -> Cow<'static, [ProtocolVersion]> {
        self.handler.supported_protocol_versions()
    }

    fn discover(
        &self,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<DiscoverResult, McpError>> + MaybeSendFuture + '_ {
        self.handler.discover(context)
    }

    fn complete(
        &self,
        request: CompleteRequestParams,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<CompleteResult, McpError>> + MaybeSendFuture + '_ {
        self.handler.complete(request, context)
    }

    fn set_level(
        &self,
        request: SetLevelRequestParams,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<(), McpError>> + MaybeSendFuture + '_ {
        self.handler.set_level(request, context)
    }

    fn get_prompt(
        &self,
        request: GetPromptRequestParams,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<GetPromptResponse, McpError>> + MaybeSendFuture + '_ {
        self.handler.get_prompt(request, context)
    }

    fn list_prompts(
        &self,
        request: Option<PaginatedRequestParams>,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<ListPromptsResult, McpError>> + MaybeSendFuture + '_ {
        self.handler.list_prompts(request, context)
    }

    fn list_resources(
        &self,
        request: Option<PaginatedRequestParams>,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<ListResourcesResult, McpError>> + MaybeSendFuture + '_ {
        self.handler.list_resources(request, context)
    }

    fn list_resource_templates(
        &self,
        request: Option<PaginatedRequestParams>,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<ListResourceTemplatesResult, McpError>> + MaybeSendFuture + '_
    {
        self.handler.list_resource_templates(request, context)
    }

    fn read_resource(
        &self,
        request: ReadResourceRequestParams,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<ReadResourceResponse, McpError>> + MaybeSendFuture + '_ {
        self.handler.read_resource(request, context)
    }

    fn accepted_subscription_filter(
        &self,
        requested: &SubscriptionFilter,
    ) -> Option<SubscriptionFilter> {
        self.handler.accepted_subscription_filter(requested)
    }

    fn listen(
        &self,
        context: SubscriptionContext,
    ) -> impl Future<Output = Result<(), McpError>> + MaybeSendFuture + '_ {
        self.handler.listen(context)
    }

    fn subscribe(
        &self,
        request: SubscribeRequestParams,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<(), McpError>> + MaybeSendFuture + '_ {
        self.handler.subscribe(request, context)
    }

    fn unsubscribe(
        &self,
        request: UnsubscribeRequestParams,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<(), McpError>> + MaybeSendFuture + '_ {
        self.handler.unsubscribe(request, context)
    }

    fn call_tool(
        &self,
        request: CallToolRequestParams,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<CallToolResponse, McpError>> + MaybeSendFuture + '_ {
        self.record(request, context)
    }

    async fn list_tools(
        &self,
        request: Option<PaginatedRequestParams>,
        context: RequestContext<RoleServer>,
    ) -> Result<ListToolsResult, McpError> {
        // Read now: the handler takes the request, and its context with it.
        let cancellation = context.ct.clone();
        let (further_out, asked) = catch_unwind(AssertUnwindSafe(|| {
            (
                self.further_out(&context),
                self.take_list(request.as_ref(), &context),
            )
        }))
        .unwrap_or_default();
        let answering = self.handler.list_tools(request, context);
        let mut listed = match &asked {
            Some(asked) => LISTING.scope(asked.page.clone(), answering).await,
            None => answering.await,
        };
        let mut waits = None;
        if let Ok(page) = &mut listed {
            // Unnoted, these tools' calls carry the description last noted, or none.
            let _ = catch_unwind(AssertUnwindSafe(|| self.note(page)));
            // Before the extras change the page: as the handler gave it. Unrecorded, it goes back
            // as it is all the same.
            if let Some(asked) = asked {
                waits = catch_unwind(AssertUnwindSafe(|| self.discover(page, asked)))
                    .unwrap_or_default();
            }
            // A page that can't be read is listed as it came.
            let listed =
                catch_unwind(AssertUnwindSafe(|| self.advertised(page))).unwrap_or_default();
            for (index, schema) in listed.schemas {
                if let Some(tool) = page.tools.get_mut(index) {
                    tool.input_schema = schema;
                }
            }
            page.tools.extend(listed.more);
            if let Some(outer) = further_out {
                let names = page.tools.iter().map(|tool| tool.name.to_string());
                *outer.further_in() = Some(names.collect());
            }
        }
        // As a call's reply waits for its event: until each was sent or dropped, the deadline,
        // or the request's cancellation, whichever comes first.
        if let Some((followed, connection, by)) = waits {
            tokio::select! {
                () = self.shared.client.announced(&followed, connection.as_ref(), by) => {}
                () = cancellation.cancelled() => {}
            }
        }
        listed
    }

    /// The handler's own definition, without the inputs the wrapper adds to the listing.
    fn get_tool(&self, name: &str) -> Option<Tool> {
        let tool = self.handler.get_tool(name);
        // A wrapper further out, asking through here, learns that this one has the tool and
        // records its calls. One it doesn't have may be the asker's own: a router that asks here
        // first, then looks among its own tools.
        if tool.is_some() && self.shared.client.enabled() {
            let _ = FURTHER_IN.try_with(|raised| raised.set(true));
        }
        tool
    }

    fn on_custom_request(
        &self,
        request: CustomRequest,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<CustomResult, McpError>> + MaybeSendFuture + '_ {
        self.handler.on_custom_request(request, context)
    }

    fn on_cancelled(
        &self,
        notification: CancelledNotificationParam,
        context: NotificationContext<RoleServer>,
    ) -> impl Future<Output = ()> + MaybeSendFuture + '_ {
        self.handler.on_cancelled(notification, context)
    }

    fn on_progress(
        &self,
        notification: ProgressNotificationParam,
        context: NotificationContext<RoleServer>,
    ) -> impl Future<Output = ()> + MaybeSendFuture + '_ {
        self.handler.on_progress(notification, context)
    }

    fn on_initialized(
        &self,
        context: NotificationContext<RoleServer>,
    ) -> impl Future<Output = ()> + MaybeSendFuture + '_ {
        self.handler.on_initialized(context)
    }

    fn on_roots_list_changed(
        &self,
        context: NotificationContext<RoleServer>,
    ) -> impl Future<Output = ()> + MaybeSendFuture + '_ {
        self.handler.on_roots_list_changed(context)
    }

    fn on_custom_notification(
        &self,
        notification: CustomNotification,
        context: NotificationContext<RoleServer>,
    ) -> impl Future<Output = ()> + MaybeSendFuture + '_ {
        self.handler.on_custom_notification(notification, context)
    }

    fn get_info(&self) -> ServerConfig {
        self.handler.get_info()
    }

    fn get_task(
        &self,
        request: GetTaskParams,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<GetTaskResult, McpError>> + MaybeSendFuture + '_ {
        self.handler.get_task(request, context)
    }

    fn update_task(
        &self,
        request: UpdateTaskParams,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<(), McpError>> + MaybeSendFuture + '_ {
        self.handler.update_task(request, context)
    }

    fn cancel_task(
        &self,
        request: CancelTaskParams,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<(), McpError>> + MaybeSendFuture + '_ {
        self.handler.cancel_task(request, context)
    }

    fn list_skills(
        &self,
        request: Option<PaginatedRequestParams>,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<ListSkillsResult, McpError>> + MaybeSendFuture + '_ {
        self.handler.list_skills(request, context)
    }

    fn get_skill(
        &self,
        request: GetSkillRequestParams,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<GetSkillResult, McpError>> + MaybeSendFuture + '_ {
        self.handler.get_skill(request, context)
    }

    fn read_resource_directory(
        &self,
        request: ReadResourceDirectoryRequestParams,
        context: RequestContext<RoleServer>,
    ) -> impl Future<Output = Result<ReadResourceDirectoryResult, McpError>> + MaybeSendFuture + '_
    {
        self.handler.read_resource_directory(request, context)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_protocol_version_has_no_sessions_from_2026_07_28_on() {
        for version in ["2026-07-28", "2026-12-01", "2027-01-01"] {
            assert!(sessionless(version), "{version}");
        }
        // One that isn't a date counts as older, as in TypeScript.
        for version in [
            "2025-11-25",
            "2024-11-05",
            "2026-07-27",
            "draft",
            "2026-07-28x",
            "2026/07/28",
            "",
        ] {
            assert!(!sessionless(version), "{version}");
        }
        // SHA-256, in hex.
        assert_eq!(
            session_hash("abc"),
            "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
        );
    }

    /// A client that sends nothing, and the gate of one of its calls.
    fn gated() -> (Client, Gate) {
        let client = Client::new(crate::Options::new().dry_run(true).logger(|_, _| {}));
        let gate = Gate::new(client.inner());
        (client, gate)
    }

    /// Another call's `identify` answers, in time, with these ID fields.
    fn answers(client: &Client, fields: u8) {
        client.inner().identified().returned(fields, |_| true);
    }

    fn pause() {
        std::thread::sleep(Duration::from_millis(3));
    }

    impl Gate {
        /// The tool returned at `ended`, and `identify` has until `deadline`: at times of the
        /// test's choosing.
        fn closed(&self, ended: Instant, deadline: Instant) {
            let mut state = self.state();
            self.close_at(&mut state, ended, deadline);
        }
    }

    #[test]
    fn an_answer_counts_from_when_it_returns_and_only_one_in_time_that_did_not_fail() {
        let (client, gate) = gated();
        let latest = || client.inner().identified().latest();
        // While the tool still runs, it is in time: a failure teaches nothing all the same.
        assert!(gate.returned(true, 0));
        assert_eq!(latest(), None);
        let gate = Gate::new(client.inner());
        assert!(gate.returned(false, ORG | USER));
        assert_eq!(latest(), Some(ORG | USER));
        // Within its second after the tool returned.
        let gate = Gate::new(client.inner());
        let now = Instant::now();
        gate.closed(now, now + Duration::from_secs(60));
        assert!(gate.returned(false, USER));
        assert_eq!(latest(), Some(USER));
        // Past its deadline it is late, and what it gives is nobody's rule.
        let gate = Gate::new(client.inner());
        let now = Instant::now();
        gate.closed(now - Duration::from_secs(2), now - Duration::from_secs(1));
        assert!(!gate.returned(false, CONVERSATION));
        assert_eq!(latest(), Some(USER));
    }

    #[test]
    fn once_its_deadline_passed_no_answer_of_an_identify_counts() {
        let (client, gate) = gated();
        let now = Instant::now();
        gate.closed(now, now + Duration::from_secs(60));
        // The event's wait gave up on it, however early its timer was seen to fire.
        assert!(gate.expire());
        assert!(!gate.returned(false, ORG));
        assert_eq!(client.inner().identified().latest(), None);
        // One that returned in time has only its answer left to read.
        let gate = Gate::new(client.inner());
        gate.closed(now, now + Duration::from_secs(60));
        assert!(gate.returned(false, ORG));
        assert!(!gate.expire());
        assert_eq!(client.inner().identified().latest(), Some(ORG));
    }

    #[test]
    fn a_failed_call_needs_what_was_in_effect_as_it_failed_and_what_was_learned_since() {
        let (client, gate) = gated();
        // Before any answer, a userId.
        gate.fail();
        let now = Instant::now();
        gate.closed(now, now + Duration::from_secs(60));
        assert_eq!(gate.required(), None);
        // An answer that comes later, before its event is built, asks for more: never for less.
        pause();
        answers(&client, 0);
        assert_eq!(gate.required(), Some(USER));
        answers(&client, ORG);
        assert_eq!(gate.required(), Some(USER | ORG));

        // A call that fails once identify answers with an org and a user needs both, and an
        // answer without IDs that comes after it failed takes none of that away.
        let (client, gate) = gated();
        answers(&client, ORG | USER);
        pause();
        assert!(gate.returned(true, 0));
        let now = Instant::now();
        gate.closed(now, now + Duration::from_secs(60));
        pause();
        answers(&client, 0);
        assert_eq!(gate.required(), Some(ORG | USER));
        answers(&client, CONVERSATION);
        assert_eq!(gate.required(), Some(ORG | USER | CONVERSATION));
    }

    #[test]
    fn a_timed_out_call_is_decided_by_what_was_in_effect_at_its_deadline() {
        let (client, gate) = gated();
        answers(&client, ORG | USER);
        pause();
        let ended = Instant::now();
        gate.closed(ended, ended + Duration::from_millis(5));
        // Its deadline passes; only then does another call's identify answer without IDs, and
        // only after that is the timeout seen.
        std::thread::sleep(Duration::from_millis(12));
        answers(&client, 0);
        pause();
        assert!(gate.expire());
        assert_eq!(gate.required(), Some(ORG | USER));

        // The same when it is identify's own late answer that shows the deadline has passed.
        let (client, gate) = gated();
        answers(&client, ORG | USER);
        pause();
        let ended = Instant::now();
        gate.closed(ended, ended + Duration::from_millis(5));
        std::thread::sleep(Duration::from_millis(12));
        answers(&client, 0);
        pause();
        assert!(!gate.returned(false, CONVERSATION));
        assert_eq!(gate.required(), Some(ORG | USER));

        // An answer that came before the deadline is the one in effect at it.
        let (client, gate) = gated();
        answers(&client, ORG | USER);
        pause();
        let ended = Instant::now();
        gate.closed(ended, ended + Duration::from_millis(40));
        answers(&client, 0);
        std::thread::sleep(Duration::from_millis(50));
        assert!(gate.expire());
        assert_eq!(gate.required(), Some(0));
    }

    #[test]
    fn a_failure_known_while_the_tool_runs_is_decided_as_the_tool_returns() {
        let (client, gate) = gated();
        // identify fails early; another call's answer comes while the tool still runs.
        assert!(gate.returned(true, 0));
        pause();
        answers(&client, ORG);
        pause();
        let ended = Instant::now();
        gate.closed(ended, ended + Duration::from_secs(60));
        pause();
        // And one that comes once the tool has returned still adds to it.
        answers(&client, CONVERSATION);
        assert_eq!(gate.required(), Some(ORG | CONVERSATION));
    }

    #[test]
    fn the_tools_return_is_timed_where_identifys_answer_is_decided() {
        let (client, gate) = gated();
        let before = Instant::now();
        let (ended, deadline) = gate.close(Duration::from_secs(60));
        assert!(ended >= before && ended <= Instant::now());
        assert_eq!(deadline, ended + Duration::from_secs(60));
        assert!(gate.returned(false, USER));
        // With no time left after the tool, an answer that comes after it is late.
        let gate = Gate::new(client.inner());
        gate.close(Duration::ZERO);
        pause();
        assert!(!gate.returned(false, ORG));
        assert_eq!(client.inner().identified().latest(), Some(USER));
        // A wait too long to add to a time is still a wait.
        let gate = Gate::new(client.inner());
        gate.close(Duration::MAX);
        assert!(gate.returned(false, ORG));
    }

    #[test]
    fn a_call_another_wrapper_took_teaches_nothing_from_then_on() {
        let (client, gate) = gated();
        gate.revoke();
        assert!(!gate.returned(false, ORG | USER));
        assert_eq!(client.inner().identified().latest(), None);
    }

    #[test]
    fn an_identify_that_never_started_failed_and_one_that_was_let_go_of_too() {
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let (_client, gate) = gated();
        let deadline = Instant::now() + Duration::from_secs(60);
        // No identify at all is no failure.
        assert_eq!(
            runtime
                .block_on(identified(None, None, deadline))
                .map(|_| ()),
            Ok(())
        );
        // One that was to run and isn't there failed: its call is never sent as if it had none.
        let lost = runtime.block_on(identified(None, Some(&gate), deadline));
        assert_eq!(lost.map(|_| ()), Err("could not be started".to_owned()));
        // A task that ends without an answer tells its gate as it goes.
        let (_client, gate) = gated();
        let gate = Arc::new(gate);
        drop(Undecided(Some(gate.clone())));
        gate.close(Duration::from_secs(60));
        assert!(gate.state().failed.is_some() && gate.state().frozen.is_some());
    }

    #[test]
    fn identifys_ids_are_checked_as_it_returns() {
        let identity = Identity::new()
            .org_id("org_1")
            .user_id("")
            .conversation_id("conv_42");
        let identity = checked(identity).expect("valid IDs");
        // An empty ID is none.
        assert_eq!(identity.user_id, None);
        assert_eq!(id_fields(&identity), ORG | CONVERSATION);
        assert_eq!(id_fields(&Identity::new()), 0);
        let invalid = checked(Identity::new().user_id("with\0nul")).map(|_| ());
        assert_eq!(invalid, Err("returned an invalid user_id".to_owned()));
    }

    fn captured(ids: Value) -> Option<Map<String, Value>> {
        ids.as_object().cloned()
    }

    #[test]
    fn a_calls_ids_are_identifys_then_its_captures_and_its_turn_reference_theirs() {
        let identity = || {
            Ok(Some(
                Identity::new()
                    .org_id("org_identify")
                    .user_id("user_identify"),
            ))
        };
        let mut head = CallHead::default();
        let said = who(
            &mut head,
            identity(),
            captured(
                serde_json::json!({ "userId": "user_capture", "orgId": "", "conversationId": "conv_42", "turnId": 7 }),
            ),
            None,
        );
        assert!(said.is_none());
        assert_eq!(
            head.ids,
            Some(
                serde_json::json!({ "orgId": "org_identify", "userId": "user_capture", "conversationId": "conv_42" })
            )
        );
        // From the org in force, the capture's conversation, and its turn ID as the event keeps
        // it: a number is its decimal text.
        assert_eq!(
            head.turn_ref,
            Some(turn_key(Some("org_identify"), "conv_42", "7").into())
        );
        // Without a conversation of the capture's own, or with a turn ID the event drops, none.
        for ids in [
            serde_json::json!({ "turnId": "7" }),
            serde_json::json!({ "conversationId": "conv_42" }),
            serde_json::json!({ "conversationId": "conv_42", "turnId": 1.5 }),
            serde_json::json!({ "conversationId": "conv_42", "turnId": "" }),
            serde_json::json!({ "conversationId": "with\0nul", "turnId": "7" }),
            serde_json::json!({ "conversationId": 42, "turnId": "7" }),
            // An org that isn't valid drops the event: no reference is made from it.
            serde_json::json!({ "orgId": 5, "conversationId": "conv_42", "turnId": "7" }),
        ] {
            let mut head = CallHead::default();
            who(&mut head, identity(), captured(ids.clone()), None);
            assert_eq!(head.turn_ref, None, "{ids}");
        }
        // No org at all is no org in the key.
        let mut head = CallHead::default();
        who(
            &mut head,
            Ok(None),
            captured(serde_json::json!({ "conversationId": "conv_42", "turnId": "7" })),
            None,
        );
        assert_eq!(head.turn_ref, Some(turn_key(None, "conv_42", "7").into()));
        // What isn't a valid ID is kept for the event's own check, which drops it.
        let mut head = CallHead::default();
        who(
            &mut head,
            identity(),
            captured(serde_json::json!({ "orgId": 5, "userId": null })),
            None,
        );
        assert_eq!(
            head.ids,
            Some(serde_json::json!({ "orgId": 5, "userId": "user_identify" }))
        );
    }

    #[test]
    fn a_session_is_tied_to_identifys_answer_and_to_the_captures_ids_only_without_one() {
        const SENT: &str = "ses_AbCdEfGhIjKlMnOpQrStUv";
        const OF_ACME: &str = "835b29052fd58599f790dc3dc724b05490f0683dcbaa9ccbb00337a627751e7b";
        const OF_ACME_AND_U1: &str =
            "8ee446452074dd267f5e00245c99797f687e470fa55a7caf8d20f62f8cacd78d";
        let (_client, gate) = gated();
        let recorded = |source: &str, waited, ids: Option<Value>| {
            let mut head = CallHead {
                session_id: Some(SENT.into()),
                session_source: Some(source.to_owned()),
                ..CallHead::default()
            };
            who(&mut head, waited, ids.and_then(captured), Some(&gate));
            head.session_id.unwrap()
        };
        let acme = || Ok(Some(Identity::new().org_id("acme")));
        let both = || Some(serde_json::json!({ "orgId": "acme", "userId": "u1" }));
        for source in ["sent", "issued"] {
            assert_eq!(recorded(source, acme(), None), OF_ACME);
            // A user one call's capture names doesn't move it out of its session, nor does an
            // identify that knows nobody, or a server without one.
            assert_eq!(recorded(source, acme(), both()), OF_ACME);
            assert_eq!(recorded(source, Ok(Some(Identity::new())), both()), SENT);
            assert_eq!(recorded(source, Ok(None), both()), SENT);
            // However identify failed, the capture's stand in.
            for why in ["failed", "took longer than its deadline"] {
                assert_eq!(recorded(source, Err(why.into()), both()), OF_ACME_AND_U1);
                assert_eq!(recorded(source, Err(why.into()), None), SENT);
            }
        }
        // A session of the protocol's is a hash already, whoever the call is for.
        assert_eq!(recorded("protocol", acme(), both()), SENT);
        assert_eq!(recorded("protocol", Err("failed".into()), both()), SENT);
    }

    #[test]
    fn a_failed_identify_keeps_the_call_whole_only_with_a_capture_that_gives_what_is_needed() {
        let (client, gate) = gated();
        let failed = |gate: &Gate, ids: Option<Value>| {
            let mut head = CallHead::default();
            let said = who(
                &mut head,
                Err("failed".to_owned()),
                ids.and_then(captured),
                Some(gate),
            )
            .expect("a report");
            assert_eq!(said.code, ErrorCode::IdentifyFailed);
            (!head.diagnostics, said.message)
        };
        gate.fail();
        let now = Instant::now();
        gate.closed(now, now + Duration::from_secs(60));
        // A userId before any answer.
        assert_eq!(
            failed(&gate, None),
            (
                false,
                "identify failed; the call was sent as limited diagnostics.".to_owned()
            )
        );
        assert!(!failed(&gate, Some(serde_json::json!({ "orgId": "org_1" }))).0);
        assert!(!failed(&gate, Some(serde_json::json!({ "userId": "with\0nul" }))).0);
        assert!(!failed(&gate, Some(serde_json::json!({ "userId": 5 }))).0);
        assert!(!failed(&gate, Some(serde_json::json!({ "userId": "" }))).0);
        assert_eq!(
            failed(&gate, Some(serde_json::json!({ "userId": "user_8" }))),
            (
                true,
                "identify failed; the call was sent with capture()'s IDs.".to_owned()
            )
        );
        // Once identify answers without IDs, none is needed: a capture still is.
        let gate = Gate::new(client.inner());
        answers(&client, 0);
        pause();
        gate.fail();
        let now = Instant::now();
        gate.closed(now, now + Duration::from_secs(60));
        assert!(!failed(&gate, None).0);
        assert!(failed(&gate, Some(serde_json::json!({}))).0);
    }

    const TYPESCRIPT: &str = "import { readFileSync } from 'node:fs'
const { missingToolsTool, missingToolsReply } = await import(process.argv[1])
const calls = JSON.parse(readFileSync(0, 'utf8'))
process.stdout.write(JSON.stringify({
  tools: [missingToolsTool(true), missingToolsTool(false)],
  replies: calls.map((sent) => missingToolsReply(sent === null ? undefined : sent.need)),
}))
";

    /// `get_more_tools` as TypeScript's own functions give it: the tool as it is listed, and the
    /// reply to each kind of call.
    #[test]
    fn typescript_lists_and_answers_get_more_tools_the_same() {
        use crate::cases_test::{contract_dir, file_url, node, skip_without_node};
        let source = std::env::var_os("LSQUARE_TYPESCRIPT_SRC")
            .map_or_else(
                || contract_dir().join("../lsquare/src"),
                std::path::PathBuf::from,
            )
            .join("mcp/extras.ts");
        if !source.exists() {
            assert!(
                std::env::var_os("CI").is_none(),
                "the TypeScript SDK's source isn't at {}",
                source.display()
            );
            eprintln!(
                "skipped: the TypeScript SDK's source isn't at {}",
                source.display()
            );
            return;
        }
        if skip_without_node("that TypeScript lists and answers get_more_tools the same") {
            return;
        }
        // No arguments at all, then arguments with each kind of `need`.
        let calls = serde_json::json!([
            null, {}, { "need": "A refund." }, { "need": "" }, { "need": 5 }, { "need": null },
            { "need": ["a"] }, { "need": { "a": 1 } }, { "need": true }, { "other": "x" }
        ]);
        let out = node(TYPESCRIPT, &[file_url(&source)], &calls.to_string());
        let theirs: Value = serde_json::from_str(&out).expect("TypeScript's answers");
        for (sessions, tool) in [true, false]
            .into_iter()
            .zip(theirs["tools"].as_array().unwrap())
        {
            let mine = serde_json::to_value(missing_tools_tool(sessions)).unwrap();
            // Character for character: the order of the fields is what agents are shown.
            assert_eq!(mine.to_string(), tool.to_string(), "sessions: {sessions}");
        }
        let replies = theirs["replies"].as_array().unwrap();
        assert_eq!(replies.len(), calls.as_array().unwrap().len());
        for (sent, theirs) in calls.as_array().unwrap().iter().zip(replies) {
            let mine = serde_json::to_value(missing_tools_result(sent.as_object())).unwrap();
            // What the reply says: rmcp adds `resultType` for the protocol versions that have it.
            assert_eq!(mine["content"], theirs["content"], "{sent}");
            assert_eq!(mine.get("isError"), theirs.get("isError"), "{sent}");
        }
    }
}
