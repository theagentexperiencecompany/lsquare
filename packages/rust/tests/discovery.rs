//! What a server's `tools/list` tells, end to end: which organization connected, the tools the
//! server offers, and the names of the parameters its calls pass. A real rmcp client talks to a
//! real rmcp server, in memory and over HTTP. `src/discovery_test.rs` has the shared cases.

mod common;

use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use common::{arguments, call, client, connect, ingestion_says, until, Ingestion, Mcp, Reply};
use lsquare::mcp::{instrument, IdentifyError, IdentifyInput, Identity, InstrumentOptions};
use lsquare::{Client, FlushResult, Turn};
use rmcp::handler::server::wrapper::Parameters;
use rmcp::model::{
    CallToolRequestParams, CallToolResponse, CallToolResult, ContentBlock, ListToolsResult,
    PaginatedRequestParams, ServerCapabilities, ServerConfig, Tool,
};
use rmcp::service::{RequestContext, RoleServer};
use rmcp::transport::streamable_http_server::session::local::LocalSessionManager;
use rmcp::transport::{StreamableHttpServerConfig, StreamableHttpService};
use rmcp::{tool, tool_handler, tool_router, ErrorData as McpError, ServerHandler};
use serde_json::{json, Value};
use tokio::sync::Notify;

// A server made with rmcp's macros.

#[derive(Clone)]
struct Shop;

#[derive(serde::Deserialize, schemars::JsonSchema)]
struct Search {
    /// Words.
    query: String,
    limit: Option<u8>,
    /// Which orders.
    #[serde(default = "acme_only")]
    status: Status,
    after: Option<String>,
}

#[derive(serde::Deserialize, serde::Serialize, schemars::JsonSchema)]
enum Status {
    PaidByAcme,
    Late,
}

fn acme_only() -> Status {
    Status::PaidByAcme
}

#[tool_router]
impl Shop {
    #[tool(
        description = "Finds orders.",
        annotations(title = "Search orders", read_only_hint = true)
    )]
    async fn search(&self, Parameters(search): Parameters<Search>) -> String {
        let _ = (search.query, search.limit, search.status, search.after);
        "found".to_owned()
    }

    #[tool(description = "Says the time.")]
    async fn now(&self) -> String {
        "Noon.".to_owned()
    }
}

#[tool_handler(name = "orders", version = "1.0.0")]
impl ServerHandler for Shop {}

/// What events say of the shop's tools: its parameters in the order it declares them.
fn shop() -> Value {
    json!([
        { "name": "now", "description": "Says the time.", "parameters": [] },
        { "name": "search", "title": "Search orders", "description": "Finds orders.", "parameters": [
            { "name": "query", "type": "string", "required": true, "description": "Words." },
            { "name": "limit", "type": "integer|null", "format": "uint8" },
            { "name": "status", "type": "string", "enumCount": 2, "description": "Which orders." },
            { "name": "after", "type": "string|null" },
        ], "annotations": { "readOnlyHint": true } },
    ])
}

/// The same, by the tools' names: the router's own order isn't the point.
fn by_name(tools: &Value) -> Value {
    let mut tools = tools.as_array().expect("tools").clone();
    tools.sort_by_key(|tool| tool["name"].as_str().unwrap_or_default().to_owned());
    tools.into()
}

// A server written by hand.

type Page = Result<ListToolsResult, McpError>;
/// Its list, given the cursor.
type Pages = dyn Fn(Option<&str>) -> Page + Send + Sync;

/// It lists what the test says, and gives no definition of a tool but in its list.
#[derive(Clone)]
struct Desk {
    page: Arc<Pages>,
    /// The `ask` tool captures an organization, on this client.
    captures: Option<Client>,
}

fn desk(page: impl Fn(Option<&str>) -> Page + Send + Sync + 'static) -> Desk {
    Desk {
        page: Arc::new(page),
        captures: None,
    }
}

/// A server with one tool, `search`, described like this.
fn describing(description: &'static str) -> Desk {
    desk(move |_| Ok(ListToolsResult::with_all_items(vec![search(description)])))
}

fn search(description: &'static str) -> Tool {
    let schema = json!({ "type": "object", "properties": {
        "query": { "type": "string", "description": "Words." },
        "limit": { "type": "integer", "default": 81_723 },
    }, "required": ["query"] });
    Tool::new("search", description, arguments(schema))
}

impl ServerHandler for Desk {
    fn get_info(&self) -> ServerConfig {
        let mut info = ServerConfig::default();
        info.server_info.name = "orders".into();
        info.server_info.version = "1.0.0".into();
        info.capabilities = ServerCapabilities::builder().enable_tools().build();
        info
    }

    async fn call_tool(
        &self,
        request: CallToolRequestParams,
        _context: RequestContext<RoleServer>,
    ) -> Result<CallToolResponse, McpError> {
        if request.name == "ask" {
            if let Some(lsquare) = &self.captures {
                lsquare.capture(Turn::new().org_id("acme"));
            }
        }
        Ok(CallToolResult::success(vec![ContentBlock::text("done")]).into())
    }

    async fn list_tools(
        &self,
        request: Option<PaginatedRequestParams>,
        _context: RequestContext<RoleServer>,
    ) -> Result<ListToolsResult, McpError> {
        (self.page)(request.and_then(|request| request.cursor).as_deref())
    }
}

/// Everything an app may give, though a connection keeps the organization alone.
fn acme() -> Identity {
    Identity::new()
        .org_id("acme")
        .user_id("jane")
        .conversation_id("c-1")
        .metadata("plan", "pro")
}

fn identified() -> InstrumentOptions {
    InstrumentOptions::new().identify(|_| async { Ok(acme()) })
}

/// Waits until everything recorded so far was sent.
async fn settled(lsquare: &Client) -> FlushResult {
    let flushed = lsquare.flush_within(Duration::from_secs(30)).await;
    assert_eq!(flushed.pending, 0, "{flushed:?}");
    flushed
}

/// The events of one kind, once everything was sent.
async fn of(ingestion: &Ingestion, lsquare: &Client, kind: &str) -> Vec<Value> {
    settled(lsquare).await;
    let mut events = ingestion.events();
    events.retain(|event| event["kind"] == kind);
    events
}

fn accepted(events: &[Value]) {
    if let Some(answers) = ingestion_says(events) {
        assert!(
            answers.iter().all(|answer| answer == "valid"),
            "{answers:?}"
        );
    }
}

fn kinds(events: &[Value]) -> Vec<&str> {
    let mut kinds: Vec<&str> = events
        .iter()
        .filter_map(|event| event["kind"].as_str())
        .collect();
    kinds.sort_unstable();
    kinds
}

