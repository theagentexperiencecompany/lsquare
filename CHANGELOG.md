# Changes

What each release changes, newest first: `lsquare` on npm, `lsquare` on PyPI, and `@lsquare/node`,
the 0.1 SDK, on npm. The Go and Rust SDKs are here from Go's 0.1.0-beta.2 and Rust's 0.2.0-beta.7.

## `lsquare` 0.2.7 on npm, 0.2.0b14 on PyPI, 0.1.0-beta.4 for Go, 0.2.0-beta.10 on crates.io

**Before you upgrade** — All four SDKs now wait up to five seconds for a batch to fill.
This reduces requests when events arrive a few at a time. Full batches go out earlier,
and Cloudflare Workers skip the delay. Flush or shut down the client before a short-lived
process exits so it can send events still in memory.

To send without the new delay, set `batchIntervalMs: 0` in TypeScript, `batch_interval_ms=0`
in Python, `BatchInterval: -1` in Go or `.batch_interval(Duration::ZERO)` in Rust.

### Delivery and retries

- After the first network error or HTTP 5xx response, the client pauses and tries one
  queued event at a time until delivery succeeds. This can delay delivery after a brief
  error. Each event gets up to five attempts by default, including the first send.
- An HTTP 429 rate limit pauses the whole client so queued events can go out together.
  The client uses `Retry-After` when available and adds a random delay, with a 30-second
  cap on the pause. Rate limits have a separate budget of ten retries by default.
  The shutdown deadline can end retries sooner.
- Python reuses HTTP connections and prepares its DNS worker when it queues the first
  event. This fixes a case where a short script could lose its first batch at normal
  exit. Python 3.12 also starts the worker that reports pending events before shutdown.
- Go's default HTTP client now keeps enough idle connections for the configured number
  of concurrent requests. Custom HTTP clients keep their own settings.

### Large tool results

The SDK now keeps up to 32 KiB of compact UTF-8 JSON per recorded tool result before
redaction. It keeps the error flag and the first content blocks that fit, then uses the
remaining space for structured data. If it leaves anything out, the event lists `result`
in `truncated`. The tool's caller still receives the full reply.

The configured size limit for a single event can no longer exceed 256 KiB.

## `lsquare` 0.2.6 on npm, 0.2.0b13 on PyPI, 0.1.0-beta.3 for Go, 0.2.0-beta.9 on crates.io

**Before you upgrade:** servers now also record who connects and which tools they list. To keep
events as they were: `discovery: false` (`discovery=False`, `Discovery: lsquaremcp.Off`,
`.discovery(false)`).

### Who connects, and what they're offered

- **A `connection` event, once a day per organization,** when an app lists your tools, before any
  call: the organization, the app and the server, never the person. It comes from the `identify` you
  already have, which now also runs for a `tools/list`, with an empty tool name and no arguments,
  after the list is ready. One that needs the arguments gives no organization: nothing is sent, and
  the client says so once.
- **A `tools` event, once a day and when a tool changes:** each tool's name, title, description,
  parameters and hints, as your server lists them. Never a default, an example or an allowed value.
- **`inputNames` and `undeclaredInputs` on each `tool_call`:** which of the tool's parameters the
  call passed, and how many others it made up. Names only, with inputs off too.
- **`emptyResult` on each completed `tool_call`:** whether its result held nothing, as `[]` or
  `{"orders": [], "total": 0}` do. Yes or no only, with results off too.
- **A `descriptions` function is asked about every tool a list has,** not only the ones called.
- **`beforeSend` gets the two new kinds.** One that expects only turns and tool calls should pass on
  the events it doesn't know, or drop them.

### Calls of one task stay together

- **The agent chooses its task's ID, and sends it from its first call.** Until now it left
  `session_id` out until a result gave it one, so calls made at the same time, and a first call that
  failed, were each recorded as a task of their own. The input's description changed, which clients
  that flag changed tools may show your users once. A call without an ID still gets one, now on
  a failed result too, so its retry isn't recorded as another task.
- **Codex's calls are grouped by its own conversation ID,** which it sends with every call, its
  subagents' and follow-ups' included. The event has its SHA-256 hash, never the ID itself, and
  `extras: { sessions: false }` (`{"sessions": False}`, `DisableSessions: true`,
  `.sessions(false)`) stops it.
