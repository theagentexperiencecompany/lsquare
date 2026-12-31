# lsquare

Record every tool call your MCP server handles, and the agent turns behind them, in LSquare.
Pre-release: LSquare is an invite-only beta, so [request access](https://lsquare.io) to get an API
key. During the beta, LSquare sends you a weekly report on your tool calls (the most used, failing
and slowest tools, missing tools and top intents), and exports on request.

- One line per MCP server. Nothing the SDK does can make a tool call fail, and it never throws.
- `capture()` never waits on the network, and `flush()` waits up to 2 seconds by default.
- Common private data is redacted, and long values shortened, before anything leaves your process.
- No runtime dependencies. Node 18+, Cloudflare Workers and Bun; ESM and CommonJS.
- Events are stored in the United States. If you serve customers in the EU, take that into account.

## Quickstart

A server with one tool, served over HTTP on your machine, and one call to it with `curl`.

1. **Install** `lsquare` and the MCP TypeScript SDK (2.x here; 1.x works too, [below](#mcp-servers)).
   This example needs Node 20 or later, as SDK 2.x does; `lsquare` itself runs on Node 18:

   ```sh
   npm install lsquare @modelcontextprotocol/server @modelcontextprotocol/node zod
   ```

2. **Instrument the server**, in `server.mjs`:

   ```js
   import { createServer } from 'node:http'
   import { createMcpHandler, McpServer } from '@modelcontextprotocol/server'
   import { toNodeHandler } from '@modelcontextprotocol/node'
   import { z } from 'zod'
   import { LSquare } from 'lsquare'
   import { instrument } from 'lsquare/mcp'

   const lsquare = new LSquare({ apiKey: process.env.LSQUARE_KEY })

   // A new server for each request, as createMcpHandler serves it; instrument each one.
   function buildServer() {
     const server = new McpServer({ name: 'weather', version: '1.0.0' })
     server.registerTool(
       'get_forecast',
       { description: "Gives tomorrow's forecast for a city.", inputSchema: z.object({ city: z.string() }) },
       async ({ city }) => ({ content: [{ type: 'text', text: `Tomorrow in ${city}: sunny, 21°C.` }] }),
     )
     return instrument(server, lsquare)
   }

   createServer(toNodeHandler(createMcpHandler(buildServer))).listen(3000, () => {
     console.error('Listening on http://localhost:3000/mcp')
   })
   ```

3. **See the first event, in dry run**, where nothing is sent:

   ```sh
   LSQUARE_DRY_RUN=1 node server.mjs
   ```

   In another terminal, call the tool:

   ```sh
   curl -s http://localhost:3000/mcp -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_forecast","arguments":{"city":"Paris"}}}'
   ```

   The reply is your tool's result, then a text block with the call's task ID, "Task ID: ses_…"
   ([`session_id`](REFERENCE.md#session_id-calls-grouped-into-tasks), in the reference). The
   server's terminal shows a line for what `instrument()` did, and one for the call's event: its
   fields and size, never its content or IDs.

   ```
   [lsquare dry-run] {"server":"weather","level":"high","records":"every tools/call","discovery":"the tools listed, the names of the parameters a call passes, whether its result was empty","extras":{…}}
   [lsquare dry-run] {"kind":"tool_call","eventId":"the call","fields":["callId","durationMs","emptyResult","input","inputNames","result","server","sessionId","sessionSource","status","toolDescription","toolName","userAgent"],"bytes":676}
   ```

4. **Send it.** Stop the server, start it again with your project key instead of dry run, and call
   the tool again:

   ```sh
   LSQUARE_KEY=lsq_your_key node server.mjs
   ```

   Nothing is printed when LSquare accepts an event. A problem is logged as one `[lsquare]` line,
   such as `[lsquare] send_failed: LSquare answered 401; not retried.` for a key it doesn't know.

Without a key, and outside dry run, the client is disabled: `capture()` does nothing and
`instrument()` leaves your servers exactly as they are, with one warning. Over stdio, the dry-run
lines go to the server's standard error, which MCP clients keep in their logs. Before deploying to
a host that stops your process once it has replied, read [Serverless hosts and
frameworks](REFERENCE.md#serverless-hosts-and-frameworks). An agent that isn't behind an MCP server records its
turns with `capture()`: [agent turns outside MCP](REFERENCE.md#agent-turns-outside-mcp).

## MCP servers

```ts
import { LSquare } from 'lsquare'
import { instrument } from 'lsquare/mcp'

const lsquare = new LSquare({ apiKey: process.env.LSQUARE_KEY })  // once, at the top of the file

const server = new McpServer({ name: 'orders', version: '1.0.0' })
server.registerTool('search_orders', { /* ... */ }, searchOrders)
instrument(server, lsquare)                                         // the one line per server
```

`instrument()` takes a high-level `McpServer` or a low-level `Server`, from the MCP TypeScript SDK
1.x (`@modelcontextprotocol/sdk`) or 2.x (`@modelcontextprotocol/server`). It returns the server it
was given, so it can be returned from a factory, and instrumenting a server twice does nothing the
second time. Tools registered after it are covered too. Instrument a server before connecting it:
a client that listed its tools before keeps a copy without the extras (below) until it lists them
again.

Each call that reaches the server's `tools/call` handler becomes one `tool_call` event: the tool's
name, its arguments (`input`), its result, how it ended (`status`, and an `error` with its
`category`: `thrown`, `tool_error`, `protocol` or `timeout`), how long it took, the calling app and
protocol version, over HTTP the request's `User-Agent` (`userAgent`,
[for calls whose app isn't known](REFERENCE.md#the-calling-app)), and the IDs below. Results are sent by default, each string cut at 4,000
characters; turn inputs or results off everywhere, or for chosen tools, with `inputs` and `results`.
The event also carries the tool's description as agents were listed it (`toolDescription`, cut at
1,000 characters), so you can tell which wording a call was made under; `descriptions` turns that
off the same way ([where it comes from](REFERENCE.md#tool-descriptions)). And it carries the
instructions your server gives clients, when it has some (`serverInstructions`, cut at 2,000
characters); `instructions: false` turns that off ([details](REFERENCE.md#server-instructions)).

The wrapper also learns who connects and what the server offers, from the tool list an app asks for
when it connects, which parameters each call passed, by name, and whether it found anything.
[Who connects, and what they're offered](#who-connects-and-what-theyre-offered) says what that
sends, and `discovery: false` turns it off.

A failed call's text, in `error.message` and in an `isError` result, can quote what the tool was
sent and what it would have returned, so it's recorded only with both on. Without it, the event
still says how the call failed, by its `category`, with the error's `type` or `code` when the tool
threw one, but not why. [`errors: true`](#why-a-call-failed-with-inputs-or-results-off) keeps the
message. A cancelled call's fixed sentence stays.
A call the SDK's HTTP layer refuses before dispatch, such as one on SDK 2.x whose `Mcp-Param`
headers don't match its arguments, never reaches the handler and makes no event.

### Why a call failed, with inputs or results off

```ts
instrument(server, lsquare, { inputs: false, results: false, errors: true })
```

`errors: true` records `error.message` whatever `inputs` and `results` say, or for chosen tools with
a function. Where a tool's inputs aren't recorded, `[INPUT]` replaces what the message quotes of
them: `No customer called Acme Ltd` is sent as `No customer called [INPUT]`. The usual redaction
then runs on the rest. `errors: false` never records the message, even with both on.

Turn it on only for tools whose messages you'd be happy to send. A message is your tool's own text,
so it can hold data from your systems, such as a name it looked up, and the replacing can't catch
everything: not a value your tool wrote another way first, under 12 characters of a longer one, or
what your tool asked the user for during the call. A call whose arguments hold more than 5,000
values or 100,000 characters has no message.
[The exact rule](https://github.com/theagentexperiencecompany/lsquare/blob/main/packages/contract/REDACTION.md#a-failed-calls-text)
says what it does.

### What the defaults change in your server

On a high-level `McpServer` three extras are on by default, so calls are grouped into tasks, each
call says why it was made, and agents can tell you what they couldn't find. They change what your
server shows its callers:

- every tool gains two optional inputs, `session_id` and `intent`, which the wrapper takes out of
  each call before the SDK checks it, so your code never sees them;
- when an agent sends no `session_id`, a result can gain one text block at the end, giving it one;
- the server gains a tool, `get_more_tools`, which the wrapper answers itself.

Clients and scanners that flag changed tool definitions may warn your server's users once when you
add the SDK. Each extra can be turned off by itself, in your one `instrument()` call (a second call
on the same server changes nothing):

```ts
instrument(server, lsquare, {
  extras: {
    sessions: false,      // no session_id, no task ID line
    intent: false,        // no intent
    missingTools: false,  // no get_more_tools
  },                      // leave any of them out to keep it on
})
```

`extras: false` turns all three off at once. With all three off, the wrapper never changes
arguments, results or errors, and adds no waiting before your handler runs. On a low-level `Server`
they're off unless you turn them on ([in the reference](REFERENCE.md#low-level-servers)), whose
[extras](REFERENCE.md#the-extras) section says exactly what each one does.

### Who connects, and what they're offered

An app asks a server for its tools when it connects, before any call. From that list the wrapper
records two events of their own, and the names of its parameters on each call's. It also says
whether each call found anything:

- **`connection`:** the organization [`identify`](REFERENCE.md#who-the-call-is-for-identify) gives,
  the calling app and the server, once a day per organization. So you can tell an organization that
  connected and never called a tool from one that never connected. It never has the person's ID, nor
  `identify`'s `conversationId` or `metadata`.
- **`tools`:** each tool as your server lists it: its name, title, description, parameters (name,
  type, whether it's required, description, format) and MCP's hints, once a day and when it changes.
  It says nothing of who asked.
- **On each `tool_call`:** `inputNames`, which of its tool's parameters the call passed, and
  `undeclaredInputs`, how many others it made up. With `inputs: false` too: they are names from your
  own schema.
- **`emptyResult`, on each completed `tool_call`:** whether the tool found nothing, as with `[]` or
  `{"orders": [], "total": 0}`. With `results: false` too: a yes or no, worked out on your server. A zero
  on its own (`{"balance": 0}`) is an answer, and so is a sentence like "No orders found".

Never a value: not an argument, a result, a default, an example or an allowed value from a schema,
only how many values it allows. The list goes back as it did before, without waiting. For a `connection`,
`identify` must know the organization from the request alone, since a list has no arguments
([details](REFERENCE.md#tool-lists)). `discovery: false` turns all of it off.

### `instrument()` options

| Option | Default | |
|---|---|---|
| `identify` | | `({ request, toolName, args, context, signal }) => ({ orgId, userId, conversationId, metadata })` ([how it works](REFERENCE.md#who-the-call-is-for-identify)) |
| `inputs` | `true` | `false`, or `(toolName) => boolean`. Off for `get_more_tools`, the server doesn't get that tool |
| `results` | `true` | `false`, or `(toolName) => boolean`. Off, [`emptyResult`](#who-connects-and-what-theyre-offered) is still sent |
| `errors` | on where inputs and results both are | `true`, `false`, or `(toolName) => boolean`: whether a failed call's message is recorded ([what that sends](#why-a-call-failed-with-inputs-or-results-off)) |
| `descriptions` | `true` | `false`, or `(toolName) => boolean`. On a low-level `Server`, a call has the description its instance last listed ([details](REFERENCE.md#tool-descriptions)) |
| `instructions` | `true` | `false`: calls don't carry the server's instructions ([details](REFERENCE.md#server-instructions)) |
| `discovery` | `true` | `false`: tool lists are left alone, and calls don't name their parameters or say whether they found anything ([what it records](#who-connects-and-what-theyre-offered)) |
| `extras` | all on (high-level), all off (low-level) | `{ sessions, intent, missingTools }`; one left out keeps its default. `false`: all off |
| `waitUntil` | | The current request's `waitUntil`: each call's sending, and each tool list's, is handed to it ([serverless hosts](REFERENCE.md#serverless-hosts-and-frameworks)) |
| `flushBeforeReply` | `false` | Wait for each call's event, and what a tool list records, to be sent, up to `flushTimeoutMs`, before replying |

In dry run, `instrument()` logs one line per server saying what the extras can change.

## The extras

How each extra works, which tools get them, and the extras on low-level servers are in the
[reference](REFERENCE.md#the-extras). Here is what agents did with them.

### What agents do with them

Checked on 29 October 2026 with Claude Code 2.1.312 (Claude Opus 5.5) and Codex CLI 0.165.0
(gpt-6-astra, high reasoning effort), each doing the same multi-step tasks on a sample shop server
with the default extras: on TypeScript (MCP SDK 2.x) and on Python (mcp 1.x), over stdio and over
stateless HTTP. Each task ran once on each of those, 26 runs per agent, so these say what each agent
did, not how often it would. Codex ran headless (`codex exec`, a new process for each turn of a
conversation). Cursor, Claude desktop and ChatGPT aren't checked yet, and nothing here is about them.

- **`intent`**: both agents filled it in on every call to the server's own tools (94 of 94 for
  Claude Code, 74 of 74 for Codex), and neither put the task's personal data in it, though one
  task's prompt gave a customer's name, email address and phone number.
- **`session_id`**: checked again on 28 December 2026, on the TypeScript server only, with the
  description agents get now, which has them choose the ID: Claude Code 2.1.354 with Claude Opus 5.6
  and with Claude Haiku 5.5, and Codex CLI 0.178.0 (gpt-6.3-astra, medium reasoning effort). The
  tasks began with several calls at once, or with one that failed, or used subagents, or were
  followed by another question. Every task's calls were in one session: over stateless HTTP, 15 of
  15 tasks with Opus, 18 of 18 with Haiku and 5 of 5 with Codex, whose own conversation ID groups
  them; over stdio, 4 of 4 with Opus and 4 of 4 with Haiku. Haiku wasn't given the subagents task,
  which nobody ran over stdio, and Codex ran nothing over stdio.
- **Unrelated tasks in one conversation**: Opus chose a new ID each time (4 of 4). Haiku kept the
  one it had (4 of 4), and so does Codex's conversation ID, so there the two tasks are one session.
- **The IDs agents choose aren't random**: most of Claude's began with the same four characters, and
  in other runs that day two unrelated tasks were given the very same ID. That is why the event's
  `sessionId` is [tied to the organization and the user](REFERENCE.md#session_id-calls-grouped-into-tasks)
  `identify` gives: without either, two such tasks would be one session.
- **Protocol versions**: Codex used 2025-06-18 everywhere; Claude Code used 2026-07-28 over HTTP on
  the TypeScript server and 2025-11-25 otherwise (over stdio, and against mcp 1.x, which has no
  2026-07-28). On a version before 2026-07-28, a call without a `session_id` is grouped by its stdio
  connection, or by a stateful HTTP server's `Mcp-Session-Id`, without an ID line; these runs didn't
  try a stateful one.
- **`structuredContent`**: for a tool with an output schema, Claude Code showed the model only the
  structured result, so an ID line never reached it. Codex showed the text blocks as well. It
  matters only for a call sent without an ID.
- **`get_more_tools`**: both called it in every run where no tool fitted, or one fitted only in
  part (8 of 8 each). Claude Code never called it otherwise. Codex did in 3 of the 18 runs where the
  tools fitted: each time, after confirming a customer had been charged twice and before answering,
  it asked for the payment-processor logs that would explain why. Run again on 9 November 2026
  (Claude Code 2.1.321, Codex CLI 0.167.0) with the tool marked `readOnlyHint: false` and the
  server's tools allowed in advance, Claude Code called it in every run where no tool fitted (16 of
  16) and never otherwise. Codex blocked all 16 of its attempted calls: it asks the person before a
  tool that isn't marked read-only, and these runs had approvals off. Marked read-only, as it is
  now, Codex called it in every run where no tool fitted (16 of 16, over stdio on both servers) and
  in 2 of the 4 where one did. Claude Code wasn't run again: in its default permission mode it asks
  before any MCP tool its settings don't allow, read-only or not.

## What leaves your process

The SDK records up to 32 KiB (32,768 bytes) of compact UTF-8 JSON per tool result before
redaction. It keeps the error flag, then the first content blocks that fit. Structured data
uses the remaining space in order. If the SDK leaves anything out to fit, it adds `result`
to the event's `truncated` list. Redaction can change the final byte count. This limit applies
only to the recorded copy. The tool's caller receives the full reply.

- Strings in a call's `input` and `agent`, and in a turn, are cut at 16,000 characters, results at
  4,000, a server's instructions at 2,000, a tool's description at 1,000 and `intent` at 500; a cut string ends with `…[+N chars]`, or `…[cut]` once an event's work
  budget for reading strings is spent. Lists and objects keep their first
  100 entries, and nesting stops at 10 levels. Images, audio, binary resources and files sent as
  base64 text are kept as their size only.
- `capture()` reads its data before it returns, inside a tool call too: what your code does with its
  objects afterwards changes nothing. A getter that throws as it's read drops that event; inside a
  call, a top-level one drops that capture and the call goes without it, and one nested deeper
  drops the call's event. A call's arguments and result are read when its event is built.
- An event still over 256 KB loses parts, biggest and least needed first: a call its server's
  instructions, then its tool's description (both the same on every call), then its result, then its
  input, then its agent's tool calls, then its agent part; a turn its tool calls, then its answer,
  question, verification and latency; a `tools` event its parameters' descriptions, then its
  parameters. The event's `truncated` field names what was shortened or left out.
- Common formats of emails, phone numbers, card numbers, API keys and tokens, credentials in URLs,
  and IP addresses become numbered placeholders such as `[EMAIL_1]`, in inputs, results, errors,
  intents, tool descriptions, server instructions and agent details alike. Each pattern can be turned off: `redact: { ip: false }`, or
  `redact: false` for all.
- Values under secret key names (`password`, `token`, `apiKey` and the like) are replaced whole, in
  structured data and in JSON held in a string, such as a text block, an input or an error message:
  `{"password":"hunter2"}` becomes `{"password":"[SECRET_1]"}`, and the rest of the string stays.
  So do Python's `{'password': 'x'}`, as pydantic's errors quote an input, and a URL's `?token=abc`.
  `redactKeys: ['name', 'address']` (an array or a Set) adds your own: matched on their ASCII letters and digits only, ignoring case, by the end
  of the key, so `name` also covers `firstName` and `fileName`; a narrower name such as `fullname`
  avoids that. Free text, such as a name inside a sentence, isn't caught, nor is other syntax
  (`password=hunter2`, `{password: "x"}`).
- `beforeSend(event, { signal })` sees every event before the patterns above are applied, and can
  change it or drop it by returning `null`. Values under secret key names are already replaced, and
  a string cut for length has had its kept part redacted. What it returns is shaped and redacted
  again; it is on time if it settles before `beforeSendTimeoutMs`, however long that takes.
  `event.kind` tells a `turn`, a `tool_call`, a `connection` and a `tools` apart.
- The wrapper never records HTTP headers, auth info, environment variables or anything else from the
  request context by itself, with five exceptions: the calling app, the `User-Agent` header, MCP's own
  `MCP-Protocol-Version` header, as the call's protocol version, and, as `sessionId`, a SHA-256 hash
  of the conversation ID Codex sends in a request's `_meta`, or, for another client on a protocol
  version before 2026-07-28, of a stateful HTTP server's `Mcp-Session-Id` or an SSE
  connection's ID. The hash groups a task's calls, and `extras: { sessions: false }` stops it. The wrapper
  doesn't record either ID itself, but what an agent or a tool writes can hold it: an argument under `inputs`,
  `intent`, or a result or error text under `results` (with `inputs`, for a failed call) or `errors`. So can an ID an
  agent sends on another connection, if your IDs have the SDK's own `ses_` format. `identify` can read
  the rest; only what it returns is sent, its IDs and `metadata`, shaped and redacted like the rest.
- IDs (`orgId`, `userId`, `conversationId`, `turnId`, `sessionId`, `toolName`) are never redacted.
  Each must be at most 512 bytes, except `turnId`, which may be longer (up to 256 KB as JSON writes
  it), or a safe integer.

## Privacy checklist

- Turn results off for tools that return customer records: `results: (tool) => tool !== 'get_customer'`.
  What is still sent is whether one was empty, yes or no: `discovery: false` stops that.
- Turn `errors` on only for tools whose error messages hold nothing of your customers'. It is off
  wherever inputs or results are, unless you turn it on.
- Tool descriptions are sent as you wrote them, redacted like any text. If one names an internal
  system you'd rather keep to yourself, leave it out: `descriptions: (tool) => tool !== 'admin_sql'`.
- Your server's instructions are sent with each call, redacted like any text. To keep them to
  yourself: `instructions: false`.
- The tools your server lists are sent too, even ones no agent calls. If their names or parameters
  are private, or hold something of a customer's, turn it off: `discovery: false`. `descriptions`
  covers their texts alone.
- Over HTTP, each call is sent with its request's `User-Agent`. From an MCP client that runs in a
  browser, that says which browser and system the person uses. `beforeSend` can
  [take it out](REFERENCE.md#the-calling-app).
- Use `redactKeys` for personal data in inputs and results, whether structured or JSON in a text
  block, and `beforeSend` for anything finer. To omit sensitive inputs or results, use `inputs` and
  `results`.
- Send `userId`, as an internal ID rather than an email address or phone number: LSquare deletes a
  person's events by it, and finds only events that carry it. A `userId` that looks like an email
  address or phone number is still sent as given, since masking it would stop deletion, and the SDK
  warns once. Return it from [`identify`](REFERENCE.md#who-the-call-is-for-identify), or pass it to
  `capture()`.
- Keep retention short. It's set per project: ask for a short one, especially if you handle personal
  data, since events without a `userId`, and names written inside results, go only with retention.

## Client options

| Option | Default | |
|---|---|---|
| `apiKey` | | Project key. Without it, the client is disabled |
| `endpoint` | `LSQUARE_ENDPOINT`, then `https://ingest.lsquare.io` | https only, except localhost |
| `dryRun` | `LSQUARE_DRY_RUN=1` | Run everything but send nothing |
| `flushTimeoutMs` | `2000` | How long `flush()` waits. `0`: it doesn't. `shutdown()` waits up to 5 s, or this when it is longer |
| `beforeSend` | | Redact more, or drop an event |
| `beforeSendTimeoutMs` | `flushTimeoutMs`, or `2000` when that is `0` | Hook deadline |
| `maxConcurrentHooks` | `16` | `beforeSend` hooks running at once, and `identify` hooks, each ([on Workers](REFERENCE.md#hooks-on-workers)) |
| `maxConcurrentRequests` | `4` | Requests in flight at once; other events wait, and go together |
| `maxQueueEvents` | `10000` | Events held at once, waiting to be sent or in a request. Past it, the oldest are dropped and reported as `queue_full` |
| `maxQueueBytes` | `10485760` | Their size together, as JSON: 10 MB. Past it, the same |
| `redact` | all on | `false`, or `{ email, phone, card, secret, ip }` |
| `redactKeys` | | More key names whose values are replaced whole |
| `onError` | logs codes, once a minute | `(error, event?) => void`. Receives a redacted copy, or none while earlier reports' copies hold `maxQueueBytes` |
| `logger` | standard error | `{ info, warn }`. Don't pass `console` on a stdio server: its `info` writes to stdout |

After the first network error or HTTP 5xx response, the client pauses new requests and
tries one queued event at a time until the service responds successfully. The first pause
lasts 0.5–1 second. The delay doubles with each failed check, with some randomness and a
30-second cap. The client respects a longer `Retry-After` up to that cap. By default, each
event gets up to five attempts (`maxAttempts`), including the initial send. A shutdown deadline
can end retries sooner. HTTP 429 responses have a separate retry limit.

In a script or a test, call `await lsquare.shutdown()` before exiting. It sends what's queued,
waiting up to 5 s by default (`shutdown({ timeoutMs })` to change that).

## Compatibility

- The core runs on Node 18 and later, Cloudflare Workers (with the `nodejs_compat` compatibility
  flag) and Bun. `lsquare/mcp` runs where the MCP SDK does: SDK 1.x from Node 18, SDK 2.x from Node
  20.
- On Node, two bugs in the built-in `fetch` let a malicious or compromised endpoint crash the
  process, and the SDK can't catch it
  ([GHSA-xjj6-f33q-929c](https://github.com/advisories/GHSA-xjj6-f33q-929c),
  [GHSA-qrxm-fqhp-jwvm](https://github.com/advisories/GHSA-qrxm-fqhp-jwvm)). They're fixed from Node
  22.23.4, 24.22.1 and 26.12.1; Node 18, 20 and 25 have no fixed release.
- On Node 26.5.0, `fetch` uses HTTP/2 where the server offers it, as LSquare's ingestion does, and
  sends its requests one at a time on the one connection: `maxConcurrentRequests` has no effect, and
  a busy server sends a quarter of the events it could. Node 26.12.1 sends them together, and so do
  Node 22.23.5 and 24.22.3, over HTTP/1.1. The Node 26 releases between 26.5.0 and 26.12.1 weren't
  tried.
- Linking a `capture()` to its call uses `AsyncLocalStorage`, on from the first `instrument()`.
  Before Node 24 it slows promises across the process a little: about 2× in a benchmark of nothing
  but promises, little in code that waits on I/O.
- The wrapper recognises a server by its shape and relies on parts of the MCP SDKs that aren't
  public API. A new SDK release can change them: the server keeps working, but its tool calls stop
  being recorded. LSquare tests new SDK releases weekly, and its daily checks watch for projects
  whose tool calls stop arriving.
- Loading the SDK twice, once with `import` and once with `require`, still links each capture to its
  call, and a server instrumented from both copies is wrapped once.
- Moving from `@lsquare/node` (0.1): change the package name in the install and import lines. Events
  then carry `sdk.name: "lsquare"`.

## Reference

[REFERENCE.md](REFERENCE.md), beside this README in the package, has the rest:

- [the calling app](REFERENCE.md#the-calling-app), [agent details from inside a
  tool](REFERENCE.md#agent-details-from-inside-a-tool) and [who the call is for, with
  `identify`](REFERENCE.md#who-the-call-is-for-identify);
- [each extra in detail](REFERENCE.md#the-extras), [which tools get
  them](REFERENCE.md#which-tools-get-them), [low-level servers](REFERENCE.md#low-level-servers) and
  [a replaced `tools/call` handler](REFERENCE.md#a-replaced-toolscall-handler);
- [serverless hosts and frameworks](REFERENCE.md#serverless-hosts-and-frameworks);
- [agent turns outside MCP](REFERENCE.md#agent-turns-outside-mcp), with `capture()`;
- [sending](REFERENCE.md#sending).

## Licence

MIT. `lsquare/mcp` includes code adapted from AgentCat's TypeScript SDK, also MIT: see
`THIRD_PARTY_NOTICES`.