fn keys(event: &Value) -> Vec<&str> {
    let mut keys: Vec<&str> = event
        .as_object()
        .expect("an event")
        .keys()
        .map(String::as_str)
        .collect();
    keys.sort_unstable();
    keys
}

#[tokio::test]
async fn who_connected_and_the_tools_are_recorded_without_a_call() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, seen) = client(&ingestion, |options| options);
    let mcp = connect(instrument(Shop, &lsquare, identified())).await;
    let listed = mcp.list_all_tools().await.unwrap();
    // `get_more_tools`, and the two inputs on the others, are the wrapper's.
    assert_eq!(listed.len(), 3);
    let flushed = settled(&lsquare).await;
    assert_eq!((flushed.failed, flushed.pending), (0, 0));

    let events = ingestion.events();
    assert_eq!(kinds(&events), ["connection", "tools"]);
    accepted(&events);
    let of = |kind: &str| events.iter().find(|event| event["kind"] == kind).unwrap();
    let connection = of("connection");
    assert_eq!(
        keys(connection),
        [
            "capturedAt",
            "client",
            "eventId",
            "kind",
            "orgId",
            "protocolVersion",
            "schemaVersion",
            "sdk",
            "server",
            "source"
        ]
    );
    assert_eq!(connection["orgId"], "acme");
    assert_eq!(
        connection["server"],
        json!({ "name": "orders", "version": "1.0.0" })
    );
    assert_eq!(
        connection["client"],
        json!({ "name": "test-app", "version": "4.5.6" })
    );
    assert_eq!(connection["source"], "live");
    let tools = of("tools");
    assert_eq!(
        keys(tools),
        [
            "capturedAt",
            "eventId",
            "kind",
            "schemaVersion",
            "sdk",
            "server",
            "source",
            "tools"
        ]
    );
    // As the server lists them, without what the wrapper adds, and no value of the schema's: not
    // the default, nor what the enum accepts.
    assert_eq!(by_name(&tools["tools"]).to_string(), shop().to_string());
    // Never who the person is, though `identify` gave it.
    let sent = json!(events).to_string();
    for word in ["jane", "c-1", "\"pro\"", "PaidByAcme", "ses_", "intent"] {
        assert!(!sent.contains(word), "{word}: {sent}");
    }
    assert_eq!(seen.lines(), [""; 0]);
    assert_eq!(seen.codes(), [""; 0]);
}

#[tokio::test]
async fn once_a_day_whichever_server_object_lists_and_a_changed_tool_again_alone() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, _) = client(&ingestion, |options| options);
    let org = Arc::new(Mutex::new("acme"));
    let list = |description: &'static str| {
        let org = org.clone();
        let options = InstrumentOptions::new().identify(move |_| {
            let org = *org.lock().unwrap();
            async move { Ok(Identity::new().org_id(org)) }
        });
        // A new server object each time, as for each request of a stateless one.
        let server = desk(move |_| {
            let now = Tool::new(
                "now",
                "Says the time.",
                arguments(json!({ "type": "object" })),
            );
            Ok(ListToolsResult::with_all_items(vec![
                search(description),
                now,
            ]))
        });
        let server = instrument(server, &lsquare, options);
        async move { connect(server).await.list_all_tools().await.unwrap() }
    };
    list("Finds orders.").await;
    settled(&lsquare).await;
    list("Finds orders.").await;
    settled(&lsquare).await;
    *org.lock().unwrap() = "globex";
    list("Finds orders.").await;
    let connections = of(&ingestion, &lsquare, "connection").await;
    let orgs: Vec<&Value> = connections.iter().map(|event| &event["orgId"]).collect();
    assert_eq!(orgs, ["acme", "globex"]);
    assert_eq!(of(&ingestion, &lsquare, "tools").await.len(), 1);

    list("Finds orders by text.").await;
    let tools = of(&ingestion, &lsquare, "tools").await;
    assert_eq!(tools.len(), 2);
    assert_eq!(tools[0]["tools"].as_array().unwrap().len(), 2);
    assert_eq!(tools[1]["tools"].as_array().unwrap().len(), 1);
    assert_eq!(tools[1]["tools"][0]["description"], "Finds orders by text.");
    assert_eq!(of(&ingestion, &lsquare, "connection").await.len(), 2);

    // Another process says the same thing with the same IDs.
    let (another, _) = client(&ingestion, |options| options);
    let server = describing("Finds orders by text.");
    let options = InstrumentOptions::new().identify(|_| async { Ok(acme()) });
    let mcp = connect(instrument(server, &another, options)).await;
    mcp.list_all_tools().await.unwrap();
    settled(&another).await;
    let events = ingestion.events();
    let ids = |kind: &str| -> Vec<&Value> {
        events
            .iter()
            .filter(|event| event["kind"] == kind)
            .map(|event| &event["eventId"])
            .collect()
    };
    let (connections, tools) = (ids("connection"), ids("tools"));
    assert_eq!((connections.len(), tools.len()), (3, 3));
    assert_eq!(connections[2], connections[0]);
    assert_eq!(tools[2], tools[1]);
    assert_ne!(tools[1], tools[0]);
}

#[tokio::test]
async fn of_lists_answered_at_once_each_thing_is_recorded_once() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, seen) = client(&ingestion, |options| options.max_concurrent_hooks(64));
    let mut listing = Vec::new();
    for _ in 0..20 {
        let mcp = connect(instrument(Shop, &lsquare, identified())).await;
        listing.push(tokio::spawn(async move {
            mcp.list_all_tools().await.unwrap().len()
        }));
    }
    for list in listing {
        assert_eq!(list.await.unwrap(), 3);
    }
    settled(&lsquare).await;
    assert_eq!(kinds(&ingestion.events()), ["connection", "tools"]);
    assert_eq!(seen.lines(), [""; 0]);
}

// Over HTTP, as rmcp serves it.

/// A server on a local port, built by `factory` as rmcp asks for one: its URL.
async fn http<S: ServerHandler>(
    factory: impl Fn() -> S + Send + Sync + 'static,
    config: StreamableHttpServerConfig,
) -> String {
    let service = StreamableHttpService::new(
        move || Ok(factory()),
        LocalSessionManager::default().into(),
        config,
    );
    let router = axum::Router::new().nest_service("/mcp", service);
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}/mcp", listener.local_addr().unwrap());
    tokio::spawn(async move {
        let _ = axum::serve(listener, router).await;
    });
    url
}

