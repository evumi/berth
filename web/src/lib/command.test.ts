import { describe, expect, it } from 'vitest'
import { argvPreview, cleanArgs, commandPatch, sameArgs, shellQuote } from './command'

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

describe('argv preview', () => {
  it('quotes only what a shell would split or expand', () => {
    expect(shellQuote('npm')).toBe('npm')
    expect(shellQuote('--port=3000')).toBe('--port=3000')
    expect(shellQuote('npm run migrate && npm start')).toBe(`'npm run migrate && npm start'`)
    expect(shellQuote(`it's`)).toBe(`'it'\\''s'`)
    expect(shellQuote('$HOME')).toBe(`'$HOME'`)
  })
  it('one part per argument, empty rows dropped', () => {
    expect(argvPreview([...shC, '', '--verbose'])).toEqual([
      { text: 'sh', kind: 'program' },
      { text: ' ', kind: 'space' },
      { text: '-c', kind: 'flag' },
      { text: ' ', kind: 'space' },
      { text: `'npm run migrate && npm start'`, kind: 'quoted' },
      { text: ' ', kind: 'space' },
      { text: '--verbose', kind: 'flag' },
    ])
    expect(argvPreview([''])).toEqual([])
  })
})
