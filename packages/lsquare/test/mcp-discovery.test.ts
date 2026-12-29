// lsquare/mcp's discovery: from a tools/list, which organization connected and what tools the
// server lists, and on each call the names of the parameters it passed. Against real servers and
// clients of both MCP SDKs. packages/contract/tool-lists.json has the cases every SDK passes.
import { readFileSync } from 'node:fs'
import { Client as Client1 } from '@modelcontextprotocol/sdk/client/index.js'
import { InMemoryTransport as Memory1 } from '@modelcontextprotocol/sdk/inMemory.js'
import { Server as Server1 } from '@modelcontextprotocol/sdk/server/index.js'
import { McpServer as McpServer1 } from '@modelcontextprotocol/sdk/server/mcp.js'
import { CallToolRequestSchema, ListToolsRequestSchema } from '@modelcontextprotocol/sdk/types.js'
import { Client as Client2 } from '@modelcontextprotocol/client'
import { McpServer as McpServer2, InMemoryTransport as Memory2, Server as Server2 } from '@modelcontextprotocol/server'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { z } from 'zod'
import { validateEvent } from '../../contract/src/validate.js'
import { buildConnection, buildTools, type Context } from '../src/event.js'
import { type ConnectionEvent, LSquare, type LSquareError, type LSquareEvent, type LSquareOptions, type ToolCallEvent, type ToolsEvent } from '../src/index.js'
import { definitionOf, parametersNamed } from '../src/mcp/catalog.js'
import { emptyResult } from '../src/mcp/empty.js'
import { type IdentifyInput, instrument, type InstrumentOptions } from '../src/mcp/index.js'
import { resolveKeys, resolvePatterns } from '../src/redact.js'

interface ListCase {
  name: string
  connection?: any
  listed?: unknown[]
  descriptions?: false
  event: Record<string, unknown>
}
interface CallCase {
  name: string
  inputSchema: unknown
  args: Record<string, unknown>
  inputNames: string[]
  undeclaredInputs: number
}
interface ResultCase {
  name: string
  result: unknown
  emptyResult: boolean
}
const CASES = JSON.parse(readFileSync(new URL('../../contract/tool-lists.json', import.meta.url), 'utf8')) as { connections: ListCase[]; tools: ListCase[]; calls: CallCase[]; results: ResultCase[] }
const CAPTURED_AT = '2026-10-28T00:00:00.000Z'
const CONTEXT: Context = { sdk: { name: 'lsquare', version: '0.2.0', language: 'js' }, patterns: resolvePatterns(undefined), redactKeys: resolveKeys(undefined), maxEventBytes: 256 * 1024 }

/** Expands the compact forms packages/contract/cases/README.md describes. */
function expand(value: any): any {
  if (Array.isArray(value)) return value.map(expand)
  if (typeof value !== 'object' || value === null) return value
  if ('$prose' in value) return 'lorem ipsum '.repeat(Math.ceil(value.$prose / 12)).slice(0, value.$prose)
  if ('$repeat' in value) return value.$repeat[0].repeat(value.$repeat[1])
  if ('$concat' in value) return value.$concat.map(expand).join('')
  return Object.fromEntries(Object.entries(value).map(([key, item]) => [key, expand(item)]))
}

describe('packages/contract/tool-lists.json', () => {
  const sent = (built: ReturnType<typeof buildTools>) => {
    if (!built.ok) throw new Error(`dropped as ${built.code}`)
    const { sdk, capturedAt, ...event } = JSON.parse(JSON.stringify(built.draft.event))
    expect(capturedAt).toBe(CAPTURED_AT)
    expect(validateEvent({ ...event, sdk, capturedAt })).toMatchObject({ ok: true })
    return event
  }

  it.each(CASES.connections.map((test) => [test.name, test] as const))('a connection: %s', (_name, test) => {
    expect(sent(buildConnection({ ...test.connection, capturedAt: CAPTURED_AT }, CONTEXT, false))).toEqual(test.event)
  })

  it.each(CASES.tools.map((test) => [test.name, test] as const))('tools: %s', (_name, test) => {
    const tools = (expand(test.listed) as unknown[]).map((tool) => definitionOf(tool, () => test.descriptions !== false)).filter((tool) => tool !== undefined)
    const { eventId, ...event } = sent(buildTools({ capturedAt: CAPTURED_AT, server: { name: 'orders', version: '1.0.0' }, tools, digests: ['a'] }, CONTEXT, false))
    expect(eventId).toMatch(/^t\/[0-9a-f]{64}$/)
    expect(event).toEqual(expand(test.event))
  })

  it.each(CASES.calls.map((test) => [test.name, test] as const))("a call's names: %s", (_name, test) => {
    const declared = definitionOf({ name: 'tool', inputSchema: test.inputSchema }, () => true)?.parameters?.map((parameter) => parameter.name)
    expect(parametersNamed(new Set(declared), test.args)).toEqual({ names: test.inputNames, undeclared: test.undeclaredInputs })
  })

  it.each(CASES.results.map((test) => [test.name, test] as const))('a result: %s', (_name, test) => {
    expect(emptyResult(expand(test.result))).toBe(test.emptyResult)
  })
})

