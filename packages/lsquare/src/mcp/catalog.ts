// What a server's tool list says of its tools, for LSquare: each one's name, texts, parameters and
// hints. The values a schema holds (defaults, examples, what an enum accepts) are never read into
// it, only how many an enum has: some servers build them for each customer. Reads the app's values
// without ever throwing.
import { createHash } from 'node:crypto'
import type { Discovery } from '../client.js'
import { put } from '../json.js'
import { HINTS, isParameterName, isTypeName, MAX_PARAMETERS } from '../parameters.js'
import type { ToolDefinition, ToolParameter } from '../types.js'
import { own, read } from './read.js'

/** The tools one event carries, by the size of their texts, in characters: a long list takes several events. */
const MAX_EVENT_CHARS = 64_000
/** The most tools sent a day from each process, each change of one counted: a server that writes its tools anew for every user would send them without end. */
const MAX_TOOLS_A_DAY = 2_000
/** The most tools whose parameters are kept, for their calls. */
const MAX_KEPT = 10_000
/** The most branches of a schema read for its types. */
const MAX_BRANCHES = 20

/** Starts the day's record again where `day` isn't the one it is of. */
export function onDay(discovery: Discovery, day: string): void {
  if (discovery.day === day) return
  discovery.day = day
  discovery.connections.clear()
  discovery.tools.clear()
}

/** A tool's, by its name or its digest, on the server that lists it. */
const keyOf = (server: string | undefined, tool: string) => JSON.stringify([server ?? null, tool])

/** Keeps the parameters each tool declares, for its calls: a tool whose schema doesn't say has none kept. */
export function keepParameters(discovery: Discovery, server: string | undefined, tools: readonly ToolDefinition[]): void {
  for (const tool of tools) {
    const key = keyOf(server, tool.name)
    // One with more than an event carries was read only in part: which others it declares isn't known.
    if (tool.parameters === undefined || tool.parameters.length > MAX_PARAMETERS) discovery.parameters.delete(key)
    else if (discovery.parameters.size < MAX_KEPT || discovery.parameters.has(key)) discovery.parameters.set(key, tool.parameters.map((parameter) => parameter.name))
  }
}

/** The parameters a tool declares, as a list last gave them in this process. */
export function keptParameters(discovery: Discovery, server: string | undefined, tool: string): readonly string[] | undefined {
  return discovery.parameters.get(keyOf(server, tool))
}

/** The names a call's arguments have of those `declared`, and how many others; undefined for arguments that aren't an object. */
export function parametersNamed(declared: ReadonlySet<string>, args: unknown): { names: string[]; undeclared: number } | undefined {
  if (args !== undefined && (!isObject(args) || isList(args))) return undefined
  const names: string[] = []
  let undeclared = 0
  for (const name of args === undefined ? [] : Object.keys(args)) {
    if (!declared.has(name)) undeclared++
    else if (names.length < MAX_PARAMETERS) names.push(name)
  }
  return { names, undeclared }
}

/**
 * The tools a server lists that weren't sent yet today, as they are now, in as many groups as they
 * need events. Two servers of one client may list the same tool: each one's is sent.
 * `sent` tells whether a group was queued: only then are its tools not given again.
 */
export function unsent(discovery: Discovery, server: string | undefined, tools: readonly ToolDefinition[], send: (tools: ToolDefinition[], digests: string[]) => boolean): void {
  let group: ToolDefinition[] = []
  let digests: string[] = []
  let chars = 0
  const flush = () => {
    if (group.length > 0 && send(group, digests)) for (const digest of digests) discovery.tools.add(keyOf(server, digest))
    group = []
    digests = []
    chars = 0
  }
  const seen = new Set<string>()
  for (const tool of tools) {
    const json = JSON.stringify(tool)
    const digest = createHash('sha256').update(json, 'utf8').digest('base64url')
    if (discovery.tools.has(keyOf(server, digest)) || seen.has(digest)) continue
    if (discovery.tools.size + digests.length >= MAX_TOOLS_A_DAY) break
    if (chars > 0 && chars + json.length > MAX_EVENT_CHARS) flush()
    seen.add(digest)
    group.push(tool)
    digests.push(digest)
    chars += json.length
  }
  flush()
}

/** A listed tool, undefined for one without a name. `describes`: its texts, and its parameters', may be recorded. */
export function definitionOf(tool: unknown, describes: (name: string) => boolean): ToolDefinition | undefined {
  const name = own(tool, 'name')
  if (typeof name !== 'string' || name === '') return undefined
  const out: ToolDefinition = { name }
  const described = describes(name)
  if (described) {
    const title = textOf(own(tool, 'title')) ?? textOf(own(own(tool, 'annotations'), 'title'))
    if (title !== undefined) put(out, 'title', title)
    const description = textOf(own(tool, 'description'))
    if (description !== undefined) put(out, 'description', description)
  }
  const parameters = parametersOf(own(tool, 'inputSchema'), described)
  if (parameters) put(out, 'parameters', parameters)
  const given = own(tool, 'annotations')
  const annotations: NonNullable<ToolDefinition['annotations']> = {}
  for (const hint of HINTS) {
    const value = own(given, hint)
    if (typeof value === 'boolean') put(annotations, hint, value)
  }
  if (Object.keys(annotations).length > 0) put(out, 'annotations', annotations)
  return out
}