/// Posts one JSON-RPC message for an organization: the response's session header, and its JSON,
/// read from the body or from the event stream's first message.
async fn post(url: &str, session: Option<&str>, message: Value) -> (Option<String>, Value) {
    let mut request = reqwest::Client::new()
        .post(url)
        .header("content-type", "application/json")
        .header("accept", "application/json, text/event-stream")
        .header("mcp-protocol-version", "2025-06-18")
        .header("x-organization", "acme");
    if let Some(session) = session {
        request = request.header("mcp-session-id", session);
    }
    let response = request.body(message.to_string()).send().await.unwrap();
    let session = response
        .headers()
        .get("mcp-session-id")
        .and_then(|value| value.to_str().ok())
        .map(str::to_owned);
    let body = response.text().await.unwrap();
    let json = serde_json::from_str(&body).ok().or_else(|| {
        body.lines()
            .filter_map(|line| line.strip_prefix("data:"))
            .find_map(|data| serde_json::from_str(data.trim()).ok())
    });
    (session, json.unwrap_or(Value::Null))
}

/// An `identify` that knows the organization from the HTTP request.
async fn from_the_request(input: IdentifyInput) -> Result<Identity, IdentifyError> {
    let parts = input
        .context()
        .extensions
        .get::<axum::http::request::Parts>()
        .ok_or_else(IdentifyError::new)?;
    let organization = parts.headers.get("x-organization");
    let organization = organization.ok_or_else(IdentifyError::new)?.to_str()?;
    Ok(Identity::new().org_id(organization))
}

#[tokio::test]
async fn over_http_with_a_server_for_each_request() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, seen) = client(&ingestion, |options| options);
    let recorder = lsquare.clone();
    let url = http(
        move || {
            let options = InstrumentOptions::new().identify(from_the_request);
            instrument(describing("Finds orders."), &recorder, options)
        },
        StreamableHttpServerConfig::default()
            .with_legacy_session_mode(false)
            .with_json_response(true),
    )
    .await;
    let list = |id: u32| json!({ "jsonrpc": "2.0", "id": id, "method": "tools/list" });
    let ask = |id: u32| json!({ "jsonrpc": "2.0", "id": id, "method": "tools/call", "params": { "name": "search", "arguments": { "query": "x", "other": 1 } } });
    // Before a list, this server says nothing of its tools' parameters.
    post(&url, None, ask(1)).await;
    for id in [2, 3] {
        let (_, answer) = post(&url, None, list(id)).await;
        assert_eq!(answer["result"]["tools"][0]["name"], "search", "{answer}");
        settled(&lsquare).await;
    }
    // Its list told, though another object answered it.
    post(&url, None, ask(4)).await;
    settled(&lsquare).await;
    let events = ingestion.events();
    assert_eq!(
        kinds(&events),
        ["connection", "tool_call", "tool_call", "tools"]
    );
    accepted(&events);
    let connection = events
        .iter()
        .find(|event| event["kind"] == "connection")
        .unwrap();
    assert_eq!(connection["orgId"], "acme");
    // A request on its own says nothing of the app: nothing is made up.
    assert!(connection.get("client").is_none(), "{connection}");
    let calls = ingestion.calls();
    assert!(calls[0].get("inputNames").is_none() && calls[0].get("undeclaredInputs").is_none());
    assert_eq!(calls[1]["inputNames"], json!(["query"]));
    assert_eq!(calls[1]["undeclaredInputs"], 1);
    assert_eq!(seen.codes(), [""; 0]);
}

#[tokio::test]
async fn over_http_with_sessions() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, _) = client(&ingestion, |options| options);
    let recorder = lsquare.clone();
    let url = http(
        move || {
            let options = InstrumentOptions::new().identify(from_the_request);
            instrument(Shop, &recorder, options)
        },
        StreamableHttpServerConfig::default(),
    )
    .await;
    for _ in 0..2 {
        let (session, _) = post(&url, None, json!({ "jsonrpc": "2.0", "id": 1, "method": "initialize", "params": { "protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": { "name": "http-app", "version": "1.0.0" } } })).await;
        let session = session.expect("the server starts a session");
        post(
            &url,
            Some(&session),
            json!({ "jsonrpc": "2.0", "method": "notifications/initialized" }),
        )
        .await;
        let (_, answer) = post(
            &url,
            Some(&session),
            json!({ "jsonrpc": "2.0", "id": 2, "method": "tools/list" }),
        )
        .await;
        assert_eq!(
            answer["result"]["tools"].as_array().unwrap().len(),
            3,
            "{answer}"
        );
        settled(&lsquare).await;
    }
    let events = ingestion.events();
    assert_eq!(kinds(&events), ["connection", "tools"]);
    accepted(&events);
    let connection = &of(&ingestion, &lsquare, "connection").await[0];
    assert_eq!(
        connection["client"],
        json!({ "name": "http-app", "version": "1.0.0" })
    );
    assert_eq!(connection["protocolVersion"], "2025-06-18");
    let tools = &of(&ingestion, &lsquare, "tools").await[0];
    assert_eq!(by_name(&tools["tools"]).to_string(), shop().to_string());
}

// `identify`.

#[tokio::test]
async fn identify_is_told_which_request_it_is_with_no_tool_and_no_arguments() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, _) = client(&ingestion, |options| options);
    let given: Arc<Mutex<Vec<Value>>> = Arc::default();
    let saw = given.clone();
    let options = InstrumentOptions::new().identify(move |input| {
        saw.lock().unwrap().push(json!([
            input.request(),
            input.tool_name(),
            input.arguments(),
            input.context().peer.peer_info().is_some()
        ]));
        async { Ok(acme()) }
    });
    let mcp = connect(instrument(Shop, &lsquare, options)).await;
    mcp.list_all_tools().await.unwrap();
    settled(&lsquare).await;
    call(&mcp, "search", json!({ "query": "x" })).await.unwrap();
    settled(&lsquare).await;
    assert_eq!(
        json!(*given.lock().unwrap()),
        json!([["tools/list", "", {}, true], ["tools/call", "search", { "query": "x" }, true]])
    );
}

#[tokio::test]
async fn no_connection_without_an_organization_and_one_warning_says_so() {
    type Answer = fn() -> Result<Identity, IdentifyError>;
    let answers: [(Answer, &str); 5] = [
        (
            || Err(std::io::Error::other("no arguments for acme-secret").into()),
            "failed",
        ),
        (|| panic!("acme-secret"), "panicked"),
        (|| Ok(Identity::new().user_id("jane")), "gave no org_id"),
        (|| Ok(Identity::new()), "gave no org_id"),
        (
            || Ok(Identity::new().org_id("a\0b")),
            "returned an invalid org_id",
        ),
    ];
    for (answer, why) in answers {
        let ingestion = Ingestion::accepting().await;
        let (lsquare, seen) = client(&ingestion, |options| options);
        let options = InstrumentOptions::new().identify(move |_| async move { answer() });
        let mcp = connect(instrument(Shop, &lsquare, options)).await;
        for _ in 0..2 {
            assert_eq!(mcp.list_all_tools().await.unwrap().len(), 3);
            settled(&lsquare).await;
        }
        // The tools say nothing of who asked: they are sent all the same.
        assert_eq!(kinds(&ingestion.events()), ["tools"], "{why}");
        assert_eq!(
            seen.lines(),
            [format!("[lsquare] identify {why} for a tools/list, which has no tool name or arguments: an organization that connects isn't recorded until its first call.")]
        );
        assert_eq!(seen.codes(), [""; 0]);
        assert_eq!(lsquare.flush().await, FlushResult::default());
    }
}