- **With an `orgId` or a `userId` from `identify`, `sessionId` is a hash of the agent's ID and
  both,** since two agents can make up the same ID. The ID a result shows is then not the one in the
  event. Sessions recorded before the upgrade keep theirs, so a task running across it is split once.

### Which app a call came from, on a stateless server too

- **Each call over HTTP carries the request's `User-Agent`,** as `userAgent`, cut at 200 characters
  and redacted like any text. Most MCP clients say their name only in `initialize`, which a
  stateless server never links to their calls, so those were recorded without the calling app. Many
  apps name themselves in this header too.
- **It never fills `client`.** It can be the name of an HTTP library, or, from an MCP client that
  runs in a browser, that browser and its system. `beforeSend` can change it or
  [take it out](packages/lsquare/REFERENCE.md#the-calling-app).

### The contract

- `@lsquare/contract` 0.1.13 has the two kinds and the three fields, and the cases every SDK passes, in
  `tool-lists.json`. An ingestion on an earlier contract refuses the two kinds.

## `lsquare` 0.2.0-beta.8 on crates.io

**Upgrade to use `rmcp` 3.13 or later.** Events are the same as before.

- **`rmcp` 3.11 to 3.17 are accepted.** Until now only 3.11 and 3.12 were. A server can stay on the
  version it has.
- **A new project builds again.** The README had it add `rmcp@~3.12`, which since 2026-12-09 comes
  with macros too new for it, so `#[tool_handler]` failed (``cannot find function
  `reject_cursor` ``), with `lsquare` or without it. It now adds `rmcp@~3.17`, whose macros are
  always its own version. A server that stays on an `rmcp` before 3.15 should keep its `Cargo.lock`:
  the README says [why, and what to do without it](packages/rust/README.md#on-rmcp-before-315).

## `lsquare` 0.2.0b12 on PyPI

**Upgrade if your server uses `MCPServer` from `mcp` 2.4.0 or later** (out 2026-12-18). Servers on
`mcp` 1.x and `fastmcp`, and low-level servers, weren't affected.

### Fixed with `mcp` 2.4

- **A tool that renames an argument works again.** With `Field(alias="orderId")` on a parameter
  named `order`, `mcp` 2.4 calls the tool with `order`. On an instrumented server it was called with
  `orderId` instead, so the call failed, also with the extras off.
- **Tools get `session_id` and `intent` again,** and a task's first result its ID. Without them,
  calls were still recorded, but not which task each belonged to, unless the protocol's own session
  told. Nothing was recorded that shouldn't have been.

## `lsquare` 0.2.5 on npm, 0.2.0b11 on PyPI, 0.1.0-beta.2 for Go, 0.2.0-beta.7 on crates.io

### Why a call failed, without its inputs and results

- **`errors` records a failed call's message on its own.** Until now `error.message` was recorded
  only with inputs and results both on, since it can quote either. `errors: true` (`errors=True`,
  `Errors: lsquaremcp.On`, `.errors(true)`) records it whatever they are, everywhere or for chosen
  tools with a function. Left out, events are the same as before.
- **Where a tool's inputs aren't recorded, `[INPUT]` replaces what the message quotes of them,**
  before `beforeSend` and the usual redaction. It can't catch everything, and a message can hold
  data from your own systems, so it is off until you turn it on.
- **`errors: false` never records the message,** nor an `isError` result, even with inputs and
  results on.

### The contract

- `@lsquare/contract` 0.1.12 has the rule, in `REDACTION.md`, and the cases every SDK passes, in
  `error-text.json`. Events have no new field: an ingestion on an earlier contract takes them.

## `lsquare` 0.2.4 on npm, `lsquare` 0.2.0b10 on PyPI

**Before you upgrade:** on a server made with instructions, each tool call's event now carries
them, so events are larger, by the instructions' length (up to 2,000 characters), and use more of a
project's daily bytes. `instructions: false` (`instructions=False`) keeps events as they were. A
server without instructions sends the same events as before.

### Server instructions

- **Each `tool_call` event has `serverInstructions`:** the instructions the server gives clients,
  cut at 2,000 characters and redacted like any text. It tells you which wording of the
  instructions a call was made under. `beforeSend` (`before_send`) gets it, and can change it or
  take it out. A server made without instructions has none, and neither does a limited-diagnostics
  event.
- **They are read from the server as each call arrives,** on high-level and low-level servers
  alike. They need no `initialize` or listing first, so a stateless server built per request has
  them on every call. Every call carries them, whichever the tool, `get_more_tools` included.
- **`instructions` turns it off,** with `false` (`False`).
- **An event over 256 KB loses its server's instructions first,** then its tool's description: both
  are the same on every call.

### The contract

- `@lsquare/contract` 0.1.9 checks that `serverInstructions` is a string, and the shared cases
  cover it. An ingestion on an earlier contract stores it as it is, like any field it doesn't know.
- 0.1.10 and 0.1.11 also take `go` and `rust` as an event's `sdk.language`, for the Go and Rust
  SDKs. An ingestion on an earlier contract refuses their events.

### Documentation

- **Python's README installs with a plain `pip install lsquare`.** It said `pip install --pre
  lsquare`. Every version on PyPI is a pre-release, and pip installs the newest one without the
  flag while there is no stable release, which each release already checks.

## `lsquare` 0.2.3 on npm, `lsquare` 0.2.0b9 on PyPI

**Before you upgrade:** each tool call's event now carries the tool's description, so events are
larger, by the description's length (up to 1,000 characters), and use more of a project's daily
bytes. `descriptions: false` (`descriptions=False`) keeps events as they were.

### Tool descriptions

- **Each `tool_call` event has `toolDescription`:** the tool's description as agents were listed it
  when the call came, cut at 1,000 characters and redacted like any text. It tells you which
  wording of a description a call was made under. `beforeSend` (`before_send`) gets it, and can
  change it or take it out. A tool without a description has none. Neither do `get_more_tools`,
  nor a limited-diagnostics event.
- **`descriptions` turns it off,** everywhere with `false` (`False`), or for chosen tools with a
  function, like `inputs` and `results`.
- **On a high-level server, it is the tool's registration,** read as the call arrives: an
  `McpServer` in TypeScript; in Python, `FastMCP`, `MCPServer`, and fastmcp serving only its own
  tools.
- **On a low-level `Server`, it is the description that instance last listed.** The wrapper reads
  each `tools/list` reply as it goes to the client, and changes nothing in it. A call that reaches
  an instance before any listing has no description, which on a stateless server built per request
  is most calls. The same goes for a server whose `tools/call` handler you replaced, and for
  fastmcp with mounted or proxied servers, or with tool transforms.
- **TypeScript, on a low-level `Server` without extras:** the wrapper now sits in front of your
  `tools/list` handler to read its replies, and passes them on as they are. It left that handler
  alone before, and still does with `descriptions: false`.
- **An event over 256 KB loses its tool's description first,** before its result: the description
  is the same on every call of the tool.

### The contract

- `@lsquare/contract` 0.1.8 checks that `toolDescription` is a string, and the shared cases cover
  it. An ingestion on an earlier contract stores it as it is, like any field it doesn't know.

## `lsquare` 0.2.2 on npm, `lsquare` 0.2.0b8 on PyPI

**Before you upgrade:** `shutdown()` can take up to 5 seconds where it took 2, and so can a Python
process that exits with events still queued. And the client can hold ten times as many events in
memory, in the same 10 MB.

### Sending

- **`shutdown()` waits up to 5 seconds by default,** or `flushTimeoutMs` (`flush_timeout_ms`) when
  that is longer. It waited the flush timeout: 2 seconds by default, and when that is `0`. It still
  returns as soon as everything is sent, and a timeout of its own, `shutdown({ timeoutMs })`
  (`shutdown(timeout_ms)`), still replaces the default. Give the process that long before a host
  kills it.
- **Python: a process that exits without `shutdown()`** sends what's still queued within 5 seconds.
  It was 2. With a `flush_timeout_ms` of your own above `0`, it waits that long, as before.
- **The client holds up to 10,000 events at once,** waiting to be sent or in a request. It held
  1,000. The other limit is unchanged: 10 MB of events, whichever comes first. Past either, the
  oldest events are dropped and reported as `queue_full`, as before. A server that makes events
  faster than they're sent for a while now loses fewer of them.

### Documentation

- The READMEs list the two queue limits among the client options: `maxQueueEvents` and
  `maxQueueBytes` (`max_queue_events`, `max_queue_bytes`).
- On Node 26.5.0, the built-in `fetch` sends the SDK's requests one at a time. Node 26.12.1 sends
  them together: the README says so beside the Node releases it asks for.

## `lsquare` 0.2.1 on npm, `lsquare` 0.2.0b7 on PyPI

**Before you upgrade:** two turn fields that the reference never listed are gone. TypeScript that
sets them stops compiling; at run time they're ignored, like any field the SDK doesn't know. And
with inputs or results off, a failed call's error text is no longer sent.

### More is kept out of events

- **A secret key's value in JSON held in a string.** A value under a secret key name
  (`"password": "…"`, and the names in `redactKeys` / `redact_keys`) is now replaced in any
  string, not only in structured data: a text block holding JSON, which is FastMCP's default
  output, JSON printed by `repr`, pprint or `util.inspect`, and Python's `{'password': 'x'}`. An
  event has a limit on this work; past it, a string holding a quote and a colon is replaced whole.
  With the secret pattern on, `beforeSend` (`before_send`) no longer sees these values; the other
  patterns still run after it.
- **Pydantic's validation errors,** which quote the input they refused as `input_value=…`: that
  input is masked, whatever the field's name.
- **URLs.** Parameters under secret names are masked, in a query or a fragment, along with a signed
  URL's `sig`, `signature` and `hmac` and an OAuth `code`. A password is masked whole, also when it
  holds `@`, `'`, `,` or `\`. When the user is a key, as in `sqs://AKIA…:secret@…`, the user and
  the password are masked together; before, only the key was, and the password was sent.
- **More shapes:** Mastercard's 2221-2720 range, Mir and 14-digit Diners cards; Slack's other
  webhook and response URLs and its government host; encoded cookies; an AWS secret in double
  quotes in JSON; and a private key block that a value runs into or that the string's end cuts. A
  card no longer matches a decimal's fraction or takes in an expiry date.
- **Error text** is recorded only with both inputs and results on, since it can quote what the
  tool was sent and what it would have returned: `error.message`, and the whole of an `isError`
  result. A thrown error's text used to be sent either way. The event still says how the call
  failed: its category, type and code. In TypeScript, an error's own name is kept as its type only
  if it reads as a class's name.
- **The protocol session ID,** which can be a live handle to the session, is sent as its SHA-256
  hash. That's the ID used for clients on protocols before 2026-07-28: a stateful HTTP server's
  `Mcp-Session-Id`, or the ID the SDK gives an SSE or stdio connection. It still groups a task's
  calls, and `extras: { sessions: false }` (`extras={"sessions": False}`) still stops it. A session
  open across the upgrade is grouped as two.
- **Python:** a task that an `inputs` or `results` function returns, and that fails, is no longer
  logged by asyncio with its exception's text.

### `get_more_tools`

- It's offered only when inputs are recorded, since its description tells the agent that what it
  writes reaches the server's developers.
- It's now marked as reaching outside the server (`openWorldHint: true`), since what the agent
  writes leaves it, and still as read-only (`readOnlyHint: true`, `destructiveHint: false`), since
  nothing on the server changes. The READMEs say how the agents tried behave with each label.
- Its reply no longer says the request was passed on, which a hook or a failed `identify` can stop.

### Fixed

- A list of strings holding a URL with a port, such as `['https://host:443','ok','ops@…']`, is no
  longer masked from the port to the next `@`.

### Removed

- Two turn fields the reference never listed, as above.
- The dry run no longer names two other spellings of the token counts among the fields it
  ignored; it counts them with the other unknown fields. Token counts go in `usage.inputTokens`
  and `usage.outputTokens`, as before.

### Documentation

- The packages' links name this repository.
- `REDACTION.md` lists what redaction still misses.
- On Node, two bugs in the built-in `fetch` let a malicious or compromised endpoint crash the
  process past the SDK's error handling. They're fixed from Node 22.23.4, 24.22.1 and 26.12.1.

## `@lsquare/node` 0.1.3

**Before you upgrade:** the two turn fields are gone, as in `lsquare` above.

- A value under a secret key name in JSON held in a string is now replaced, as in `lsquare` above,
  for the SDK's own list of key names: this SDK has no `redactKeys`, and its `beforeSend` still sees
  the event before redaction.
- The other redaction changes above: URLs, more shapes, and a URL with a port in a list of strings.
- The dry run's two other spellings of the token counts, as above.
- The package's links name this repository, and its types' example tool name is a neutral one.
- The Node `fetch` note above.