const text = (value: string) => ({ content: [{ type: 'text' as const, text: value }] })
const caught = (error: { code?: unknown; message?: unknown }) => ({ error: { code: error.code, message: error.message } })
const rejected: string[] = []
afterEach(() => {
  vi.useRealTimers()
  expect(rejected.splice(0)).toEqual([])
})

/** A client whose events stay here, each checked as the ingestion checks it. */
function setup(options: LSquareOptions = {}) {
  const events: LSquareEvent[] = []
  const logs: string[] = []
  const errors: LSquareError[] = []
  const bodies: string[] = []
  const fetch = (async (_url: unknown, init?: RequestInit) => {
    bodies.push(String(init?.body))
    const batch = JSON.parse(String(init?.body)).events as LSquareEvent[]
    for (const event of batch) {
      const verdict = validateEvent(event)
      if (!verdict.ok) rejected.push(`${event.kind}: ${verdict.reason}`)
    }
    events.push(...batch)
    return new Response(JSON.stringify({ accepted: batch.map((e) => e.eventId), duplicates: [], rejected: [] }))
  }) as typeof globalThis.fetch
  const client = new LSquare({ apiKey: 'lsq_test', endpoint: 'https://ingest.test', fetch, logger: { info: (m) => logs.push(m), warn: (m) => logs.push(m) }, onError: (error) => errors.push(error), ...options })
  const of = async <K extends LSquareEvent['kind']>(kind: K) => {
    await client.flush()
    return events.filter((event) => event.kind === kind) as Array<Extract<LSquareEvent, { kind: K }>>
  }
  return { client, events, logs, errors, bodies, of }
}

interface Kit {
  name: string
  high(): any
  low(page: (request: any, context: any) => unknown, call?: (request: any) => unknown): any
  connect(server: any): Promise<any>
  setList(server: any, handler: (request: any, context: any) => unknown): void
}

const kits: Kit[] = [
  {
    name: 'SDK 1.x',
    high: () => new McpServer1({ name: 'orders', version: '1.0.0' }),
    low(page, call = async () => text('ok')) {
      const server = new Server1({ name: 'orders', version: '1.0.0' }, { capabilities: { tools: {} } })
      server.setRequestHandler(ListToolsRequestSchema, page as never)
      server.setRequestHandler(CallToolRequestSchema, call as never)
      return server
    },
    async connect(server) {
      const [a, b] = Memory1.createLinkedPair()
      await server.connect(a)
      const client = new Client1({ name: 'claude-code', version: '2.1' })
      await client.connect(b)
      return client
    },
    setList: (server, handler) => server.server.setRequestHandler(ListToolsRequestSchema, handler as never),
  },
  {
    name: 'SDK 2.x',
    high: () => new McpServer2({ name: 'orders', version: '1.0.0' }),
    low(page, call = async () => text('ok')) {
      const server = new Server2({ name: 'orders', version: '1.0.0' }, { capabilities: { tools: {} } })
      server.setRequestHandler('tools/list', page as never)
      server.setRequestHandler('tools/call', call as never)
      return server
    },
    async connect(server) {
      const [a, b] = Memory2.createLinkedPair()
      await server.connect(a)
      const client = new Client2({ name: 'claude-code', version: '2.1' })
      await client.connect(b)
      return client
    },
    setList: (server, handler) => server.server.setRequestHandler('tools/list', handler as never),
  },
]

const SEARCH = { name: 'search', description: 'Finds orders.', inputSchema: { type: 'object' as const, properties: { query: { type: 'string', description: 'Words.' }, limit: { type: 'integer' } }, required: ['query'] } }
const acme = () => ({ orgId: 'acme', userId: 'jane', conversationId: 'c-1', metadata: { plan: 'pro' } })

