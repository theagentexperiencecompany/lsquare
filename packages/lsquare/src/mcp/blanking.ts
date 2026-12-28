// Takes what a call was sent out of the text of its failure, for a tool whose arguments aren't
// recorded. The rule is the contract's (packages/contract/REDACTION.md, "A failed call's text"),
// the same in every SDK: packages/contract/error-text.json has the cases they all pass.
import { isPlainObject } from '../json.js'
import { silence } from './read.js'

const BLANK = '[INPUT]'
/** Characters of the text read, as code points. */
const MAX_MESSAGE = 8_000
/** A stretch of a value this long is taken out wherever it is: text is often quoted in part. */
const RUN = 12
/** A value shorter than this is taken out only where it stands as a word of its own. */
const ANYWHERE = 4
const SPACE = ' \t\r\n'
/** Values looked at in one call's arguments, lists and objects included. */
const MAX_VALUES = 5_000
/** Characters in all of them together. */
const MAX_CHARS = 100_000

/**
 * The text and numbers a call was sent, as they are now: the tool may change its arguments while
 * it runs. Undefined when they can't all be read, or are too many to look for: the text of the
 * call's failure is then left out, since what it quotes can't be told.
 */
export function sentValues(args: unknown): string[] | undefined {
  const sent: string[] = []
  const left: unknown[] = [args]
  let values = 0
  let chars = 0
  try {
    while (left.length > 0) {
      const value = left.pop()
      silence(value)
      if (++values > MAX_VALUES) return undefined
      if (typeof value === 'string' || typeof value === 'number' || typeof value === 'bigint') {
        if (typeof value === 'number' && !Number.isFinite(value)) continue
        const text = String(value)
        // At most two UTF-16 units to a character: a longer text isn't counted to know it is too long.
        if (text.length > 2 * MAX_CHARS || (chars += characters(text).length) > MAX_CHARS) return undefined
        sent.push(text)
      } else if (Array.isArray(value)) {
        if (value.length > MAX_VALUES) return undefined
        for (let index = 0; index < value.length; index++) left.push(value[index])
      } else if (typeof value === 'object' && value !== null) {
        // JSON gives no other object: what one of the app's holds can't be told.
        if (!isPlainObject(value)) return undefined
        const keys = Object.keys(value)
        if (keys.length > MAX_VALUES) return undefined
        for (const key of keys) left.push((value as Record<string, unknown>)[key])
      }
    }
  } catch {
    return undefined
  }
  return sent
}

/** `message` with `[INPUT]` for what it quotes of the values sent. Undefined when they aren't known. */
export function withoutSent(message: string, sent: readonly string[] | undefined): string | undefined {
  if (sent === undefined) return undefined
  // At most two UTF-16 units to a character.
  const start = characters(message.slice(0, 2 * MAX_MESSAGE))
  const cut = start.length > MAX_MESSAGE || message.length > 2 * MAX_MESSAGE
  const kept = start.slice(0, MAX_MESSAGE)
  const text = characters(kept)
  // Where the text was cut, the start of a value too short to tell can be left: it goes too.
  const end = cut ? text.length - (RUN - 1) : text.length
  const read = characters(fold(kept))
  const { runs, short } = quoted(read, sent)
  const covered = new Uint8Array(read.length)
  for (let at = 0; at < read.length; at++) {
    if (runs.size > 0 && at + RUN <= read.length && runs.has(read.slice(at, RUN))) covered.fill(1, at, at + RUN)
    for (let length = 1; length < RUN && at + length <= read.length; length++) {
      if (!short[length]?.has(read.slice(at, length))) continue
      if (length >= ANYWHERE || standsAlone(read, at, length)) covered.fill(1, at, at + length)
    }
  }

  let out = ''
  for (let at = 0; at < end; at++) {
    if (covered[at] === 0) out += text.slice(at, 1)
    else if (at === 0 || covered[at - 1] === 0) out += BLANK
  }
  return out
}

/** The stretches of the text that a value has too, and the values shorter than one, by length. */
function quoted(read: Characters, sent: readonly string[]): { runs: Set<string>; short: (Set<string> | undefined)[] } {
  const stretches = new Set<string>()
  for (let at = 0; at + RUN <= read.length; at++) stretches.add(read.slice(at, RUN))
  const runs = new Set<string>()
  const short: (Set<string> | undefined)[] = []
  for (const value of new Set(sent)) {
    for (const form of forms(value)) {
      const chars = characters(form)
      if (chars.length < RUN) {
        const same = (short[chars.length] ??= new Set())
        same.add(form)
        continue
      }
      for (let at = 0; at + RUN <= chars.length && runs.size < stretches.size; at++) {
        const run = chars.slice(at, RUN)
        if (stretches.has(run)) runs.add(run)
      }
    }
  }
  return { runs, short }
}

/** A text by its characters (code points), as every SDK counts them. */
interface Characters {
  length: number
  slice: (at: number, count: number) => string
}

function characters(text: string): Characters {
  if (!/[\ud800-\udbff][\udc00-\udfff]/.test(text)) return { length: text.length, slice: (at, count) => text.slice(at, at + count) }
  const list = Array.from(text)
  return { length: list.length, slice: (at, count) => list.slice(at, at + count).join('') }
}

/**
 * How a text can quote a value: as it is, as JSON writes it inside a string, and in a URL. Each of
 * the last two as JavaScript writes it, and as Python's or Go's libraries do, whose errors a tool
 * passes on.
 */
function forms(value: string): Set<string> {
  // By hand: a regex anchored at the end would search a long run of spaces from each of them.
  let from = 0
  let to = value.length
  while (from < to && SPACE.includes(value[from]!)) from++
  while (to > from && SPACE.includes(value[to - 1]!)) to--
  const text = value.slice(from, to)
  const out = new Set<string>()
  if (text === '') return out
  // `=` or `*` says nothing of anyone, and is all over an error's text.
  if (!/[A-Za-z0-9\u0080-\uffff]/.test(text) && text.length < ANYWHERE) return out
  out.add(fold(text))
  const json = JSON.stringify(text).slice(1, -1)
  out.add(fold(json))
  out.add(fold(json.replace(/[\u007f-\uffff]/g, escaped)))
  out.add(fold(json.replace(/[&<>\u2028\u2029]/g, escaped)))
  try {
    const encoded = encodeURIComponent(text)
    for (const url of [encoded, encoded.replace(/[!'()*]/g, (sign) => `%${sign.charCodeAt(0).toString(16)}`)]) {
      out.add(fold(url))
      out.add(fold(url.replaceAll('%20', '+')))
    }
  } catch {
    // Half a character, which no URL can hold.
  }
  return out
}

/** One UTF-16 unit as JSON can escape it. */
function escaped(unit: string): string {
  return `\\u${unit.charCodeAt(0).toString(16).padStart(4, '0')}`
}

/** Whether what is at `at` isn't part of a longer word: `42` in `id 42`, not in `1428`. */
function standsAlone(read: Characters, at: number, length: number): boolean {
  const word = (index: number) => index >= 0 && index < read.length && /^[A-Za-z0-9_]$/.test(read.slice(index, 1))
  return !(word(at) && word(at - 1)) && !(word(at + length - 1) && word(at + length))
}

/** ASCII letters in lower case, and nothing else changed: every language does that alike. */
function fold(text: string): string {
  return text.replace(/[A-Z]+/g, (letters) => letters.toLowerCase())
}
