import { describe, expect, it } from 'vitest'
import { cleanArgs, commandPatch, sameArgs } from './command'

const shC = ['sh', '-c', 'npm run migrate && npm start']

describe('commandPatch', () => {
  it.each([
    { name: 'untouched argv with spaces is not sent', stored: shC, edited: [...shC], want: undefined },
    { name: 'a blank row added and left empty is not a change', stored: shC, edited: [...shC, ''], want: undefined },
    { name: 'no command, nothing typed', stored: undefined, edited: [], want: undefined },
    { name: 'an edited argument keeps its spaces', stored: shC, edited: ['sh', '-c', 'npm start  --port 3000'], want: ['sh', '-c', 'npm start  --port 3000'] },
    { name: 'clearing every row clears the command', stored: shC, edited: [''], want: [] },
    { name: 'a new command', stored: [], edited: ['node', 'server.js'], want: ['node', 'server.js'] },
    { name: 'order matters', stored: ['a', 'b'], edited: ['b', 'a'], want: ['b', 'a'] },
  ])('$name', ({ stored, edited, want }) => {
    expect(commandPatch(stored, edited)).toEqual(want)
  })
})

describe('cleanArgs / sameArgs', () => {
  it('drops only empty rows, never trims or splits', () => {
    expect(cleanArgs(['', ' a b ', '', 'c'])).toEqual([' a b ', 'c'])
  })
  it('compares element-wise, undefined as empty', () => {
    expect(sameArgs(undefined, [])).toBe(true)
    expect(sameArgs(['a b'], ['a', 'b'])).toBe(false)
  })
})