const textOf = (value: unknown): string | undefined => (typeof value === 'string' && value !== '' ? value : undefined)
const isObject = (value: unknown): value is object => typeof value === 'object' && value !== null

/** The keys JSON writes of an object, none for anything else. */
function keysOf(value: unknown): string[] {
  try {
    return isObject(value) && !Array.isArray(value) ? Object.keys(value) : []
  } catch {
    return []
  }
}

/** A list's entries, at most `max`. */
function entriesOf(value: unknown, max: number): unknown[] {
  if (!isList(value)) return []
  const length = read(value, 'length')
  const entries: unknown[] = []
  if (typeof length === 'number') for (let index = 0; index < length && index < max; index++) entries.push(read(value, String(index)))
  return entries
}

function isList(value: unknown): value is unknown[] {
  try {
    return Array.isArray(value)
  } catch {
    return false
  }
}

/**
 * The parameters an input schema declares, at its root; undefined where it doesn't say, by being
 * more than an object with properties (a union, a reference). One more than events carry is kept,
 * so what builds the event can tell that some were left out.
 */
function parametersOf(schema: unknown, described: boolean): ToolParameter[] | undefined {
  if (!isObject(schema)) return undefined
  const properties = own(schema, 'properties')
  if (!isObject(properties)) {
    const plain = own(schema, 'type') === 'object' && ['anyOf', 'oneOf', 'allOf', '$ref'].every((key) => own(schema, key) === undefined)
    return plain ? [] : undefined
  }
  const required = new Set(entriesOf(own(schema, 'required'), 10_000))
  const parameters: ToolParameter[] = []
  for (const name of keysOf(properties)) {
    if (!isParameterName(name)) continue
    if (parameters.length > MAX_PARAMETERS) break
    const given = own(properties, name)
    const target = resolved(schema, given)
    const parameter: ToolParameter = { name }
    const type = typeOf(schema, target)
    if (type !== undefined) put(parameter, 'type', type)
    const items = typeOf(schema, resolved(schema, own(branch(schema, target, 'items'), 'items')))
    if (items !== undefined) put(parameter, 'items', items)
    if (required.has(name)) put(parameter, 'required', true)
    const description = described ? (textOf(own(given, 'description')) ?? textOf(own(target, 'description'))) : undefined
    if (description !== undefined) put(parameter, 'description', description)
    const format = textOf(own(branch(schema, target, 'format'), 'format'))
    if (format !== undefined) put(parameter, 'format', format)
    const enumCount = enumCountOf(schema, target)
    if (enumCount !== undefined) put(parameter, 'enumCount', enumCount)
    parameters.push(parameter)
  }
  return parameters
}

/** What a schema is, or what its `$ref` to one of the root's own definitions is: followed once. */
function resolved(root: unknown, schema: unknown): unknown {
  const ref = own(schema, '$ref')
  const match = typeof ref === 'string' ? /^#\/(\$defs|definitions)\/([^/]+)$/.exec(ref) : null
  return match ? own(own(root, match[1] as string), match[2] as string) : schema
}

/** A schema's alternatives: those of its `anyOf` or `oneOf`, or itself. */
function branches(root: unknown, schema: unknown): unknown[] {
  const several = own(schema, 'anyOf') ?? own(schema, 'oneOf')
  return isList(several) ? entriesOf(several, MAX_BRANCHES).map((item) => resolved(root, item)) : [schema]
}

/** The first alternative with a field, as for a parameter that may also be null. */
function branch(root: unknown, schema: unknown, key: string): unknown {
  return branches(root, schema).find((item) => own(item, key) !== undefined)
}

function typeOf(root: unknown, schema: unknown): string | undefined {
  const names = new Set<string>()
  for (const item of branches(root, schema)) {
    const type = own(item, 'type')
    for (const name of isList(type) ? entriesOf(type, MAX_BRANCHES) : [type]) if (isTypeName(name)) names.add(name)
  }
  return names.size > 0 ? [...names].join('|') : undefined
}

/** How many values a schema lists, in an `enum` or as alternatives of one each. */
function enumCountOf(root: unknown, schema: unknown): number | undefined {
  let count = 0
  for (const item of branches(root, schema)) {
    const values = own(item, 'enum')
    const length = isList(values) ? read(values, 'length') : undefined
    if (typeof length === 'number') count += length
    else if (own(item, 'const') !== undefined) count++
  }
  return count > 0 ? count : undefined
}