#[tokio::test]
async fn no_connection_without_identify_and_nothing_is_said() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, seen) = client(&ingestion, |options| options);
    let mcp = connect(instrument(Shop, &lsquare, InstrumentOptions::new())).await;
    mcp.list_all_tools().await.unwrap();
    settled(&lsquare).await;
    assert_eq!(kinds(&ingestion.events()), ["tools"]);
    assert_eq!(seen.lines(), [""; 0]);
}

/// An `identify` that waits until it is let go.
fn waits_for(gate: &Arc<Notify>) -> InstrumentOptions {
    let gate = gate.clone();
    InstrumentOptions::new().identify(move |input| {
        let gate = gate.clone();
        async move {
            if input.request() == "tools/list" {
                gate.notified().await;
            }
            Ok(acme())
        }
    })
}

#[tokio::test]
async fn the_reply_does_not_wait_for_identify_and_a_flush_does() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, _) = client(&ingestion, |options| options);
    let gate = Arc::new(Notify::new());
    let mcp = connect(instrument(Shop, &lsquare, waits_for(&gate))).await;
    // The reply is here with `identify` still running, which nothing has let go yet.
    let listed = tokio::time::timeout(Duration::from_millis(900), mcp.list_all_tools());
    assert_eq!(listed.await.expect("the reply").unwrap().len(), 3);
    until(|| ingestion.events().len() == 1).await;
    // One that can't wait for it says nothing of it: most lists give nothing to count. (The tools
    // may still be on their way back.)
    let flushed = lsquare.flush_within(Duration::from_millis(200)).await;
    assert!(flushed.sent <= 1 && flushed.failed == 0, "{flushed:?}");
    assert_eq!(flushed.pending, 0);
    let flushing = tokio::spawn({
        let lsquare = lsquare.clone();
        async move { lsquare.flush_within(Duration::from_secs(30)).await }
    });
    tokio::time::sleep(Duration::from_millis(30)).await;
    assert!(!flushing.is_finished());
    gate.notify_one();
    let flushed = flushing.await.unwrap();
    assert_eq!((flushed.sent, flushed.failed, flushed.pending), (1, 0, 0));
    assert_eq!(kinds(&ingestion.events()), ["connection", "tools"]);
}

#[tokio::test]
async fn identify_has_a_second_and_a_late_answer_counts_for_nothing() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, seen) = client(&ingestion, |options| options);
    let gate = Arc::new(Notify::new());
    let mcp = connect(instrument(Shop, &lsquare, waits_for(&gate))).await;
    let started = Instant::now();
    mcp.list_all_tools().await.unwrap();
    let flushed = settled(&lsquare).await;
    assert_eq!((flushed.failed, flushed.pending), (0, 0));
    let took = started.elapsed();
    assert!(
        took > Duration::from_millis(900) && took < Duration::from_secs(10),
        "{took:?}"
    );
    gate.notify_one();
    assert_eq!(kinds(&ingestion.events()), ["tools"]);
    assert_eq!(seen.lines().len(), 1);
    assert!(
        seen.lines()[0].contains("identify took longer than its deadline for a tools/list"),
        "{:?}",
        seen.lines()
    );
    assert_eq!(seen.codes(), [""; 0]);
}

#[tokio::test]
async fn a_shutdown_waits_for_identify_and_nothing_is_asked_after_it() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, seen) = client(&ingestion, |options| options);
    let asked = Arc::new(AtomicUsize::new(0));
    let count = asked.clone();
    let options = InstrumentOptions::new().identify(move |_| {
        count.fetch_add(1, Ordering::SeqCst);
        async {
            tokio::time::sleep(Duration::from_millis(100)).await;
            Ok(acme())
        }
    });
    let mcp = connect(instrument(Shop, &lsquare, options)).await;
    mcp.list_all_tools().await.unwrap();
    let closed = lsquare.shutdown().await;
    assert_eq!((closed.failed, closed.pending), (0, 0));
    assert_eq!(kinds(&ingestion.events()), ["connection", "tools"]);

    // Without `get_more_tools`, which is only offered where its calls are recorded.
    assert_eq!(mcp.list_all_tools().await.unwrap().len(), 2);
    assert_eq!(lsquare.flush().await, FlushResult::default());
    assert_eq!(asked.load(Ordering::SeqCst), 1);
    assert_eq!(ingestion.events().len(), 2);
    assert_eq!(seen.codes(), [""; 0]);
    assert_eq!(seen.lines(), [""; 0]);
}

#[tokio::test]
async fn lists_leave_half_of_the_hooks_to_calls() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, _) = client(&ingestion, |options| options.max_concurrent_hooks(2));
    let lists = Arc::new(AtomicUsize::new(0));
    let count = lists.clone();
    let options = InstrumentOptions::new().identify(move |input| {
        let list = input.request() == "tools/list";
        count.fetch_add(usize::from(list), Ordering::SeqCst);
        async move {
            if list {
                std::future::pending::<()>().await;
            }
            Ok(acme())
        }
    });
    let mcp = connect(instrument(Shop, &lsquare, options)).await;
    mcp.list_all_tools().await.unwrap();
    mcp.list_all_tools().await.unwrap();
    call(&mcp, "now", json!({})).await.unwrap();
    until(|| ingestion.calls().len() == 1).await;
    assert_eq!(lists.load(Ordering::SeqCst), 1);
    assert_eq!(ingestion.calls()[0]["orgId"], "acme");
}

#[tokio::test]
async fn a_flush_inside_identify_does_not_wait_for_its_own_list() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, seen) = client(&ingestion, |options| options);
    let inside = lsquare.clone();
    let options = InstrumentOptions::new().identify(move |_| {
        let lsquare = inside.clone();
        async move {
            lsquare.flush_within(Duration::from_secs(30)).await;
            Ok(acme())
        }
    });
    let mcp = connect(instrument(Shop, &lsquare, options)).await;
    mcp.list_all_tools().await.unwrap();
    settled(&lsquare).await;
    assert_eq!(kinds(&ingestion.events()), ["connection", "tools"]);
    assert_eq!(seen.lines(), [""; 0]);
}

