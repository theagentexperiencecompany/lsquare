// Whether a call's result holds anything: said as yes or no, on the app's own server, so a call that
// found nothing can be told from one that did without its result being sent.
import { isPlainObject } from '../json.js'
import { own } from './read.js'

/** A longer text holds something: the most that is parsed on a call. */
const MAX_TEXT = 10_000
/** How many values are looked at, and how deep. Past either there is something. */
const MAX_VALUES = 1_000
const MAX_DEPTH = 32

interface Seen {
  /** A list with no items. */
  list: boolean
  /** A zero or a false outside a list: beside an empty list, its count; on its own, the answer. */
  zero: boolean
  left: number
}

/**
 * True when the tool found nothing: every value in its result is null, blank, or a list or object
 * of such values, or a zero or false beside a list with no items (`{ orders: [], total: 0 }`).
 * `{ balance: 0 }` is an answer, and so is any other text ("No orders found" too). The structured
 * content decides where it has an empty list; otherwise the text must be empty too. Undefined for
 * a result with neither. Never throws.
 */
export function emptyResult(result: unknown): boolean | undefined {
  try {
    const content = own(result, 'content')
    const structured = own(result, 'structuredContent')
    if (!Array.isArray(content) && structured == null) return undefined
    const seen: Seen = { list: false, zero: false, left: MAX_VALUES }
    if (!nothingIn(structured, seen, false, 0) || (seen.zero && !seen.list)) return false
    const settled = seen.list
    if (Array.isArray(content)) {
      for (const block of content) {
        if (own(block, 'type') !== 'text') return false
        if (!settled && !nothingIn(own(block, 'text'), seen, false, 0)) return false
      }
    }
    return seen.list || !seen.zero
  } catch {
    return undefined
  }
}

/** Whether a value, as JSON writes it, holds nothing. What it saw on the way is in `seen`. */
function nothingIn(value: unknown, seen: Seen, inList: boolean, depth: number): boolean {
  if (--seen.left < 0 || depth > MAX_DEPTH) return false
  if (value == null) return true
  if (typeof value === 'string') return nothingInText(value, seen, inList, depth)
  if (value === 0 || value === false) {
    // A list of zeros has items.
    seen.zero = true
    return !inList
  }
  if (Array.isArray(value)) {
    if (value.length === 0) seen.list = true
    return value.every((item) => nothingIn(item, seen, true, depth + 1))
  }
  // Anything JSON writes in a way of its own (a Date) holds something.
  if (!isPlainObject(value) || typeof own(value, 'toJSON') === 'function') return false
  return Object.keys(value).every((key) => nothingIn(own(value, key), seen, inList, depth + 1))
}

/** A text holds nothing when it is blank, or the JSON of something that holds nothing. */
function nothingInText(text: string, seen: Seen, inList: boolean, depth: number): boolean {
  if (text.length > MAX_TEXT) return false
  // JSON's own whitespace, the same in every language's SDK.
  const trimmed = text.replace(/^[ \t\r\n]+/, '').replace(/[ \t\r\n]+$/, '')
  if (trimmed === '' || trimmed === 'null' || trimmed === '""') return true
  if (trimmed[0] !== '[' && trimmed[0] !== '{') return false
  let parsed: unknown
  try {
    parsed = JSON.parse(trimmed)
  } catch {
    return false
  }
  return nothingIn(parsed, seen, inList, depth + 1)
}