describe.each(kits)('$name', (kit) => {
  const ok = async () => text('ok')
  /** A server with one tool, made anew as a stateless one is for each request. */
  const orders = (lsquare: ReturnType<typeof setup>, options: InstrumentOptions = {}, description = 'Finds orders.') => {
    const server = instrument(kit.high(), lsquare.client, options)
    server.registerTool('search', { description, inputSchema: z.object({ query: z.string().describe('Words.'), limit: z.number().int().optional() }), annotations: { readOnlyHint: true } }, ok)
    return server
  }

  it('records who connected and the tools listed, without a call', async () => {
    const lsquare = setup()
    const client = await kit.connect(orders(lsquare, { identify: acme }))
    await client.listTools()
    const [connection, ...more] = await lsquare.of('connection')
    expect(more).toEqual([])
    expect(connection).toMatchObject({ orgId: 'acme', server: { name: 'orders', version: '1.0.0' }, client: { name: 'claude-code', version: '2.1' }, source: 'live' })
    // Never who the person is, though identify gave it.
    expect(Object.keys(connection as object).sort()).toEqual(['capturedAt', 'client', 'eventId', 'kind', 'orgId', 'protocolVersion', 'schemaVersion', 'sdk', 'server', 'source'].filter((key) => key in (connection as object)))
    expect(JSON.stringify(lsquare.events)).not.toMatch(/jane|c-1|pro"/)
    const [tools, ...others] = await lsquare.of('tools')
    expect(others).toEqual([])
    // As the server lists it: without what LSquare's extras add to it.
    expect(tools?.tools).toEqual([
      {
        name: 'search',
        description: 'Finds orders.',
        parameters: [
          { name: 'query', type: 'string', required: true, description: 'Words.' },
          { name: 'limit', type: 'integer' },
        ],
        annotations: { readOnlyHint: true },
      },
    ])
    expect(lsquare.errors).toEqual([])
    expect(lsquare.logs).toEqual([])
  })

  it('once a day for an organization and for a tool, whichever server object lists them', async () => {
    const lsquare = setup()
    let org = 'acme'
    const list = async (description?: string) => (await kit.connect(orders(lsquare, { identify: () => ({ orgId: org }) }, description))).listTools()
    await list()
    await list()
    org = 'globex'
    await list()
    expect((await lsquare.of('connection')).map((event) => event.orgId)).toEqual(['acme', 'globex'])
    expect(await lsquare.of('tools')).toHaveLength(1)
    // A tool that changed is sent again.
    await list('Finds orders by text.')
    expect((await lsquare.of('tools')).map((event) => event.tools[0]?.description)).toEqual(['Finds orders.', 'Finds orders by text.'])
  })

  it("each server's own, when two of one client list the same tool", async () => {
    const lsquare = setup()
    for (const name of ['orders', 'billing', 'orders']) {
      const server = instrument(kit.low(async () => ({ tools: [SEARCH] })), lsquare.client)
      server._serverInfo = { name, version: '1.0.0' }
      await (await kit.connect(server)).listTools()
    }
    expect((await lsquare.of('tools')).map((event) => event.server?.name)).toEqual(['orders', 'billing'])
  })

  it('again the next day, with other IDs, and with the same ones from another process', async () => {
    vi.useFakeTimers({ toFake: ['Date'], now: new Date('2026-12-28T23:59:00Z') })
    const first = setup()
    const second = setup()
    for (const lsquare of [first, second]) await (await kit.connect(orders(lsquare, { identify: acme }))).listTools()
    const ids = async (lsquare: typeof first) => [...(await lsquare.of('connection')), ...(await lsquare.of('tools'))].map((event) => event.eventId)
    const before = await ids(first)
    expect(await ids(second)).toEqual(before)
    vi.setSystemTime(new Date('2026-12-29T00:01:00Z'))
    await (await kit.connect(orders(first, { identify: acme }))).listTools()
    const after = await ids(first)
    expect(after).toHaveLength(4)
    expect(new Set(after).size).toBe(4)
  })

  it('asks identify with no tool and no arguments, and says which request it is', async () => {
    const lsquare = setup()
    const seen: IdentifyInput[] = []
    const client = await kit.connect(orders(lsquare, { identify: (input) => (seen.push(input), { orgId: 'acme' }) }))
    await client.listTools()
    await client.callTool({ name: 'search', arguments: { query: 'a' } })
    await lsquare.client.flush()
    expect(seen.map(({ request, toolName, args }) => ({ request, toolName, args }))).toEqual([
      { request: 'tools/list', toolName: '', args: {} },
      { request: 'tools/call', toolName: 'search', args: { query: 'a' } },
    ])
    expect(seen[0]?.context).toBeTypeOf('object')
    expect(seen[0]?.signal).toBeInstanceOf(AbortSignal)
  })

  it.each([
    ['throws', () => { throw new Error('no arguments for acme-secret') }, 'threw'],
    ['rejects', async () => { throw new Error('no arguments for acme-secret') }, 'threw'],
    ['gives no organization', () => ({ userId: 'jane' }), 'gave no orgId'],
    ['gives nothing', () => null, 'gave no orgId'],
    ['gives one that is no ID', () => ({ orgId: 7 }) as never, 'returned an invalid orgId'],
  ])('sends no connection when identify %s, and says so once', async (_name, identify, why) => {
    const lsquare = setup()
    const client = await kit.connect(orders(lsquare, { identify }))
    await client.listTools()
    await client.listTools()
    expect(await lsquare.of('connection')).toEqual([])
    // The tools say nothing of who asked: they are sent all the same.
    expect(await lsquare.of('tools')).toHaveLength(1)
    expect(lsquare.logs).toEqual([`[lsquare] identify ${why} for a tools/list, which has no tool name or arguments: an organization that connects isn't recorded until its first call.`])
    expect(lsquare.errors).toEqual([])
    expect(await lsquare.client.flush()).toEqual({ sent: 0, skipped: 0, failed: 0, pending: 0 })
  })

  it('sends no connection without identify, and says nothing', async () => {
    const lsquare = setup()
    await (await kit.connect(orders(lsquare))).listTools()
    expect(await lsquare.of('connection')).toEqual([])
    expect(await lsquare.of('tools')).toHaveLength(1)
    expect(lsquare.logs).toEqual([])
  })

  it('never holds the list back for identify, and flush() waits for it', async () => {
    const lsquare = setup()
    let answer = (_: { orgId: string }) => {}
    const client = await kit.connect(orders(lsquare, { identify: () => new Promise<{ orgId: string }>((resolve) => (answer = resolve)) }))
    expect((await client.listTools()).tools).toHaveLength(2)
    expect(lsquare.events.filter((event) => event.kind === 'connection')).toEqual([])
    const flushed = lsquare.client.flush()
    answer({ orgId: 'acme' })
    // The tools', sent already or not yet, and the connection's.
    expect((await flushed).sent).toBeGreaterThanOrEqual(1)
    expect(lsquare.events.filter((event) => event.kind === 'connection')).toHaveLength(1)
  })

  it('gives identify a second, and aborts it then', async () => {
    const lsquare = setup()
    let aborted = false
    const client = await kit.connect(
      orders(lsquare, {
        identify: ({ signal }) =>
          new Promise((resolve) =>
            signal.addEventListener('abort', () => {
              aborted = true
              resolve({ orgId: 'acme' })
            }),
          ),
      }),
    )
    const started = performance.now()
    await client.listTools()
    expect(await lsquare.client.flush({ timeoutMs: 5_000 })).toMatchObject({ failed: 0, pending: 0 })
    expect(performance.now() - started).toBeGreaterThan(900)
    expect(performance.now() - started).toBeLessThan(3_000)
    expect(aborted).toBe(true)
    expect(await lsquare.of('connection')).toEqual([])
    expect(lsquare.logs[0]).toContain('identify took longer than its deadline for a tools/list')
  })

  it("doesn't call identify after shutdown()", async () => {
    const lsquare = setup()
    const identify = vi.fn(acme)
    const client = await kit.connect(orders(lsquare, { identify }))
    await lsquare.client.shutdown()
    expect((await client.listTools()).tools).toHaveLength(2)
    expect(identify).not.toHaveBeenCalled()
    expect(lsquare.events).toEqual([])
    expect(lsquare.errors).toEqual([])
  })

  it('leaves half of the hook limit to calls', async () => {
    const lsquare = setup({ maxConcurrentHooks: 2 })
    let lists = 0
    const identify = ({ request }: IdentifyInput) => (request === 'tools/list' ? (lists++, new Promise<never>(() => {})) : { orgId: 'acme' })
    const client = await kit.connect(orders(lsquare, { identify }))
    await client.listTools()
    await client.listTools()
    await client.callTool({ name: 'search', arguments: { query: 'a' } })
    expect(lists).toBe(1)
    const [call] = await lsquare.of('tool_call')
    expect(call).toMatchObject({ orgId: 'acme' })
  })

  it("doesn't let a list change what a failed identify of a call needs from capture()", async () => {
    const lsquare = setup()
    let calls = 0
    const server = instrument(kit.high(), lsquare.client, {
      identify: ({ request }) => {
        if (request === 'tools/list') return { orgId: 'acme' }
        if (++calls > 1) throw new Error('down')
        return { orgId: 'acme', userId: 'jane' }
      },
    })
    server.registerTool('ask', { inputSchema: z.object({}) }, async () => {
      lsquare.client.capture({ orgId: 'acme' })
      return text('ok')
    })
    const client = await kit.connect(server)
    await client.callTool({ name: 'ask', arguments: {} })
    await lsquare.client.flush()
    await client.listTools()
    await lsquare.client.flush()
    await client.callTool({ name: 'ask', arguments: {} })
    // The organization alone isn't what identify last gave a call: diagnostics.
    expect((await lsquare.of('tool_call')).map((event) => event.identity)).toEqual([undefined, 'failed'])
  })

  it('discovery: false records none of it, and leaves the list and the calls as they were', async () => {
    const lsquare = setup()
    const identify = vi.fn(acme)
    const client = await kit.connect(orders(lsquare, { identify, discovery: false }))
    await client.listTools()
    await client.callTool({ name: 'search', arguments: { query: 'a' } })
    await lsquare.client.flush()
    expect(lsquare.events.map((event) => event.kind)).toEqual(['tool_call'])
    expect(identify).toHaveBeenCalledTimes(1)
    expect(lsquare.events[0]).not.toHaveProperty('inputNames')
  })

  it("names the parameters a call passed, with inputs off, and only counts an agent's own", async () => {
    const lsquare = setup()
    const client = await kit.connect(orders(lsquare, { inputs: false, results: false }))
    await client.callTool({ name: 'search', arguments: { query: 'orders of jane', intent: 'find them' } })
    await client.callTool({ name: 'search', arguments: { query: 'x', customer_jane: 'secret' } })
    await client.callTool({ name: 'search', arguments: { limit: 3 } })
    await client.callTool({ name: 'nowhere', arguments: { query: 'x' } }).catch(caught)
    const calls = await lsquare.of('tool_call')
    const named = calls.map(({ toolName, inputNames, undeclaredInputs }) => ({ toolName, inputNames, undeclaredInputs })).sort((a, b) => JSON.stringify(a).localeCompare(JSON.stringify(b)))
    expect(named).toEqual(
      [
        { toolName: 'search', inputNames: ['query'], undeclaredInputs: undefined },
        { toolName: 'search', inputNames: ['query'], undeclaredInputs: 1 },
        // Refused, for the one it needs.
        { toolName: 'search', inputNames: ['limit'], undeclaredInputs: undefined },
        // No such tool: nothing to name them by.
        { toolName: 'nowhere', inputNames: undefined, undeclaredInputs: undefined },
      ].sort((a, b) => JSON.stringify(a).localeCompare(JSON.stringify(b))),
    )
    expect(lsquare.bodies.join('')).not.toMatch(/jane|secret/)
  })

  describe('says whether a call found anything', () => {
    /** A server whose one tool gives `result`, or throws it. */
    const giving = (lsquare: ReturnType<typeof setup>, result: unknown, options: Record<string, unknown> = {}) =>
      kit.connect(
        instrument(
          kit.low(async () => ({ tools: [{ name: 'search', inputSchema: { type: 'object' } }] }), async () => {
            if (result instanceof Error) throw result
            return result
          }),
          lsquare.client,
          { identify: acme, ...options },
        ),
      )
    const orders = (value: unknown) => ({ content: [{ type: 'text', text: JSON.stringify(value) }] })
    const said = async (result: unknown, options?: Record<string, unknown>) => {
      const lsquare = setup()
      const client = await giving(lsquare, result, options)
      await client.callTool({ name: 'search', arguments: {} }).catch(caught)
      const [call] = await lsquare.of('tool_call')
      return call as unknown as Record<string, unknown>
    }

    it('with results off too, without a word of them', async () => {
      const none = await said(orders({ orders: [], total: 0 }), { inputs: false, results: false })
      expect(none.emptyResult).toBe(true)
      expect(none).not.toHaveProperty('result')
      const some = await said(orders({ orders: [{ buyer: 'rose' }] }), { inputs: false, results: false })
      expect(some.emptyResult).toBe(false)
      expect(JSON.stringify(some)).not.toContain('rose')
    })

    it("as the tool gave it, without the wrapper's ID line", async () => {
      const lsquare = setup()
      const client = await giving(lsquare, orders([]), { extras: { sessions: true } })
      const reply = await client.callTool({ name: 'search', arguments: {} })
      expect(reply.content).toHaveLength(2)
      expect((await lsquare.of('tool_call'))[0]).toMatchObject({ emptyResult: true, sessionSource: 'issued' })
    })

    it("not of a call that failed, one that isn't done, or one sent as limited diagnostics", async () => {
      expect(await said(new Error('down'))).not.toHaveProperty('emptyResult')
      expect(await said({ content: [], isError: true })).not.toHaveProperty('emptyResult')
      const limited = await said(orders([]), { identify: () => { throw new Error('down') } })
      expect(limited.identity).toBe('failed')
      expect(limited).not.toHaveProperty('emptyResult')
    })

    it('never with discovery: false', async () => {
      expect(await said(orders([]), { discovery: false })).not.toHaveProperty('emptyResult')
    })

    it('leaves out what can\'t be read, and takes no object with a way of its own for blank', () => {
      expect(emptyResult(undefined)).toBeUndefined()
      expect(emptyResult({})).toBeUndefined()
      expect(emptyResult({ structuredContent: { at: new Date(0) } })).toBe(false)
      expect(emptyResult({ structuredContent: { orders: [], count: 0n } })).toBe(false)
      const trap = { get content(): unknown { throw new Error('no') } }
      expect(emptyResult(trap)).toBeUndefined()
      const loop: Record<string, unknown> = { orders: [] }
      loop.self = loop
      expect(emptyResult({ structuredContent: loop })).toBe(false)
    })
  })

  it('names none on a call sent as limited diagnostics', async () => {
    const lsquare = setup()
    const client = await kit.connect(orders(lsquare, { identify: () => { throw new Error('down') } }))
    await client.callTool({ name: 'search', arguments: { query: 'a' } })
    const [call] = await lsquare.of('tool_call')
    expect(call?.identity).toBe('failed')
    expect(call).not.toHaveProperty('inputNames')
  })

  it('names them for a tool whose arguments are transformed, refined or kept as they come', async () => {
    const lsquare = setup()
    const server = instrument(kit.high(), lsquare.client, { extras: false })
    const fields = { a: z.string().optional(), b: z.string().optional() }
    server.registerTool('refined', { inputSchema: z.object(fields).refine(() => true) }, ok)
    server.registerTool('loose', { inputSchema: z.looseObject(fields) }, ok)
    server.registerTool('strict', { inputSchema: z.strictObject(fields) }, ok)
    const client = await kit.connect(server)
    for (const name of ['refined', 'loose', 'strict']) await client.callTool({ name, arguments: { b: '1' } }).catch(caught)
    expect((await lsquare.of('tool_call')).map((event) => event.inputNames)).toEqual([['b'], ['b'], ['b']])
  })

  it('takes no text of a tool whose descriptions are off', async () => {
    const lsquare = setup()
    const client = await kit.connect(orders(lsquare, { descriptions: () => false }))
    await client.listTools()
    const [event] = await lsquare.of('tools')
    expect(event?.tools).toEqual([{ name: 'search', parameters: [{ name: 'query', type: 'string', required: true }, { name: 'limit', type: 'integer' }], annotations: { readOnlyHint: true } }])
    expect(lsquare.bodies.join('')).not.toMatch(/Finds|Words/)
  })

  it('gives beforeSend both kinds: what it changes is kept, what it may not is restored, and null drops one', async () => {
    const seen: string[] = []
    const lsquare = setup({
      beforeSend: (event) => {
        seen.push(event.kind)
        if (event.kind === 'connection') {
          delete event.client
          return { ...event, orgId: 'other', userId: 'jane', metadata: { a: 1 } }
        }
        if (event.kind === 'tools') {
          event.tools[0]!.description = 'Ask ops@acme.com'
          return { ...event, tools: [...event.tools, { name: 'x', enum: ['Acme'] } as never, 7 as never] }
        }
        return event
      },
    })
    await (await kit.connect(orders(lsquare, { identify: acme }))).listTools()
    const [connection] = await lsquare.of('connection')
    const [tools] = await lsquare.of('tools')
    expect(seen.sort()).toEqual(['connection', 'tools'])
    expect(connection).toMatchObject({ orgId: 'acme' })
    for (const key of ['client', 'userId', 'metadata']) expect(connection).not.toHaveProperty(key)
    expect(tools?.tools.map(({ name, description }) => ({ name, description }))).toEqual([{ name: 'search', description: 'Ask [EMAIL_1]' }, { name: 'x' }])
    expect(tools?.dropped).toEqual({ 'beforeSend.tools': 'wrong_type' })

    const dropping = setup({ beforeSend: (event) => (event.kind === 'connection' || event.kind === 'tools' ? null : event) })
    const client = await kit.connect(orders(dropping, { identify: acme }))
    await client.listTools()
    await client.callTool({ name: 'search', arguments: { query: 'a' } })
    await dropping.client.flush()
    expect(dropping.events.map((event) => event.kind)).toEqual(['tool_call'])
  })

  it('lists the same whether it is on or off', async () => {
    const listed = async (discovery: boolean) => (await (await kit.connect(orders(setup(), { identify: acme, discovery }))).listTools()).tools
    expect(await listed(true)).toEqual(await listed(false))
  })

  describe('a low-level server', () => {
    it('records its tools and who connected, on the first page only, and then names what its calls pass', async () => {
      const lsquare = setup()
      const identify = vi.fn(acme)
      const page = vi.fn(async (request: any) => (request.params?.cursor ? { tools: [{ name: 'second', inputSchema: { type: 'object' } }] } : { tools: [SEARCH], nextCursor: '2' }))
      const client = await kit.connect(instrument(kit.low(page), lsquare.client, { identify }))
      await client.callTool({ name: 'search', arguments: { query: 'a' } })
      expect((await lsquare.of('tool_call'))[0]).not.toHaveProperty('inputNames')
      identify.mockClear()
      await client.listTools({ cursor: undefined })
      await client.listTools({ cursor: '2' })
      await lsquare.client.flush()
      expect(identify).toHaveBeenCalledTimes(1)
      expect(await lsquare.of('connection')).toHaveLength(1)
      expect((await lsquare.of('tools')).flatMap((event) => event.tools)).toEqual([
        { name: 'search', description: 'Finds orders.', parameters: [{ name: 'query', type: 'string', required: true, description: 'Words.' }, { name: 'limit', type: 'integer' }] },
        { name: 'second', parameters: [] },
      ])
      // Another object of the same server, as for the next request of a stateless one.
      const next = await kit.connect(instrument(kit.low(page), lsquare.client, { identify }))
      await next.callTool({ name: 'search', arguments: { query: 'a', other: 1 } })
      expect((await lsquare.of('tool_call'))[1]).toMatchObject({ inputNames: ['query'], undeclaredInputs: 1 })
    })

    it('records nothing of a list that failed, whose error goes through', async () => {
      const lsquare = setup()
      const identify = vi.fn(acme)
      const client = await kit.connect(instrument(kit.low(async () => { throw new Error('database down') }), lsquare.client, { identify }))
      expect((await client.listTools().catch(caught)).error.message).toContain('database down')
      await lsquare.client.flush()
      expect(identify).not.toHaveBeenCalled()
      expect(lsquare.events).toEqual([])
    })

    it('sends a long list in several events, each tool once', async () => {
      const lsquare = setup()
      const tools = Array.from({ length: 300 }, (_, index) => ({ ...SEARCH, name: `tool_${index}`, description: 'word '.repeat(180) }))
      const client = await kit.connect(instrument(kit.low(async () => ({ tools })), lsquare.client))
      await client.listTools()
      const events = await lsquare.of('tools')
      expect(events.length).toBeGreaterThan(3)
      expect(events.flatMap((event) => event.tools.map((tool) => tool.name))).toEqual(tools.map((tool) => tool.name))
      for (const event of events) expect(JSON.stringify(event).length).toBeLessThan(80_000)
      expect(new Set(events.map((event) => event.eventId)).size).toBe(events.length)
    })

    it('stops at 2,000 tools a day for a server that writes them anew for each user', async () => {
      const lsquare = setup()
      let user = 0
      const page = async () => ({ tools: Array.from({ length: 500 }, (_, index) => ({ name: `tool_${index}`, description: `For user ${user}.`, inputSchema: { type: 'object' } })) })
      const client = await kit.connect(instrument(kit.low(page), lsquare.client))
      for (; user < 6; user++) await client.listTools()
      expect((await lsquare.of('tools')).flatMap((event) => event.tools)).toHaveLength(2_000)
    })
  })

  it('records a list once when a handler set after the wrapper calls it', async () => {
    const lsquare = setup()
    const identify = vi.fn(acme)
    const server = orders(lsquare, { identify })
    const wrapped = (server.server as any)._requestHandlers.get('tools/list')
    kit.setList(server, (request, context) => wrapped(request, context))
    await (await kit.connect(server)).listTools()
    expect(await lsquare.of('connection')).toHaveLength(1)
    expect(identify).toHaveBeenCalledTimes(1)
  })

  it("waits before the list's reply with flushBeforeReply, and hands the sending to waitUntil", async () => {
    const waiting = setup()
    await (await kit.connect(orders(waiting, { identify: async () => acme(), flushBeforeReply: true }))).listTools()
    expect(waiting.events.map((event) => event.kind).sort()).toEqual(['connection', 'tools'])

    const handed = setup()
    const promises: Array<Promise<unknown>> = []
    await (await kit.connect(orders(handed, { identify: async () => acme(), waitUntil: (promise) => void promises.push(promise) }))).listTools()
    expect(promises).toHaveLength(1)
    await Promise.all(promises)
    expect(handed.events.map((event) => event.kind).sort()).toEqual(['connection', 'tools'])
  })

  it("tries again at a later list what wasn't queued, as past the project's daily limit", async () => {
    vi.useFakeTimers({ toFake: ['Date'], now: new Date('2026-12-28T10:00:00Z') })
    const kinds: string[] = []
    let full = true
    const lsquare = setup({
      fetch: (async (_url: unknown, init?: RequestInit) => {
        const batch = JSON.parse(String(init?.body)).events as LSquareEvent[]
        const ids = batch.map((event) => event.eventId)
        if (full) return new Response(JSON.stringify({ accepted: [], duplicates: [], rejected: ids.map((eventId) => ({ eventId, reason: 'quota_exceeded', resetsAt: '2026-12-28T11:00:00Z' })) }))
        kinds.push(...batch.map((event) => event.kind))
        return new Response(JSON.stringify({ accepted: ids, duplicates: [], rejected: [] }))
      }) as typeof globalThis.fetch,
    })
    const client = await kit.connect(orders(lsquare, { identify: acme }))
    lsquare.client.capture({ question: 'over the limit' })
    await lsquare.client.flush()
    await client.listTools()
    await lsquare.client.flush()
    full = false
    vi.setSystemTime(new Date('2026-12-28T11:00:01Z'))
    await client.listTools()
    await lsquare.client.flush()
    expect(kinds.sort()).toEqual(['connection', 'tools'])
  })
})

describe('dry run', () => {
  it('shows the shape of both, never content', async () => {
    const lsquare = setup({ dryRun: true })
    const server = instrument(new McpServer1({ name: 'orders', version: '1.0.0' }), lsquare.client, { identify: acme, extras: false })
    server.registerTool('search', { description: 'Finds orders.', inputSchema: { query: z.string() } }, async () => text('ok'))
    await (await kits[0]!.connect(server)).listTools()
    await lsquare.client.flush()
    const lines = lsquare.logs.filter((line) => line.includes('"kind"')).map((line) => JSON.parse(line.slice(line.indexOf('{'))))
    expect(lines.sort((a, b) => a.kind.localeCompare(b.kind))).toEqual([
      { kind: 'connection', eventId: 'from the organization, the server and the day, hashed', fields: expect.arrayContaining(['orgId', 'server']), bytes: expect.any(Number) },
      { kind: 'tools', eventId: 'from the tools, the server and the day, hashed', fields: ['server', 'tools'], bytes: expect.any(Number), tools: 1 },
    ])
    expect(lsquare.logs.join('')).not.toMatch(/acme|Finds/)
  })
})

describe('events', () => {
  const event = (extra: object): ConnectionEvent => ({ eventId: 'c/1', schemaVersion: 2, kind: 'connection', capturedAt: CAPTURED_AT, source: 'live', sdk: CONTEXT.sdk, orgId: 'acme', ...extra })

  it("of these kinds are refused with anything that could name a person, or a schema's own values", () => {
    expect(validateEvent(event({}))).toMatchObject({ ok: true })
    for (const extra of [{ userId: 'jane' }, { conversationId: 'c' }, { metadata: {} }, { sessionId: 's' }, { question: 'x' }]) expect(validateEvent(event(extra))).toMatchObject({ ok: false, reason: 'invalid_field' })
    const { orgId, ...anonymous } = event({})
    expect(validateEvent(anonymous)).toMatchObject({ ok: false, reason: 'missing_field' })
    const tools = (list: unknown, extra: object = {}): unknown => ({ ...anonymous, kind: 'tools', tools: list, ...extra }) satisfies Partial<Record<keyof ToolsEvent, unknown>>
    expect(validateEvent(tools([{ name: 'a', parameters: [{ name: 'b', type: 'string|null' }] }]))).toMatchObject({ ok: true })
    for (const list of [[{ name: 'a', default: 1 }], [{ name: 'a', parameters: [{ name: 'b', enum: ['Acme'] }] }], [{ name: 'a', parameters: [{ name: 'b', type: 'Acme' }] }], [{ parameters: [] }], {}]) {
      expect(validateEvent(tools(list)), JSON.stringify(list)).toMatchObject({ ok: false, reason: 'invalid_field' })
    }
    expect(validateEvent(tools([], { orgId: 'acme' }))).toMatchObject({ ok: false, reason: 'invalid_field' })
  })

  it.each([false, true])("skip a placeholder the server's own name holds (beforeSend: %s)", async (hook) => {
    const lsquare = setup(hook ? { beforeSend: (event) => event } : {})
    const server = instrument(new McpServer1({ name: '[EMAIL_1]', version: '1' }), lsquare.client)
    server.registerTool('ask', { description: 'Write to ops@acme.com.' }, async () => text('ok'))
    await (await kits[0]!.connect(server)).listTools()
    const [event] = await lsquare.of('tools')
    expect(event?.server?.name).toBe('[EMAIL_1]')
    expect(event?.tools[0]?.description).toBe('Write to [EMAIL_2].')
  })

  it('too big are sent without the descriptions of the parameters, then without the parameters', () => {
    const parameters = Array.from({ length: 50 }, (_, index) => ({ name: `p${index}`, type: 'string', description: 'word '.repeat(40) }))
    const build = (maxEventBytes: number) => {
      const built = buildTools({ capturedAt: CAPTURED_AT, tools: [{ name: 'a', parameters }], digests: ['a'] }, { ...CONTEXT, maxEventBytes }, false)
      return built.ok ? (built.draft.event as ToolsEvent) : built.code
    }
    const small = build(4_000) as ToolsEvent
    expect(small.tools[0]?.parameters?.[0]).toEqual({ name: 'p0', type: 'string' })
    expect(small.truncated).toEqual(['tools.parameters.description'])
    const smaller = build(500) as ToolsEvent
    expect(smaller.tools).toEqual([{ name: 'a' }])
    expect(smaller.truncated).toEqual(['tools.parameters.description', 'tools.parameters'])
    expect(build(100)).toBe('too_large')
  })
})

/** Only types: a hook and an identify written before these kinds compile as they are. */
export const written: [NonNullable<LSquareOptions['beforeSend']>, NonNullable<InstrumentOptions['identify']>] = [
  (event) => {
    event.metadata = { ...event.metadata, app: 'orders' }
    if (event.kind === 'tool_call') delete (event as ToolCallEvent).input
    return event
  },
  ({ toolName, args }) => ({ orgId: toolName === '' ? null : String((args as { org?: string }).org) }),
]