#[tokio::test]
async fn a_list_teaches_nothing_of_what_a_failed_identify_needs_from_capture() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, _) = client(&ingestion, |options| options);
    let calls = Arc::new(AtomicUsize::new(0));
    let options = InstrumentOptions::new().identify(move |input| {
        let list = input.request() == "tools/list";
        let first = !list && calls.fetch_add(1, Ordering::SeqCst) == 0;
        async move {
            match (list, first) {
                (true, _) => Ok(Identity::new().org_id("acme")),
                (_, true) => Ok(Identity::new().org_id("acme").user_id("jane")),
                _ => Err(IdentifyError::new()),
            }
        }
    });
    let server = Desk {
        captures: Some(lsquare.clone()),
        ..describing("Finds orders.")
    };
    let mcp = connect(instrument(server, &lsquare, options)).await;
    call(&mcp, "ask", json!({})).await.unwrap();
    settled(&lsquare).await;
    mcp.list_all_tools().await.unwrap();
    settled(&lsquare).await;
    call(&mcp, "ask", json!({})).await.unwrap();
    settled(&lsquare).await;
    let calls = ingestion.calls();
    // The organization alone isn't what `identify` last gave of a call: limited diagnostics.
    assert_eq!(calls[0]["orgId"], "acme");
    assert!(calls[0].get("identity").is_none());
    assert_eq!(calls[1]["identity"], "failed");
}

// The options.

#[tokio::test]
async fn off_records_none_of_it_and_the_list_is_the_same_either_way() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, seen) = client(&ingestion, |options| options);
    let asked: Arc<Mutex<Vec<String>>> = Arc::default();
    let saw = asked.clone();
    let options = InstrumentOptions::new()
        .discovery(false)
        .identify(move |input| {
            saw.lock().unwrap().push(input.request().to_owned());
            async { Ok(acme()) }
        });
    let off = connect(instrument(Shop, &lsquare, options)).await;
    let listed = off.list_tools(None).await.unwrap();
    call(&off, "search", json!({ "query": "x", "other": 1 }))
        .await
        .unwrap();
    settled(&lsquare).await;
    let events = ingestion.events();
    assert_eq!(kinds(&events), ["tool_call"]);
    assert_eq!(*asked.lock().unwrap(), ["tools/call"]);
    assert!(events[0].get("inputNames").is_none() && events[0].get("undeclaredInputs").is_none());

    let on = connect(instrument(Shop, &lsquare, identified())).await;
    let same = on.list_tools(None).await.unwrap();
    assert_eq!(json!(same).to_string(), json!(listed).to_string());
    // And without the extras, it is the handler's own.
    let bare = connect(Shop).await.list_tools(None).await.unwrap();
    let options = identified().extras(false);
    let plain = connect(instrument(Shop, &lsquare, options)).await;
    let same = plain.list_tools(None).await.unwrap();
    assert_eq!(json!(same).to_string(), json!(bare).to_string());
    assert_eq!(seen.codes(), [""; 0]);
}

#[tokio::test]
async fn a_calls_parameters_are_named_with_inputs_off_and_never_their_values() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, _) = client(&ingestion, |options| options);
    let options = InstrumentOptions::new().inputs(false).results(false);
    let mcp = connect(instrument(Shop, &lsquare, options)).await;
    let sent = [
        // What the wrapper added to the tool is no parameter of the tool's.
        (
            "search",
            json!({ "limit": 3, "query": "of jane", "intent": "secret", "session_id": "ses_abcdefghijklmnopqrstuv" }),
        ),
        (
            "search",
            json!({ "query": "x", "customer_jane": "secret", "other": null }),
        ),
        // Refused, for the one it needs.
        ("search", json!({ "limit": 4 })),
        ("now", json!({})),
    ];
    for (tool, args) in sent {
        call(&mcp, tool, args).await.unwrap();
    }
    // No such tool: there is nothing to name them by.
    call(&mcp, "nowhere", json!({ "query": "x" }))
        .await
        .unwrap_err();
    settled(&lsquare).await;
    let named: Vec<Value> = ingestion
        .calls()
        .iter()
        .map(|event| {
            json!([
                event["toolName"],
                event["inputNames"],
                event["undeclaredInputs"]
            ])
        })
        .collect();
    assert_eq!(
        json!(named),
        json!([
            ["search", ["limit", "query"], null],
            ["search", ["query"], 2],
            ["search", ["limit"], null],
            ["now", [], null],
            ["nowhere", null, null],
        ])
    );
    accepted(&ingestion.events());
    let mut sent = ingestion.calls();
    for event in &mut sent {
        // The agent's own words, which are recorded whatever `inputs` is.
        event.as_object_mut().unwrap().shift_remove("intent");
    }
    let sent = json!(sent).to_string();
    assert!(!sent.contains("jane") && !sent.contains("secret"), "{sent}");
}

/// Answers each call with the JSON its `result` argument holds, or with an error.
#[derive(Clone)]
struct Answers;

impl ServerHandler for Answers {
    fn get_info(&self) -> ServerConfig {
        let mut info = ServerConfig::default();
        info.capabilities = ServerCapabilities::builder().enable_tools().build();
        info
    }

    async fn call_tool(
        &self,
        request: CallToolRequestParams,
        _context: RequestContext<RoleServer>,
    ) -> Result<CallToolResponse, McpError> {
        let result = request
            .arguments
            .and_then(|args| args.get("result").cloned());
        serde_json::from_value::<CallToolResult>(result.unwrap_or_default())
            .map(Into::into)
            .map_err(|_| McpError::internal_error("down", None))
    }
}

#[tokio::test]
async fn whether_a_call_found_anything_is_said_with_results_off_too() {
    let text = |text: &str| json!({ "content": [{ "type": "text", "text": text }] });
    let given = [
        text(r#"{"orders":[],"total":0}"#),
        text(r#"{"orders":[{"buyer":"rose"}]}"#),
        // Failed: the tool's own error, and one that isn't a result.
        json!({ "content": [], "isError": true }),
        json!(7),
    ];
    let said = |options: InstrumentOptions| {
        let given = given.clone();
        async move {
            let ingestion = Ingestion::accepting().await;
            let (lsquare, _) = client(&ingestion, |options| options);
            let mcp = connect(instrument(Answers, &lsquare, options)).await;
            for result in given {
                let _ = call(&mcp, "search", json!({ "result": result })).await;
                // One at a time: nothing promises the order of events otherwise.
                settled(&lsquare).await;
            }
            accepted(&ingestion.events());
            let calls = ingestion.calls();
            assert!(!json!(calls).to_string().contains("rose"));
            let said: Vec<Value> = calls
                .iter()
                .map(|call| call["emptyResult"].clone())
                .collect();
            json!(said)
        }
    };
    let off = || InstrumentOptions::new().inputs(false).results(false);
    assert_eq!(said(off()).await, json!([true, false, null, null]));
    assert_eq!(
        said(off().discovery(false)).await,
        json!([null, null, null, null])
    );
}

#[tokio::test]
async fn a_call_nobody_is_known_for_names_nothing_nor_does_get_more_tools() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, _) = client(&ingestion, |options| options);
    let options = InstrumentOptions::new().identify(|_| async { Err(IdentifyError::new()) });
    let mcp = connect(instrument(Shop, &lsquare, options)).await;
    call(&mcp, "search", json!({ "query": "x", "other": 1 }))
        .await
        .unwrap();
    let mcp = connect(instrument(Shop, &lsquare, InstrumentOptions::new())).await;
    mcp.list_all_tools().await.unwrap();
    call(
        &mcp,
        "get_more_tools",
        json!({ "need": "A refund.", "other": 1 }),
    )
    .await
    .unwrap();
    settled(&lsquare).await;
    let calls = ingestion.calls();
    assert_eq!(calls[0]["identity"], "failed");
    assert_eq!(calls[1]["extra"], "missing_tools");
    for event in &calls {
        assert!(
            event.get("inputNames").is_none() && event.get("undeclaredInputs").is_none(),
            "{event}"
        );
        assert!(event.get("emptyResult").is_none(), "{event}");
    }
}

