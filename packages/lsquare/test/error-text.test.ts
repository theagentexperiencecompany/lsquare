// What a failed call's text loses when its arguments aren't recorded: the shared cases in
// packages/contract/error-text.json, which every SDK passes, and what only JavaScript can be given.
import { readFileSync } from 'node:fs'
import { describe, expect, it } from 'vitest'
import { sentValues, withoutSent } from '../src/mcp/blanking.js'

interface Case {
  name: string
  arguments: unknown
  message: unknown
  text: unknown
}

/** Expands the compact forms packages/contract/cases/README.md describes. */
function expand(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(expand)
  if (typeof value !== 'object' || value === null) return value
  const object = value as Record<string, unknown>
  if ('$repeat' in object) return (object.$repeat as [string, number])[0].repeat((object.$repeat as [string, number])[1])
  if ('$concat' in object) return (object.$concat as unknown[]).map(expand).join('')
  if ('$range' in object) return Array.from({ length: object.$range as number }, (_, index) => index)
  return Object.fromEntries(Object.entries(object).map(([key, item]) => [key, expand(item)]))
}

const blanked = (args: unknown, message: string) => withoutSent(message, sentValues(args))

describe('packages/contract/error-text.json', () => {
  const cases = JSON.parse(readFileSync(new URL('../../contract/error-text.json', import.meta.url), 'utf8')) as Case[]
  it.each(cases.map((test) => [test.name, test] as const))('%s', (_, test) => {
    expect(blanked(expand(test.arguments), expand(test.message) as string)).toBe(expand(test.text) ?? undefined)
  })
})

describe('arguments no JSON gives', () => {
  it('records no text when they throw, or hold an object that is no JSON', () => {
    const throwing = Object.defineProperty({}, 'q', { enumerable: true, get: () => { throw new Error('no') } })
    for (const args of [throwing, { q: new Date() }, { q: new Map([['a', 'Acme']]) }]) expect(blanked(args, 'No Acme')).toBeUndefined()
  })

  it('takes out a bigint, and leaves what JSON has no value for', () => {
    expect(blanked({ id: 12345678901234567890n, a: undefined, b: Number.NaN, c: () => 1 }, 'id 12345678901234567890: NaN, undefined')).toBe('id [INPUT]: NaN, undefined')
  })

  it('stops at a list that holds itself', () => {
    const list: unknown[] = []
    list.push(list)
    expect(blanked(list, 'x')).toBeUndefined()
  })
})

it('takes a bounded time, whatever the text and the arguments', () => {
  const slowest: [unknown, string][] = [
    [{ q: 'a'.repeat(99_000) }, 'a'.repeat(8_000)],
    [{ q: `a${' '.repeat(99_000)}b` }, ' '.repeat(8_000)],
    [{ q: '\u{1f600}'.repeat(99_000) }, `${'\u{1f600}'.repeat(7_000)} text`],
    [{ q: Array.from({ length: 4_900 }, (_, index) => `v${index}`) }, 'v1 '.repeat(3_000)],
    [{ q: Array.from({ length: 99_000 }, (_, index) => String.fromCharCode(97 + ((index * 7919) % 26))).join('') }, 'the order could not be found '.repeat(280)],
  ]
  for (const [args, message] of slowest) {
    const started = performance.now()
    blanked(args, message)
    const took = performance.now() - started
    if (process.env.LSQUARE_TIMES) console.log(took.toFixed(1), 'ms')
    expect(took).toBeLessThan(2_000)
  }
})
