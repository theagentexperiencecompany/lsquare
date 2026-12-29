// What an event may say of a tool's parameters. The wrapper and the core each have a copy of this
// in their bundle: it imports nothing and keeps no state.

/** The most parameters kept of a tool, and names kept of a call. */
export const MAX_PARAMETERS = 100
/** A name's longest, in characters: a longer one isn't one an agent is meant to write. */
const MAX_NAME = 128
/** MCP's hints on what a tool does. */
export const HINTS = ['readOnlyHint', 'destructiveHint', 'idempotentHint', 'openWorldHint'] as const
/** JSON Schema's types. */
const TYPES = ['string', 'number', 'integer', 'boolean', 'array', 'object', 'null']
/** A lone surrogate, which the ingestion refuses in a name. */
const LONE_SURROGATE = /\p{Surrogate}/u

/** A name the ingestion takes: not empty, without a NUL or a lone surrogate. */
export function isName(name: unknown): name is string {
  return typeof name === 'string' && name !== '' && !name.includes('\u0000') && !LONE_SURROGATE.test(name)
}

/** A parameter's: short too, so all of an event's fit it. */
export function isParameterName(name: unknown): name is string {
  return isName(name) && name.length <= 2 * MAX_NAME && [...name].length <= MAX_NAME
}

export function isTypeName(name: unknown): name is string {
  return typeof name === 'string' && TYPES.includes(name)
}
