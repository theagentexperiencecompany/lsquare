# lsquare

Record every tool call your MCP server handles in LSquare. A beta for Rust: it records tool
calls on servers built with [`rmcp`](https://crates.io/crates/rmcp), the official Rust MCP SDK, and
the turns of an agent your own code runs, with [`capture()`](#agent-turns-capture). What the other
SDKs do that this one doesn't yet is [below](#not-yet-supported). LSquare is an invite-only beta,
so [request access](https://lsquare.io) to get an API key.

- One line per MCP server. Nothing the SDK does can make a tool call fail: it never panics, and
  the handler's answer, error or panic reaches the client as it would without it.
- Two optional inputs on your tools, `session_id` and `intent`, say which calls belong to one task
  and why each was made, and one more tool, `get_more_tools`, lets agents say what they needed and
  found no tool for ([the extras](#the-extras)). `extras(false)` leaves your server as it is.
- A tool's reply never waits on the network unless you ask it to
  ([hosts that stop after the reply](#hosts-that-stop-after-the-reply)), nor does `capture()`, and
  `flush()` waits up to 2 seconds by default.
- Common private data is redacted, and long values shortened, before anything leaves your process.
- Tokio, with timers and IO as `#[tokio::main]` enables them, and `rmcp` 3.11 to 3.17. Rust 1.88 or
  later.
- Events are stored in the United States. If you serve customers in the EU, take that into account.

## Quickstart

A server with one tool, served over HTTP on your machine, and one call to it with `curl`. It is
[`examples/weather.rs`](examples/weather.rs), which `cargo run --example weather` runs from this
folder.

1. **Add** `lsquare` beside `rmcp`:

   ```sh
   cargo add lsquare
   ```

   ```sh
   cargo add rmcp@~3.17 --features server,macros,transport-streamable-http-server
   ```

   The second is for a new project: a server already on `rmcp` 3.11 to 3.17 keeps the version it
   has ([before 3.15](#on-rmcp-before-315), keep its `Cargo.lock` too). `lsquare` is a beta: its
   only version on crates.io is a pre-release, which `cargo add` picks while there is no stable
   one. A requirement written by hand needs the version in full, as `cargo add` writes it
   (`lsquare = "0.2.0-beta.10"`): one such as `"0.2"` doesn't match a pre-release.

2. **Instrument the server:**

   ```rust
   use lsquare::mcp::{instrument, InstrumentOptions};

   let lsquare = lsquare::Client::new(lsquare::Options::new().api_key(std::env::var("LSQUARE_KEY").ok()));

   // A new server for each session, as rmcp serves them over HTTP; instrument each one.
   let recorder = lsquare.clone();
   let service = StreamableHttpService::new(
       move || Ok(instrument(Weather, &recorder, InstrumentOptions::new())),
       LocalSessionManager::default().into(),
       StreamableHttpServerConfig::default().with_legacy_session_mode(false).with_json_response(true),
   );
   ```

3. **See the first event, in dry run**, where nothing is sent:

   ```sh
   LSQUARE_DRY_RUN=1 cargo run --example weather
   ```

   In another terminal, call the tool:

   ```sh
   curl -s http://127.0.0.1:3000/mcp -H 'content-type: application/json' -H 'accept: application/json, text/event-stream' -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_forecast","arguments":{"city":"Lisbon"}}}'
   ```

   The reply is your tool's result, and after it a line that gives the agent an ID for its task,
   since this call was sent without one ([the extras](#the-extras)). The server's terminal shows a
   line for what `instrument()` did, and one for the call's event: its fields and size, never its
   content or IDs.

   ```
   [lsquare dry-run] {"server":"weather","records":"every tools/call","discovery":"the tools listed, the names of the parameters a call passes, whether its result was empty","extras":{"on":["session_id","intent","get_more_tools"],"for":"tools the handler's get_tool gives a definition for, whose input schema is an object of named properties without an input of that name","get_more_tools":"listed and answered while the handler's get_tool gives a definition for a tool of its own and none of that name, and inputs are recorded for it"}}
   [lsquare dry-run] {"kind":"tool_call","eventId":"the call","fields":["callId","durationMs","emptyResult","input","inputNames","protocolVersion","result","server","sessionId","sessionSource","status","toolDescription","toolName","userAgent"],"bytes":714}
   ```

4. **Send it.** Stop the server, start it again with your project key instead of dry run, and call
   the tool again:

   ```sh
   LSQUARE_KEY=lsq_your_key cargo run --example weather
   ```

   Nothing is printed when LSquare accepts an event. A problem is logged as one `[lsquare]` line,
   such as `[lsquare] send_failed: LSquare answered 401; not retried.` for a key it doesn't know.

Without a key, and outside dry run, the client is disabled: `instrument()` passes every call
straight to your handler, with one warning when the client is made. The SDK's lines go to standard
error, so a stdio server's standard output stays clean.

**Before the process exits, `lsquare.shutdown().await`.** Events are sent from tasks on your Tokio
runtime: what is still queued when the runtime ends is lost. For a stdio server:

```rust
let running = instrument(Weather, &lsquare, InstrumentOptions::new()).serve(rmcp::transport::stdio()).await?;
running.waiting().await?;
lsquare.shutdown().await;
```

### On `rmcp` before 3.15

`rmcp` 3.11 to 3.14 take any later `rmcp-macros` 3.x, and a server on them can fail to build with
the newest, with `lsquare` or without it: on 3.11 and 3.12 with ``cannot find function
`reject_cursor` ``, and on 3.13 and 3.14, if it has prompts, with ``no associated function or
constant named `from_request` ``. It happens when a requirement such as `~3.12` keeps `rmcp` there
and nothing keeps its macros: without a `Cargo.lock`, or after `cargo update`. Move the server to
`rmcp` 3.17, which always takes macros of its own version, or give the macros the version its
`rmcp` has:

```sh
cargo update -p rmcp-macros --precise 3.12.1
```

## MCP servers

`instrument(handler, &client, options)` takes any `rmcp::ServerHandler` and returns one, so it goes
wherever the handler went: `.serve(transport)`, or the factory of a `StreamableHttpService`. It
records `call_tool` and [what `list_tools` gives](#who-connects-and-what-theyre-offered), adds [the
extras](#the-extras) to both, and passes every other method on to your handler unchanged. A handler
instrumented twice, one wrapper inside the other, is recorded once, by the inner one and with its
options, which decide the extras too, also after that one's client was shut down (where the outer
one passes the call on from a task of its own, each records it); another tool your handler calls on
its way is an event of its own. Each `tools/call` becomes one `tool_call` event:

| Field | What it holds |
| --- | --- |
| `toolName`, `status`, `durationMs` | The tool, `completed` or `error`, and how long the handler took, on a monotonic clock |
| `toolDescription` | The tool's description as agents were listed it: the registered tool's (`get_tool`, which `#[tool_handler]` writes for you), or else the one this instance last listed. Cut at 1,000 characters |
| `serverInstructions` | The instructions your server gives clients (`get_info().instructions`), on every call whichever the tool. Read when `instrument()` is called, not on each call: your `get_info` never runs on a call's path. Cut at 2,000 characters |
| `input` | The arguments. Strings are cut at 16,000 characters |
| `inputNames`, `undeclaredInputs` | The names of the parameters the call passed, of those its tool declares, and how many others it made up: [below](#who-connects-and-what-theyre-offered) |
| `emptyResult` | Whether a completed call's result held nothing: [below](#who-connects-and-what-theyre-offered) |
| `result` | MCP's result as your handler returned it: text cut at 4,000 characters, images, audio and blobs as their size in bytes |
| `error` | For a failed call, its `category`: `protocol` (the handler returned an `ErrorData`; its `code` is kept), `tool_error` (an `isError` result), `timeout` (the request was cancelled), `thrown` (the handler panicked). Its message is kept only when both inputs and results are recorded for the tool, since it can quote either, unless the [`errors` option](#instrument-options) says otherwise |
| `client`, `protocolVersion`, `server` | The calling app as it named itself, the protocol version, and your server's name and version. A client that gave no name has none: `rmcp` fills in its own name for a request that came without one, which is left out |
| `userAgent` | Over HTTP, the request's `User-Agent`, cut at 200 characters and redacted like any text (a version of four numbers, as in `Chrome/143.0.0.0`, is masked as an IP address). On a server without sessions, it is what is left to tell apps apart, since a client on a protocol version before 2026-07-28 gives its name only in `initialize`. Many apps name themselves there, such as `acme-agent/2.1.0`. Others send the name of their HTTP library, such as `node`, so it never fills `client`. From an MCP client that runs in a browser, it says which browser and system the person uses: `event.remove("userAgent")` in `before_send` leaves it out |
| `orgId`, `userId`, `conversationId`, `metadata` | What `identify` returns, and what a [`capture()` inside the tool](#inside-a-tool) gives, which comes first |
| `agent`, `turnRef` | The turn of the agent your tool ran, from a [`capture()` inside the tool](#inside-a-tool), and that turn's key when it has a conversation and a turn ID |
| `sessionId`, `sessionSource`, `intent` | The task the call belongs to, where its ID came from (`sent`, `issued` or `protocol`), and why the agent made the call: [the extras](#the-extras) |
| `extra` | `missing_tools` on a call to the wrapper's own [`get_more_tools`](#get_more_tools-what-agents-looked-for), which has no `toolDescription` |
| `task`, `round` | A task the call created, and whether the call asked for input or brought it |

### `instrument()` options

```rust
let options = InstrumentOptions::new()
    .identify(|input| async move {
        // The MCP SDK's request context: over HTTP, its extensions hold the request's parts.
        let account = lookup(input.context()).await?;
        Ok(Identity::new().org_id(account.org).user_id(account.user))
    })
    .inputs_for(|tool| tool != "upload_document")
    .results(false);
```

| Option | Default | What it does |
| --- | --- | --- |
| `identify` | none | Who the call is for. It starts once the tool has, never before it, and is waited for at most a second after the tool returns. If it fails (any error converts with `?`), takes longer, panics or returns an invalid ID, the call is sent as limited diagnostics (its tool, status, duration and error category, nothing that could name anyone) and `on_error` is told (`identify_failed`); a [`capture()` inside the tool](#inside-a-tool) that says whose call it is keeps it whole. It gets its own copy of the arguments, as your handler gets them (without the extras' inputs). Without `identify`, arguments and results are read where they are, with one exception: with `errors` on and inputs off for a tool, the strings and numbers in its arguments are copied, to look for them in a failure's text. It is also asked as an app lists your tools, with no tool name and no arguments: [below](#who-connects-and-what-theyre-offered) |
| `inputs`, `inputs_for` | everywhere | Record arguments: everywhere, nowhere, or for the tools a function returns true for |
| `results`, `results_for` | everywhere | Record results, the same way. Off, [`emptyResult`](#who-connects-and-what-theyre-offered) is still sent |
| `errors`, `errors_for` | where inputs and results both are | Record a failed call's message, the same way, whatever `inputs` and `results` say: [below](#why-a-call-failed-with-inputs-or-results-off) |
| `descriptions`, `descriptions_for` | everywhere | Record each call's tool description, the same way |
| `instructions` | on | Record the server's instructions on each call. `instructions(false)` turns it off |
| `discovery` | on | Record who connects, what tools your server lists, the names of the parameters each call passes, and whether it found anything: [below](#who-connects-and-what-theyre-offered). `discovery(false)` turns it off |
| `extras`, `sessions`, `intent`, `missing_tools` | on | [The extras](#the-extras): `extras(false)` turns all three off, `sessions(false)`, `intent(false)` or `missing_tools(false)` one of them |
| `flush_before_reply` | off | Each reply waits for its call's event to be sent, up to the client's `flush_timeout`: for [hosts that stop after the reply](#hosts-that-stop-after-the-reply) |
| `wait_until` | none | Each call's sending is handed to the host instead, which keeps the request alive for it; the reply doesn't wait |

#### Why a call failed, with inputs or results off

A failed call's message can quote what the tool was sent and what it would have returned, so with
inputs or results off it isn't recorded. `errors(true)` records it all the same:

```rust
let options = InstrumentOptions::new().inputs(false).results(false).errors(true);
```

Where inputs aren't recorded, `[INPUT]` replaces what the message quotes of the call's arguments,
before `before_send` and redaction: `No customer called Acme Ltd` is sent as
`No customer called [INPUT]`. That can't catch everything, so turn `errors` on only for tools whose
messages you'd be happy to send. Two things can still be in one:

- **Text about your own data.** `[INPUT]` replaces only what the call was sent. A name your tool
  looked up and put in the message stays.
- **What can't be recognised.** A value your tool changed before quoting it, such as a date written
  another way, or fewer than 12 characters of a longer one.

Such a call has no message when its arguments are too many to look for: more than 5,000 values or
100,000 characters. Where inputs are recorded, the message is whole. An `isError` result, which
holds it too, is recorded only with inputs and results both on. `errors(false)` never records
either. The exact rule is in [`REDACTION.md`](../contract/REDACTION.md#a-failed-calls-text).

### Who connects, and what they're offered

An app asks a server for its tools when it connects, before any call. From that list the wrapper
records two events of their own, and the names of its parameters on each call's. It also says
whether each call found anything:

- **`connection`:** the organization `identify` gives, the calling app, the server and the protocol
  version, once a day (UTC) for each organization and server. So you can tell an organization that
  connected and never called a tool from one that never connected. It never has the user's ID, nor
  the conversation ID or metadata `identify` gives.
- **`tools`:** each tool as your handler lists it, before the extras are added: its name, title,
  description, parameters (name, type, items, whether it is required, description, format, how many
  values it allows) and MCP's four hints, once a day and again when it changes. It says nothing of
  who asked.
- **On each `tool_call`:** `inputNames`, which of its tool's parameters the call passed, in the
  order sent, and `undeclaredInputs`, how many others the agent made up, whose names aren't sent.
  With `inputs(false)` too: they are names from your own schema.
- **`emptyResult`, on each completed `tool_call`:** whether the tool found nothing, as with `[]` or
  `{"orders": [], "total": 0}`. With `results(false)` too: a yes or no, worked out on your server. A zero
  on its own (`{"balance": 0}`) is an answer, and so is a sentence like "No orders found".

Never a value: not an argument, a result, a default, an example, a constant or an allowed value from a
schema. The list goes back as it did before, without waiting.

`discovery(false)` turns all of it off: `identify` isn't asked about lists, and events are what they
were. Do that if your tools' names or parameters are private, or hold something of a customer's.
`descriptions(false)` leaves out their texts alone: descriptions, titles, and the parameters'
descriptions.

**What `identify` gets for a list.** On the first page of a list, `identify` runs in the background,
once the page is ready, with `input.request()` as `"tools/list"` (`"tools/call"` for a call), an
empty `tool_name()`, an empty map as `arguments()`, and the same `context()` as a call's. An
`identify` that finds the organization there (the HTTP request's headers, say) needs no change:

```rust
let options = InstrumentOptions::new().identify(|input| async move {
    let account = lookup(input.context()).await?;
    // A list only needs the organization.
    if input.request() == "tools/list" {
        return Ok(Identity::new().org_id(account.org));
    }
    Ok(Identity::new().org_id(account.org).user_id(account.user))
});
```

One that needs the tool's arguments can't tell. Whether it fails, panics, gives no `org_id` or takes
more than a second, no event is sent, `on_error` isn't called, the list and later calls go on as
ever, and the client logs one warning. Lists take at most half of `max_concurrent_hooks`, so they
never keep a call from being identified, and what `identify` gives for one changes nothing in how
calls are recorded.

**The details:**

- Parameters are the schema's top-level ones, at most 100 a tool, in the order the schema has them.
  A tool whose schema is a union or a reference has none, and one that takes nothing an empty list.
  Descriptions are cut at 1,000 characters, titles and parameters' descriptions at 300, and all are
  redacted like any text, as are parameters' names.
- `inputNames` comes from your handler's `get_tool`, or, where that gives no definition, from what
  this process last listed: a call before any list then has neither field. Nor have calls of
  `get_more_tools`, and those sent as limited diagnostics.
- What was sent is remembered on the client, so a server built for each request sends nothing twice.
  Each process has its own memory; what another one sends of the same organization, or the same
  tools, has the same ID that day, and LSquare counts it once.
- A long list takes several events, and a process sends at most 2,000 tools a day, so a server that
  writes its tools anew for each user doesn't fill your quota.
- Two servers on one client are told apart by the name they give themselves.
- `before_send` gets both kinds, and can change a `tools` event's `tools`, either's `server` and a
  connection's `client` and `protocolVersion`, or drop them.
- Of two wrappers one inside the other, the inner one records the tools it lists, with its options,
  and the outer one those the handler between them adds.

**Upgrading:** from 0.2.0-beta.8, this is on by default, and an `identify` written before it is
called for lists too, with an empty tool name and no arguments.

### The extras

Unless you turn them off, `instrument()` adds two optional inputs to your tools and one tool to
your server, as the TypeScript and Python SDKs do
([what agents do with them](../lsquare/README.md#what-agents-do-with-them)):

- **`session_id`** groups a task's calls. The agent chooses the ID and sends it from its first
  call, so several calls made at once, or a first one that fails, belong to the same task as the
  calls after them. It is described to the agent as: "The ID of this conversation. Always send it.
  You choose it: before your first call, make up `ses_` followed by 22 random letters and digits.
  Send that same ID on every call you make in this conversation, including calls made at the same
  time and calls for follow-up questions, and pass it to any subagent. Choose a new one only when
  the user moves on to an unrelated task." The event has the session as `sessionId`, and where it
  came from as `sessionSource`: [below](#which-session-a-call-is-in).
- **`intent`** asks the agent why it calls the tool, in one sentence. It is the event's `intent`,
  cut at 500 characters and redacted like any other text, whether or not arguments are recorded.
- **`get_more_tools`** is a tool agents call when none of yours fits what they need, with a
  required `need`: [below](#get_more_tools-what-agents-looked-for).

`list_tools` shows the inputs, and `call_tool` takes them out of a call before your handler sees
it, so a tool that refuses inputs it doesn't know (`#[serde(deny_unknown_fields)]`) is called as
before. `get_tool` still gives your own definition. A client that is disabled (no key, outside dry
run) changes nothing; one that was shut down still takes the inputs out, since agents were listed
them, and gives no new IDs.

**Which tools get them.** Your handler's `get_tool` says, each time: a tool gets an input when

- `get_tool` gives the tool's definition. `#[tool_handler]` writes `get_tool` for you; a
  `ServerHandler` written by hand needs its own, or its tools are left as they are;
- the definition's input schema is an object of named properties: `type: "object"`,
  `additionalProperties` absent or `false`, and no `anyOf`, `oneOf`, `patternProperties` or other
  key that could make any input the tool's own. What `schemars` writes for a struct is one;
- and the tool has no input of that name itself.

Such a tool's calls have the input taken out, and it is listed with the input wherever the schema
it is listed with says the same of the two names as its definition. A tool that gets neither is
listed and called as it is, and the log says why, once for each tool. On the tools that get them
the two names are the wrapper's: a tool that reads `session_id` or `intent` from its arguments
without declaring it in its schema no longer receives it.

The wrapper asks `get_tool` once for each tool it lists and once for each call. The one
`#[tool_handler]` writes builds your whole router every time, about a microsecond for each tool
in it, so listing 100 tools takes about 12 ms, and 1,000 more than a second. Keep the router in
your server instead, as rmcp's own examples do (a `tool_router: ToolRouter<Self>` field, and
`#[tool_handler(router = self.tool_router)]`), and a lookup costs next to nothing.

#### Which session a call is in

The first of these rules that fits a call decides its `sessionId`:

- **Codex's own conversation.** A call from Codex is grouped by the conversation ID Codex sends
  with every call, in the request's `_meta` (`x-codex-turn-metadata`), its subagents' calls
  included. It is recorded as its SHA-256 hash, with `protocol` as `sessionSource`. Two unrelated
  tasks in one Codex conversation are one session.
- **The ID the agent sent** (`sent`): `ses_` and 16 to 64 letters, digits, `-` or `_`. Any other
  value is taken out and ignored. Agents aren't good at making things up at random, so two can
  choose the same ID: where [`identify`](#instrument-options) gives an `org_id` or a `user_id`, the
  event has a SHA-256 hash of the ID with both, which keeps two organisations' tasks, and two
  users', apart. Without either, it has the ID as it was sent. A `capture()` inside the tool that
  names a user leaves the call in its session: its IDs count here only where `identify` failed. If
  your server gives its HTTP sessions IDs in this format, which `rmcp`'s own session manager
  doesn't, keep them from agents: one sent back is recorded like any other.
- **A conversation** the tool gave with [`capture()`](#inside-a-tool) groups the call: it has no
  `sessionId`.
- **A connection that is a session already** (`protocol`). On a protocol version before 2026-07-28,
  a connection that starts with `initialize` is a session: stdio, or one session of an HTTP server
  that keeps sessions. Its calls have the SHA-256 of an ID the wrapper makes for it. A server that
  keeps no sessions (`with_legacy_session_mode(false)`, as in the quickstart) serves each request
  on a connection of its own, so this rule never fits its calls.
- **A new ID** (`issued`): `ses_` and 22 characters, recorded like an agent's, and given to the
  agent in a text block at the end of the result: `Task ID: ses_…. Send it as session_id on later
  calls for this task, and pass it to any subagent working on it.` The `result` and the error
  recorded are your tool's own, without that block. A failed call's result gets one too, whether
  your tool returned it (`isError`) or `rmcp` made it of arguments it refused, so a retry stays
  with the call it repeats. A task's acknowledgement, a round that asks for input, a tool the
  inputs aren't added to and a call that was cancelled get none.

A client that reads only `structuredContent` doesn't see the text block, so an agent there that sent
no ID never learns the one its call got; an ID it chooses itself works as anywhere else.

#### `get_more_tools`: what agents looked for

Listed after your own tools, it is described to agents as: "Call this when none of the available
tools fits what you need, or one fits only in part. It doesn't return new tools: it tells the
server's developers what to add." It is marked as read-only, since nothing on your server changes,
and as reaching outside the server, since what the agent writes leaves it. The wrapper answers it
itself ("Noted. No other tools are available right now."), your handler never sees the call, and
the call is recorded like any other, as a `tool_call` event with `extra: "missing_tools"` and the
`need` in its `input`. A call without a `need` that is a string is refused with an error result.

It is there while all of this holds, and otherwise your server is listed and called as it is:

- Your handler's `get_tool` gives a definition for a tool of its own, and none for a tool named
  `get_more_tools`: a server that has one keeps it, and the log says so.
- The `inputs` option records its arguments. With `inputs(false)`, or an `inputs_for` that says no
  for it, the tool isn't offered, since the request wouldn't be recorded; the log says so.
- The client hasn't been shut down.

It goes on the last page of a paged list, when that page lists a tool your handler defines.
Clients that cap the number of tools across servers count it.

**Unlike the TypeScript and Python SDKs:**

- A call that ends without a result is given no new ID, since there is nowhere to tell it: one your
  handler answered with an `ErrorData`, which goes out as a JSON-RPC error, and one that panicked.
  In the other two, a tool that throws still gives a result.
- A result with nothing in it, no content and no structured content, is given no new ID either,
  failed or not: a client that reads a result's first block as the tool's value, as `rmcp`'s
  `into_typed` does, would read the ID.
- Over HTTP with sessions, the session is the connection the wrapper serves, not the
  `Mcp-Session-Id`: a session that `rmcp` restores on another server instance is a new one.
- A tool named `get_more_tools` that your server has but has disabled (`disable_route`), or that
  your handler's `get_tool` gives no definition for, can't be seen: the wrapper lists and answers
  its own in that tool's place. `missing_tools(false)` leaves the name to you.
- A server built anew for each request answers `get_more_tools` once its client has seen a tool
  your handler defines, in a listing or a call: until then, in a process that has just started, a
  call to it goes to your handler, which doesn't know the tool. The wrapper never lists your tools
  itself to find out. It remembers a few tool names for each server, by the name and version the
  server gives itself, so two different servers on one client should be named differently.

**Upgrading:** from 0.2.0-beta.1, the inputs are on by default, so your tools are listed with two
more optional inputs, and some results end with one more text block; `extras(false)` keeps
everything as it was then. From 0.2.0-beta.2 or beta.3, your server is listed with one more tool,
`get_more_tools`; `missing_tools(false)` keeps it as it was, with the two inputs. From
0.2.0-beta.8 or earlier, agents choose the `session_id` they send, where they used to wait for a
result to give them one, and failed results can end with the text block too. Where `identify`
gives an `org_id` or a `user_id`, `sessionId` is now a hash, so a task running across the upgrade
is split once.

## Hosts that stop after the reply

By default a call's event is sent in the background, after the reply. On a host that stops your
process, or its CPU, once a request is answered (AWS Lambda, Cloud Run without always-on CPU, a
serverless function), an event still on its way then is lost. Two options keep it:

```rust
let server = instrument(Weather, &lsquare, InstrumentOptions::new().flush_before_reply(true));
```

- **`flush_before_reply(true)`:** each reply waits, from the moment the tool returns and for at
  most the client's `flush_timeout` (2 seconds by default), until the call's event was built and
  then sent or dropped, and so were the turns [captured inside the call](#inside-a-tool) before
  the tool returned (100 of them at most at once). `identify` gets that long too, its second at
  most. The reply goes at the deadline whatever is left, or as soon as the request is cancelled;
  what is left is still sent if the process lives on. The tool's error, or its panic, waits the
  same way and then goes on as it was. A `flush_timeout` of zero waits for nothing, and leaves
  `identify` its second. Every call then takes as long as sending its event, usually one short
  request, longer: keep the timeout under what your callers and proxies allow a tool. The
  deadline is counted on your runtime: code of yours that blocks its thread, such as an
  `identify` that blocks on a runtime of one thread, holds the reply as it holds everything else.
  Of two wrappers one inside the other, the inner one's option decides and the outer one's reply
  is what waits, so a handler between the two has the tool's answer as soon as the tool gave it.
  The reply to a `tools/list` waits in the same way for what it gives to record, on the wrapper
  that records it.
- **`wait_until(...)`:** for a host that keeps a request alive for work it is handed, as Vercel's
  `wait_until` does. Your function is called once per call, as the tool returns, and once per
  `tools/list` that gives something to record, with a future that settles once the call's event and
  its turns were sent or dropped, 30 seconds later at most, and `on_error` was told of what failed,
  for which it has up to a second more; hand that future to the host. The reply doesn't wait. The
  event is built and sent on the runtime your server runs on, which must keep running while the host
  waits: the future only watches. The options are those of one `instrument()` call, so where a
  server is made for each request, give each one that request's own `wait_until`:

  ```rust
  let options = InstrumentOptions::new().wait_until(move |sending| state.wait_until(sending));
  ```

  With both options set, `wait_until` is used and `flush_before_reply` ignored, which is logged
  once. Your function runs on the tool's path: it should only hand the future on. If it panics,
  the call goes on as if it hadn't been asked.
- **`lsquare.flush().await` inside a tool** makes that tool's own reply wait as
  `flush_before_reply` does, whatever the options: it sends what else is queued, without waiting
  on the call's own event, which the reply then waits for, up to the same deadline. That holds
  on the task your handler runs on, and for a `flush_within` that waits at all: one with a zero
  timeout only counts. With `wait_until` set as well, the reply waits no longer than the host
  was asked to.

A reply never waits for `on_error` or the logger; what a host was handed (`wait_until`) does. A
server that stays up between requests needs none of this.

## Agent turns: `capture()`

When your own code runs an agent, `capture()` records one of its turns: what it was asked and
what it answered, the tools it called, what it used.

```rust
use lsquare::{ToolCall, Turn, Usage};

lsquare.capture(
    Turn::new()
        .org_id(org_id)
        .user_id(user_id)
        .conversation_id(conversation_id)
        .turn_id(turn_id)
        .question(question)
        .answer(answer)
        .tool_call(ToolCall::new("search_docs").input(serde_json::json!({ "query": query })).duration_ms(120))
        .usage(Usage::new().input_tokens(812).output_tokens(64).cost_usd(0.0031)),
);
```

Every field is optional; [`Turn`](https://docs.rs/lsquare/latest/lsquare/struct.Turn.html) lists
them. `capture()` never fails, never panics and never waits, neither for the network nor for
`before_send`: the turn is read and shortened as it is captured, redacted by the rules of
[what leaves your process](#what-leaves-your-process) before it is sent (after `before_send`,
where there is one, which sees it as it does a call's event), and sent like any other event;
`flush()` waits for it.
Its IDs are sent as you give them: use your internal IDs, never an email address.

### Outside MCP

Anywhere in your app, a capture is a `turn` event of its own. With a `conversation_id` and a
`turn_id` it gets the same event ID every time it is sent, so a retry or a re-import is recognised
as a duplicate. This needs no MCP server, and works without the `rmcp` feature
(`default-features = false`).

### Inside a tool

When a tool of an instrumented server runs an agent, a capture inside it adds the agent's details
to the call's own event:

- **The first `capture()` before the tool returns becomes the call's `agent` part**, and its
  `org_id`, `user_id` and `conversation_id` the call's, ahead of `identify`'s, each by itself
  (one left out or empty leaves `identify`'s). Its
  metadata is merged with `identify`'s, and wins key by key. With a `conversation_id` and a
  `turn_id`, the call also carries `turnRef`, that turn's key. An `org_id`, `user_id` or
  `conversation_id` given there that isn't valid drops the call's event (`invalid_id`), as it
  would anywhere; a `turn_id` that can't be kept is left out.
- **Any other capture is a `turn` event of its own, linked to the call** by `callId`, unless you
  give one with `Turn::call_id`. A reply that [waits for its call's event](#hosts-that-stop-after-the-reply)
  waits for the ones captured before the tool returned too.
- **A conversation given this way groups the call**, so the call gets no session from
  [the extras](#the-extras), unless the agent sent one or Codex named its own conversation.
- **"Inside" is the task your handler runs on**, from the moment rmcp calls `call_tool` until its
  answer: what a handler does before it returns its future counts too. A task the tool spawns is
  outside, and so is `identify`. For a turn captured there, or later in a background job,
  `lsquare.current_call_id()` gives the call's ID while still inside the tool, and
  `Turn::call_id` links the turn to it.
- **Call it on the client you gave `instrument()`**, or a clone of it. A capture on another client
  is a turn of its own, not linked to the call. Of two wrappers one inside the other, the inner
  one records the call, and the capture is its client's. What a handler between the two
  captured before the inner one took the call stays the call's when both wrappers have the same
  client; on another client, the first capture is dropped with the outer one's record of it.
  When a tool calls a tool of another instrumented server on its way, that call is an event of
  its own, and a capture made inside it on the first server's client is still the first call's.
- **Its data is read when you call it**, though the call's event is built once the tool has
  returned: what the tool does afterwards changes nothing. What you gave is let go of there; the
  call keeps what was read of it, already shortened, and redacts it with the rest of its event.
- **If `identify` fails for the call**, the call's event is still sent whole when a capture inside
  it gave a valid value for every ID `identify` last returned, on any server of the same client (a
  `user_id`, before it has returned any). Otherwise it is limited diagnostics. "Last" is both as
  the call failed, once its tool had returned (a second after that at the latest), and as its
  event is built: the capture needs each ID either asks for, so an answer that came in between can
  add one, never take one away. At the very instant of an answer, it and the one before both
  count. The client keeps the last 32 answers, each with its time: where it would have to look
  further back than those for the one in effect as the call failed, all three IDs are needed.

### Where `capture()` differs from the TypeScript SDK's

- A turn is made with `Turn`'s methods, not given as JSON: there is no field of a wrong type or
  an unknown name to report, so the dry run has no `ignoredFields`.
- A failed `identify` keeps the call whole only when a turn was captured inside it. TypeScript
  also keeps it when `identify` last returned no ID at all, capture or not; here, as in the Go
  SDK, a tool that said nothing of whose call it is never has it sent whole on a failure.
- A turn captured from `on_error` or the logger is ignored: each could bring the next report. One
  captured from `before_send` is taken two levels deep, as in TypeScript, counted across clients.
- "Inside a tool" is the handler's task, not what it spawns: TypeScript follows the promises a
  tool starts.
- With `before_send` set, a capture needs a Tokio runtime to wait for the hook on: the one it is
  called on, or else the last one the client was used on. With neither, the turn is dropped
  (`internal_error`). Without a hook, a turn captured off any runtime is queued, and sent once the
  client is next used on one, by a `flush()` say.
- The hook's time counts from the capture. One whose time ran out before a busy runtime could
  start it, or while it waited for a free hook slot, isn't run (`hook_timeout`).
- `flush()` counts the events still on their way as it is called. A turn already logged in dry
  run, or dropped as it was captured, isn't among them; TypeScript's `flush()` counts it when it
  is called at once.

## What leaves your process

The SDK records up to 32 KiB (32,768 bytes) of compact UTF-8 JSON per tool result before
redaction. It keeps the error flag, then the first content blocks that fit. Structured data
uses the remaining space in order. If the SDK leaves anything out to fit, it adds `result`
to the event's `truncated` list. Redaction can change the final byte count. This limit applies
only to the recorded copy. The tool's caller receives the full reply.

The same as from the [TypeScript](../lsquare/README.md#what-leaves-your-process) and Python SDKs,
by the same rules ([`packages/contract/REDACTION.md`](../contract/REDACTION.md)): emails, phone
numbers, card numbers, known formats of API keys and tokens, credentials in URLs, private keys and
IP addresses are replaced by placeholders such as `[EMAIL_1]`, numbered per event; a value under a
key named like a secret (`password`, `apiKey`, `Authorization`, and your own `redact_keys`) is
replaced whole, also in JSON held in a string. `before_send` runs before the patterns and can
redact more or drop an event; what it returns is shortened and redacted again. `event.kind()` tells
a `tool_call`, a `turn`, a `connection` and a `tools` apart.

The tools your server lists are sent too, even ones no agent calls
([what of them](#who-connects-and-what-theyre-offered)); `discovery(false)` turns that off.

Of the request's context, the wrapper records four things by itself: the calling app's name and
version, the `User-Agent` header, the protocol version, and, as `sessionId`, a SHA-256 hash of the conversation ID Codex
sends in a request's `_meta`. It never records that ID, though what an agent or a tool writes can
hold it, nor other HTTP headers, auth info or anything else there. `sessions(false)` stops the hash.
`identify` can read the rest, and only what it returns is sent.

What a call holds (its arguments, its result, its error) is shortened and redacted into the same
bytes the TypeScript SDK writes for it: a test compares the two SDKs on generated inputs. Two
things follow from that:

- **Objects are read in JavaScript's order:** keys that are whole numbers (`"2"`, `"10"`) first,
  ascending, then the others in the order the client sent them. So placeholders are numbered as in
  the other SDKs, and of an object of more than 100 entries the same 100 are kept.
- **Numbers are read and written as JavaScript reads and writes them.** An integer past 2^53 is
  the nearest double: `9007199254740993` is sent as `9007199254740992`, as the other SDKs send it.

`before_send` reads the event in that order and with those numbers, as it will be sent.
`identify` is given the arguments as your handler gets them: in the order they came, and exact.

What `serde_json` can't read never reaches the SDK: a number too large for a double, or a lone
surrogate.

`lsquare` turns on two features of `serde_json`: `preserve_order`, to know the order keys came
in, and `float_roundtrip`, to read every number as the double JavaScript reads. Cargo unifies
features, so they are on for all of your build: every `serde_json::Map` keeps insertion order
rather than sorting its keys, and numbers with a fraction are read exactly, which takes about
twice as long for those numbers. If your build turns on `arbitrary_precision`, numbers are still
written as JavaScript writes them; one too large for a double is then sent as `null`.

## Client options

`lsquare::Options::new()`, then:

| Option | Default | What it does |
| --- | --- | --- |
| `api_key` | none | The project's key. Without it, outside dry run, the client is disabled |
| `endpoint` | `LSQUARE_ENDPOINT`, then `https://ingest.lsquare.io` | The ingestion service. `https`, or `http` for localhost |
| `dry_run` | `LSQUARE_DRY_RUN=1` | Runs everything, sends nothing, and logs one line per event |
| `flush_timeout` | 2 s | How long `flush()` waits. `shutdown()` waits 5 s, or this when longer. Both give `on_error` up to a second more for what they report themselves. Also how long a reply waits for its call's event, with [`flush_before_reply`](#hosts-that-stop-after-the-reply) or a `flush()` inside the tool |
| `before_send` | none | Gets every event before the patterns run; returns it, changed or not, or `None` to drop it. Runs on a thread of its own, never on the tool's path nor on your runtime |
| `before_send_timeout` | the flush timeout | An event whose hook returns later is dropped (`hook_timeout`) |
| `max_concurrent_hooks` | 16 | `before_send` hooks, and `identify` hooks, running at once. `identify` runs for a `tools/list` only while fewer than half of its hooks do |
| `batch_interval` | 5 s | How long the oldest ready event waits for a batch to fill. Use `Duration::ZERO` to skip the delay |
| `max_concurrent_requests` | 4 | Requests to LSquare in flight; other events wait, and go in batches of up to 100 |
| `redact`, `redact_pattern` | all on | `redact(false)` turns built-in redaction off; `redact_pattern(Pattern::Ip, false)` one pattern |
| `redact_keys` | none | More key names whose values are replaced whole, matched by their end as `password` is |
| `on_error` | logs, at most a line a minute | Told of every event dropped or failed, with its code and, when it was redacted already, the event. Runs on a thread of its own, one report at a time: never on a tool's path nor on your runtime, so a slow handler holds up no reply. `flush()` and `shutdown()` wait for it within their own time. Up to 100 reports wait for a slow handler; later ones are dropped, which is logged once |
| `logger` | standard error | Where the SDK's own lines go. But for the lines `Client::new` and `instrument()` write as you call them, it is called from the thread `on_error` has, never on a tool's path |
| `max_queue_events`, `max_queue_bytes` | 10,000 and 10 MB | Past either, the oldest events not yet in a request are dropped (`queue_full`) |

The first ready event starts the batch timer. Later events join without resetting it. A full
batch, `flush()`, `shutdown()` or a wrapper waiting for delivery sends it earlier. Await
`shutdown()` before stopping the runtime so events still in memory can be sent.

After the first network error or HTTP 5xx response, the client pauses new requests and
tries one queued event at a time until the service responds successfully. The first pause
lasts 0.5–1 second. The delay doubles with each failed check, with some randomness and a
30-second cap. The client respects a longer `Retry-After` up to that cap. By default, each
event gets up to five attempts (`max_attempts`), including the initial send. A shutdown deadline
can end retries sooner.

A 429 pauses sending across the client for `Retry-After` plus up to 50% jitter (capped at 30 s), or a
short backoff without one, so queued events coalesce into larger batches; 429s have their own retry
limit (10 retries by default when `max_attempts` is above 1, never counted against `max_attempts`).
Any other status isn't retried, and a redirect is never followed, so the key can't go elsewhere.
When the project's daily limit is reached, the client reports it once (`quota_exceeded`), drops
events until the limit resets, and checks every 15 minutes whether it was raised.

## Not yet supported

This beta is the client, `capture()` and the `rmcp` wrapper, with a reply that can wait for its
event. Compared with the TypeScript and Python SDKs:

- **A warning on hosts known to stop after the reply.** TypeScript logs one on AWS Lambda, Cloud
  Run, Vercel and Cloudflare Workers when neither `waitUntil` nor `flushBeforeReply` is set. Here
  nothing is logged: an environment variable doesn't tell a Cloud Run service whose CPU is always
  on from one that isn't. Set [`flush_before_reply`](#hosts-that-stop-after-the-reply) yourself.
- **Other Rust MCP libraries.** Only `rmcp`, and only 3.11 to 3.17: `lsquare` forwards each
  method of rmcp's `ServerHandler` by hand, so it accepts no later rmcp until a release that
  forwards what that one adds. A test compares the two lists. CI runs the tests with each end of
  the range, and every week with the newest `rmcp` there is.
- **`rmcp`'s `local` feature** (handlers that aren't `Send`): the crate builds with it, but
  `identify` must still be `Send`, and its tests don't run that way.
- **Calls `rmcp` refuses before your handler** (a malformed request, a missing header) aren't
  recorded: the wrapper sees what reaches `call_tool`.

Two more differences in how a reply waits:

- **An event whose next try is due after the reply's deadline doesn't hold the reply.** After a
  429 with `Retry-After: 30` and two seconds to wait, the reply goes at once; TypeScript's waits
  its two seconds. The event is still retried if the process lives on.
- **`flush()` from `identify`** doesn't wait for events still being built, on the client it is
  called on: calls waiting for their `identify`, its own call's among them, which waits for it,
  and events still with `before_send`.

## Licence

MIT, in [LICENSE](LICENSE). The crate includes code adapted from AgentCat's TypeScript SDK, also
MIT: see [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES).