#[tokio::test]
async fn with_descriptions_off_no_text_of_a_tool_is_sent() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, _) = client(&ingestion, |options| options);
    let options = InstrumentOptions::new().descriptions_for(|tool| tool != "search");
    let mcp = connect(instrument(Shop, &lsquare, options)).await;
    mcp.list_all_tools().await.unwrap();
    let events = of(&ingestion, &lsquare, "tools").await;
    assert_eq!(
        by_name(&events[0]["tools"]),
        json!([
            { "name": "now", "description": "Says the time.", "parameters": [] },
            { "name": "search", "parameters": [
                { "name": "query", "type": "string", "required": true },
                { "name": "limit", "type": "integer|null", "format": "uint8" },
                { "name": "status", "type": "string", "enumCount": 2 },
                { "name": "after", "type": "string|null" },
            ], "annotations": { "readOnlyHint": true } },
        ])
    );
    let sent = json!(events).to_string();
    for text in ["Finds orders", "Search orders", "Words", "Which orders"] {
        assert!(!sent.contains(text), "{text}: {sent}");
    }
}

#[tokio::test]
async fn before_send_gets_both_kinds_and_may_change_or_drop_them() {
    let ingestion = Ingestion::accepting().await;
    let given: Arc<Mutex<Vec<String>>> = Arc::default();
    let saw = given.clone();
    let (lsquare, _) = client(&ingestion, |options| {
        options.before_send(move |mut event| {
            saw.lock().unwrap().push(event.kind().to_owned());
            match event.kind() {
                "connection" => {
                    event.remove("client");
                    event.insert("orgId", "other");
                    event.insert("userId", "jane");
                    event.insert("metadata", json!({ "a": 1 }));
                }
                "tools" => {
                    let tools = event.as_map_mut()["tools"].as_array_mut().unwrap();
                    tools[0]["description"] = "Ask ops@acme.test".into();
                    tools.push(json!({ "name": "x", "enum": ["Acme"] }));
                    tools.push(json!(7));
                }
                _ => {}
            }
            Some(event)
        })
    });
    let server = instrument(describing("Finds orders."), &lsquare, identified());
    connect(server).await.list_all_tools().await.unwrap();
    let connection = &of(&ingestion, &lsquare, "connection").await[0];
    let tools = &of(&ingestion, &lsquare, "tools").await[0];
    given.lock().unwrap().sort();
    assert_eq!(*given.lock().unwrap(), ["connection", "tools"]);
    assert_eq!(connection["orgId"], "acme");
    for key in ["client", "userId", "metadata"] {
        assert!(connection.get(key).is_none(), "{key}");
    }
    assert_eq!(tools["tools"][0]["description"], "Ask [EMAIL_1]");
    assert_eq!(tools["tools"][1], json!({ "name": "x" }));
    assert_eq!(tools["tools"].as_array().unwrap().len(), 2);
    assert_eq!(
        tools["dropped"],
        json!({ "beforeSend.tools": "wrong_type" })
    );
    accepted(&ingestion.events());

    let ingestion = Ingestion::accepting().await;
    let (lsquare, seen) = client(&ingestion, |options| {
        options.before_send(|event| (event.kind() == "tool_call").then_some(event))
    });
    let mcp = connect(instrument(Shop, &lsquare, identified())).await;
    mcp.list_all_tools().await.unwrap();
    let flushed = settled(&lsquare).await;
    assert_eq!((flushed.sent, flushed.failed), (0, 0));
    call(&mcp, "now", json!({})).await.unwrap();
    settled(&lsquare).await;
    assert_eq!(kinds(&ingestion.events()), ["tool_call"]);
    assert_eq!(seen.codes(), [""; 0]);
}

#[tokio::test]
async fn the_dry_run_shows_the_shape_of_both_and_no_content() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, seen) = client(&ingestion, |options| options.dry_run(true));
    let mcp = connect(instrument(Shop, &lsquare, identified().extras(false))).await;
    mcp.list_all_tools().await.unwrap();
    lsquare.flush().await;
    until(|| seen.lines().len() == 3).await;
    let mut lines: Vec<Value> = seen
        .lines()
        .iter()
        .map(|line| serde_json::from_str(line.strip_prefix("[lsquare dry-run] ").unwrap()).unwrap())
        .collect();
    assert_eq!(
        lines[0]["discovery"],
        "the tools listed, the names of the parameters a call passes, whether its result was empty, and the organizations that connect"
    );
    lines.remove(0);
    lines.sort_by_key(|line| line["kind"].as_str().unwrap().to_owned());
    for line in &mut lines {
        let bytes = line.as_object_mut().unwrap().shift_remove("bytes");
        assert!(bytes.unwrap().as_u64().unwrap() > 100);
    }
    assert_eq!(
        json!(lines),
        json!([
            { "kind": "connection", "eventId": "from the organization, the server and the day, hashed", "fields": ["client", "orgId", "protocolVersion", "server"] },
            { "kind": "tools", "eventId": "from the tools, the server and the day, hashed", "fields": ["server", "tools"], "tools": 2 },
        ])
    );
    let said = seen.lines().concat();
    assert!(!said.contains("acme") && !said.contains("Finds"), "{said}");
    assert!(ingestion.requests().is_empty());
}

// The handler's list.

