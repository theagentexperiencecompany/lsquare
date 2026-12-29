// A list of tools, as a server gives it to agents: shaped and redacted like any text the app wrote.
import { isPlainObject, put, readFields } from './json.js'
import { idValue, type Notes, shapeField, shapeText } from './normalize.js'
import { HINTS, isName, isParameterName, isTypeName, MAX_PARAMETERS } from './parameters.js'
import { type Redactor, TEXT_FIELD } from './redact.js'
import { LIMITS, type Shaped, type ShapeState } from './shape.js'
import type { ToolDefinition, ToolParameter } from './types.js'

const TOOL_FIELDS = ['name', 'title', 'description', 'parameters', 'annotations'] as const
const PARAMETER_FIELDS = ['name', 'type', 'items', 'required', 'description', 'format', 'enumCount'] as const
const FORMAT = /^[A-Za-z0-9_-]{1,64}$/

type ShapedParameter = Omit<ToolParameter, 'description'> & { description?: Shaped }
export interface ShapedTool extends Pick<ToolDefinition, 'name' | 'annotations'> {
  title?: Shaped
  description?: Shaped
  parameters?: ShapedParameter[]
}

/** JSON Schema's type names, as an event joins them; undefined for anything else. */
function parameterType(value: unknown): string | undefined {
  return typeof value === 'string' && value.length <= 64 && value.split('|').every(isTypeName) ? value : undefined
}

/**
 * The tools' own fields, as the wrapper read them or `beforeSend` gave them back, and nothing else:
 * a value a schema holds (a default, an example, what an enum accepts) has no field to be in.
 */
export function shapeTools(value: unknown, state: ShapeState, notes: Notes): ShapedTool[] {
  if (!Array.isArray(value)) {
    notes.dropped.tools = 'wrong_type'
    return []
  }
  const tools: ShapedTool[] = []
  for (const item of value as unknown[]) {
    const given = isPlainObject(item) ? readFields(item, TOOL_FIELDS, true) : undefined
    const name = idValue(given?.name)
    if (!given || typeof name !== 'object' || !isName(name.value)) {
      notes.dropped.tools = given ? 'missing_name' : 'wrong_type'
      continue
    }
    const tool: ShapedTool = { name: name.value }
    const title = shapeOptional('tools.title', given.title, LIMITS.parameter, state, notes)
    if (title !== undefined) put(tool, 'title', title)
    const description = shapeOptional('tools.description', given.description, LIMITS.description, state, notes)
    if (description !== undefined) put(tool, 'description', description)
    if (Array.isArray(given.parameters)) put(tool, 'parameters', shapeParameters(given.parameters, state, notes))
    if (isPlainObject(given.annotations)) {
      const hints = readFields(given.annotations, HINTS, true)
      const annotations: NonNullable<ToolDefinition['annotations']> = {}
      for (const hint of HINTS) if (typeof hints[hint] === 'boolean') put(annotations, hint, hints[hint] as boolean)
      if (Object.keys(annotations).length > 0) put(tool, 'annotations', annotations)
    }
    tools.push(tool)
  }
  return tools
}

function shapeOptional(path: string, value: unknown, limit: number, state: ShapeState, notes: Notes): Shaped | undefined {
  return value == null ? undefined : shapeField(state, notes, path, () => shapeText(value, limit, state, notes, path))
}

function shapeParameters(value: unknown[], state: ShapeState, notes: Notes): ShapedParameter[] {
  if (value.length > MAX_PARAMETERS) notes.truncated.add('tools.parameters')
  const parameters: ShapedParameter[] = []
  for (const item of value.slice(0, MAX_PARAMETERS)) {
    const given = isPlainObject(item) ? readFields(item, PARAMETER_FIELDS, true) : undefined
    if (!given || !isParameterName(given.name)) {
      notes.dropped['tools.parameters'] = given ? 'missing_name' : 'wrong_type'
      continue
    }
    const parameter: ShapedParameter = { name: given.name }
    const type = parameterType(given.type)
    if (type !== undefined) put(parameter, 'type', type)
    const items = parameterType(given.items)
    if (items !== undefined) put(parameter, 'items', items)
    if (given.required === true) put(parameter, 'required', true)
    const description = shapeOptional('tools.parameters.description', given.description, LIMITS.parameter, state, notes)
    if (description !== undefined) put(parameter, 'description', description)
    if (typeof given.format === 'string' && FORMAT.test(given.format)) put(parameter, 'format', given.format)
    if (Number.isSafeInteger(given.enumCount) && (given.enumCount as number) >= 0) put(parameter, 'enumCount', given.enumCount as number)
    parameters.push(parameter)
  }
  return parameters
}

/**
 * Shaped tools to an event's, their texts redacted, and the parameters' names with them: some
 * servers build those for each customer. A tool's own name isn't, as on its calls.
 */
export function finishTools(tools: ShapedTool[], redactor: Redactor, all: boolean): ToolDefinition[] {
  const text = (value: Shaped) => redactor.finalize(value, { ...TEXT_FIELD, all }) as string
  return tools.map((tool) => {
    const out: ToolDefinition = { name: tool.name }
    if (tool.title !== undefined) put(out, 'title', text(tool.title))
    if (tool.description !== undefined) put(out, 'description', text(tool.description))
    if (tool.parameters !== undefined) {
      const parameters = tool.parameters.map(({ description, ...parameter }) => {
        const named: ToolParameter = { ...parameter, name: all ? redactor.text(parameter.name) : parameter.name }
        if (description !== undefined) put(named, 'description', text(description))
        return named
      })
      put(out, 'parameters', parameters)
    }
    if (tool.annotations !== undefined) put(out, 'annotations', { ...tool.annotations })
    return out
  })
}