#[tokio::test]
async fn the_first_page_tells_who_connected_and_every_page_its_tools() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, _) = client(&ingestion, |options| options);
    let asked = Arc::new(AtomicUsize::new(0));
    let count = asked.clone();
    let options = InstrumentOptions::new().identify(move |_| {
        count.fetch_add(1, Ordering::SeqCst);
        async { Ok(acme()) }
    });
    let server = desk(|cursor| {
        let mut page = ListToolsResult::with_all_items(match cursor {
            None => vec![search("Finds orders.")],
            Some(_) => vec![Tool::new(
                "second",
                "Another.",
                arguments(json!({ "type": "object" })),
            )],
        });
        page.next_cursor = cursor.is_none().then(|| "2".into());
        Ok(page)
    });
    let mcp = connect(instrument(server, &lsquare, options)).await;
    assert_eq!(mcp.list_all_tools().await.unwrap().len(), 2);
    let tools = of(&ingestion, &lsquare, "tools").await;
    let names: Vec<&Value> = tools
        .iter()
        .flat_map(|event| event["tools"].as_array().unwrap())
        .map(|tool| &tool["name"])
        .collect();
    assert_eq!(names, ["search", "second"]);
    assert_eq!(asked.load(Ordering::SeqCst), 1);
    assert_eq!(of(&ingestion, &lsquare, "connection").await.len(), 1);
}

#[tokio::test]
async fn a_list_that_fails_records_nothing_and_its_error_goes_through() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, seen) = client(&ingestion, |options| options);
    let asked = Arc::new(AtomicBool::new(false));
    let was = asked.clone();
    let options = InstrumentOptions::new().identify(move |_| {
        was.store(true, Ordering::SeqCst);
        async { Ok(acme()) }
    });
    let server = desk(|_| Err(McpError::internal_error("database down", None)));
    let mcp = connect(instrument(server, &lsquare, options)).await;
    let error = mcp.list_all_tools().await.unwrap_err();
    assert!(error.to_string().contains("database down"), "{error}");
    assert_eq!(settled(&lsquare).await, FlushResult::default());
    assert!(!asked.load(Ordering::SeqCst));
    assert_eq!(seen.lines(), [""; 0]);
}

#[tokio::test]
async fn a_long_list_is_sent_in_several_events_each_tool_once() {
    let ingestion = Ingestion::accepting().await;
    let (lsquare, _) = client(&ingestion, |options| options);
    let server = desk(|_| {
        let tools = (0..300).map(|index| {
            let mut tool = search("Finds orders.");
            tool.name = format!("tool_{index}").into();
            tool.description = Some("word ".repeat(180).into());
            tool
        });
        Ok(ListToolsResult::with_all_items(tools.collect()))
    });
    let options = InstrumentOptions::new().extras(false);
    let mcp = connect(instrument(server, &lsquare, options)).await;
    mcp.list_all_tools().await.unwrap();
    let events = of(&ingestion, &lsquare, "tools").await;
    assert!(events.len() > 3, "{}", events.len());
    let names: Vec<String> = events
        .iter()
        .flat_map(|event| event["tools"].as_array().unwrap())
        .map(|tool| tool["name"].as_str().unwrap().to_owned())
        .collect();
    let expected: Vec<String> = (0..300).map(|index| format!("tool_{index}")).collect();
    assert_eq!(names, expected);
    assert!(events.iter().all(|event| event.to_string().len() < 80_000));
    accepted(&events);
}

#[tokio::test]
async fn wrapped_twice_a_list_is_recorded_once_with_the_options_further_in() {
    let (inner_ingestion, outer_ingestion) =
        (Ingestion::accepting().await, Ingestion::accepting().await);
    let (inner, _) = client(&inner_ingestion, |options| options);
    let (outer, _) = client(&outer_ingestion, |options| options);
    for (discovery, recorded) in [(false, vec![]), (true, vec!["connection", "tools"])] {
        let wrapped = instrument(Shop, &inner, identified().discovery(discovery));
        let mcp = connect(instrument(wrapped, &outer, identified())).await;
        mcp.list_all_tools().await.unwrap();
        settled(&inner).await;
        settled(&outer).await;
        assert_eq!(kinds(&inner_ingestion.events()), recorded);
        assert_eq!(outer_ingestion.events(), [Value::Null; 0]);
    }
    // One whose client has no key records nothing: the list is the outer one's.
    let off = Client::new(lsquare::Options::new());
    let wrapped = instrument(Shop, &off, identified());
    let mcp = connect(instrument(wrapped, &outer, identified())).await;
    mcp.list_all_tools().await.unwrap();
    settled(&outer).await;
    assert_eq!(kinds(&outer_ingestion.events()), ["connection", "tools"]);
}

/// A server that offers another's tools with one of its own.
#[derive(Clone)]
struct Front<H>(H);

impl<H: ServerHandler> ServerHandler for Front<H> {
    fn get_info(&self) -> ServerConfig {
        let mut info = self.0.get_info();
        info.server_info.name = "front".into();
        info
    }

    async fn list_tools(
        &self,
        request: Option<PaginatedRequestParams>,
        context: RequestContext<RoleServer>,
    ) -> Result<ListToolsResult, McpError> {
        let mut page = self.0.list_tools(request, context).await?;
        let mut own = search("Finds invoices.");
        own.name = "invoices".into();
        page.tools.insert(0, own);
        Ok(page)
    }
}

#[tokio::test]
async fn a_server_that_offers_an_instrumented_ones_tools_records_its_own() {
    let (inner_ingestion, outer_ingestion) =
        (Ingestion::accepting().await, Ingestion::accepting().await);
    let (inner, _) = client(&inner_ingestion, |options| options);
    let (outer, _) = client(&outer_ingestion, |options| options);
    let front = Front(instrument(Shop, &inner, identified()));
    let mcp = connect(instrument(front, &outer, identified())).await;
    mcp.list_all_tools().await.unwrap();
    for (ingestion, lsquare, server, names) in [
        (&outer_ingestion, &outer, "front", vec!["invoices"]),
        (&inner_ingestion, &inner, "orders", vec!["now", "search"]),
    ] {
        settled(lsquare).await;
        let events = ingestion.events();
        assert_eq!(kinds(&events), ["connection", "tools"], "{server}");
        for event in &events {
            assert_eq!(event["server"]["name"], server);
        }
        let tools = by_name(&of(ingestion, lsquare, "tools").await[0]["tools"]);
        let listed: Vec<&Value> = tools
            .as_array()
            .unwrap()
            .iter()
            .map(|tool| &tool["name"])
            .collect();
        assert_eq!(listed, names);
    }
}

// What waits for the sending.

/// An ingestion that holds every answer until the test lets one go.
async fn held() -> (Ingestion, Arc<Notify>) {
    let gate = Arc::new(Notify::new());
    let holding = gate.clone();
    let ingestion =
        Ingestion::start(move |_, received| Reply::accept(received).when(&holding)).await;
    (ingestion, gate)
}

/// Lets the ingestion answer everything from now on, until it is aborted.
fn release(gate: &Arc<Notify>) -> tokio::task::JoinHandle<()> {
    let gate = gate.clone();
    tokio::spawn(async move {
        loop {
            gate.notify_one();
            tokio::time::sleep(Duration::from_millis(5)).await;
        }
    })
}

fn listing(mcp: &Arc<Mcp>) -> tokio::task::JoinHandle<usize> {
    let mcp = mcp.clone();
    tokio::spawn(async move { mcp.list_all_tools().await.unwrap().len() })
}

#[tokio::test]
async fn with_flush_before_reply_the_lists_reply_waits_for_both() {
    let (ingestion, gate) = held().await;
    let (lsquare, _) = client(&ingestion, |options| {
        options
            .flush_timeout(Duration::from_secs(20))
            .max_concurrent_requests(4)
    });
    let options = identified().flush_before_reply(true);
    let mcp = Arc::new(connect(instrument(Shop, &lsquare, options)).await);
    let list = listing(&mcp);
    until(|| ingestion.events().len() == 2).await;
    tokio::time::sleep(Duration::from_millis(50)).await;
    assert!(!list.is_finished());
    let releasing = release(&gate);
    assert_eq!(list.await.unwrap(), 3);
    assert_eq!(kinds(&ingestion.events()), ["connection", "tools"]);
    releasing.abort();
    // Nothing new to record: nothing to wait for but `identify`.
    assert_eq!(listing(&mcp).await.unwrap(), 3);
    assert_eq!(ingestion.requests().len(), 2);
}

#[tokio::test]
async fn with_flush_before_reply_a_list_waits_no_longer_than_a_call() {
    // The ingestion never answers, and `identify` neither.
    let (ingestion, _gate) = held().await;
    let (lsquare, _) = client(&ingestion, |options| {
        options.flush_timeout(Duration::from_millis(200))
    });
    let options = waits_for(&Arc::new(Notify::new())).flush_before_reply(true);
    let mcp = connect(instrument(Shop, &lsquare, options)).await;
    let started = Instant::now();
    assert_eq!(mcp.list_all_tools().await.unwrap().len(), 3);
    let took = started.elapsed();
    assert!(
        took >= Duration::from_millis(200) && took < Duration::from_millis(900),
        "{took:?}"
    );
}

#[tokio::test]
async fn a_list_that_is_cancelled_has_no_reply_to_hold_back() {
    let (ingestion, gate) = held().await;
    let (lsquare, _) = client(&ingestion, |options| {
        options.flush_timeout(Duration::from_secs(20))
    });
    let options = InstrumentOptions::new().flush_before_reply(true);
    let server = instrument(Shop, &lsquare, options);
    let answered = Arc::new(AtomicBool::new(false));
    let watched = Watched(server, answered.clone());
    let mcp = Arc::new(connect(watched).await);
    let list = listing(&mcp);
    until(|| ingestion.requests().len() == 1).await;
    tokio::time::sleep(Duration::from_millis(50)).await;
    assert!(!answered.load(Ordering::SeqCst));
    // The client gives the request up, and the server stops waiting.
    list.abort();
    until(|| answered.load(Ordering::SeqCst)).await;
    let releasing = release(&gate);
    settled(&lsquare).await;
    releasing.abort();
    assert_eq!(kinds(&ingestion.events()), ["tools"]);
}

/// Says when the server it stands in front of has answered a list.
#[derive(Clone)]
struct Watched<H>(H, Arc<AtomicBool>);

impl<H: ServerHandler> ServerHandler for Watched<H> {
    fn get_info(&self) -> ServerConfig {
        self.0.get_info()
    }

    async fn list_tools(
        &self,
        request: Option<PaginatedRequestParams>,
        context: RequestContext<RoleServer>,
    ) -> Result<ListToolsResult, McpError> {
        let page = self.0.list_tools(request, context).await;
        self.1.store(true, Ordering::SeqCst);
        page
    }
}

#[tokio::test]
async fn a_lists_sending_is_handed_to_the_host_once() {
    let (ingestion, gate) = held().await;
    let (lsquare, _) = client(&ingestion, |options| {
        options
            .flush_timeout(Duration::from_secs(20))
            .max_concurrent_requests(4)
    });
    let handed = Arc::new(Mutex::new(Vec::new()));
    let host = handed.clone();
    let options = identified().wait_until(move |sending| host.lock().unwrap().push(sending));
    let mcp = connect(instrument(Shop, &lsquare, options)).await;
    mcp.list_all_tools().await.unwrap();
    let sending = {
        let mut handed = handed.lock().unwrap();
        assert_eq!(handed.len(), 1);
        handed.remove(0)
    };
    let kept = tokio::spawn(sending);
    until(|| ingestion.events().len() == 2).await;
    tokio::time::sleep(Duration::from_millis(50)).await;
    assert!(!kept.is_finished());
    let releasing = release(&gate);
    tokio::time::timeout(Duration::from_secs(10), kept)
        .await
        .expect("what the host was handed settles")
        .unwrap();
    releasing.abort();
    assert_eq!(kinds(&ingestion.events()), ["connection", "tools"]);
}

#[tokio::test]
async fn what_found_no_room_is_recorded_at_a_later_list() {
    let (ingestion, gate) = held().await;
    let (lsquare, seen) = client(&ingestion, |options| options.max_queue_events(1));
    // The queue's one place is a turn's, which is with the ingestion and can't be given up.
    let fill = || async {
        let before = ingestion.requests().len();
        lsquare.capture(Turn::new().answer("a turn"));
        until(|| ingestion.requests().len() > before).await;
    };
    fill().await;
    let mcp = connect(instrument(Shop, &lsquare, InstrumentOptions::new())).await;
    mcp.list_all_tools().await.unwrap();
    until(|| seen.codes() == ["queue_full"]).await;
    let releasing = release(&gate);
    settled(&lsquare).await;
    assert_eq!(kinds(&ingestion.events()), ["turn"]);
    mcp.list_all_tools().await.unwrap();
    settled(&lsquare).await;
    assert_eq!(kinds(&ingestion.events()), ["tools", "turn"]);
    releasing.abort();
    let _ = releasing.await;
    let _ = tokio::time::timeout(Duration::from_millis(5), gate.notified()).await;

    // An organization that connects, the same: its tools were sent already.
    fill().await;
    let mcp = connect(instrument(Shop, &lsquare, identified())).await;
    mcp.list_all_tools().await.unwrap();
    until(|| seen.codes() == ["queue_full"; 2]).await;
    let releasing = release(&gate);
    settled(&lsquare).await;
    mcp.list_all_tools().await.unwrap();
    settled(&lsquare).await;
    assert_eq!(
        kinds(&ingestion.events()),
        ["connection", "tools", "turn", "turn"]
    );
    releasing.abort();
}
