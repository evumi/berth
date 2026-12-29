import { readFileSync, readdirSync } from 'node:fs'
import { join } from 'node:path'
import { describe, expect, it } from 'vitest'
import { parseSequence } from './sequence'

describe('parseSequence', () => {
  it('reads actors, requests, answers, own steps and notes', () => {
    const s = parseSequence('title: T\nactors: You | GitHub\nYou -> GitHub: Push: now\n\nGitHub -> GitHub: Test\nGitHub --> You: Done\nnote: Or not')
    expect(s).toEqual({
      title: 'T',
      actors: ['You', 'GitHub'],
      rows: [
        { kind: 'step', number: 1, from: 0, to: 1, dashed: false, text: 'Push: now' },
        { kind: 'step', number: 2, from: 1, to: 1, dashed: false, text: 'Test' },
        { kind: 'step', number: 3, from: 1, to: 0, dashed: true, text: 'Done' },
        { kind: 'note', text: 'Or not' },
      ],
    })
  })

  it('refuses a misspelled actor', () => {
    expect(() => parseSequence('actors: A | B\nA -> C: x')).toThrow('unknown actor')
  })

  it('reads every diagram in the docs', () => {
    const root = join(__dirname, '../../../docsgen/content')
    let found = 0
    for (const f of readdirSync(root, { recursive: true, encoding: 'utf8' }).filter((n) => n.endsWith('.md'))) {
      for (const m of readFileSync(join(root, f), 'utf8').matchAll(/```diagram:sequence\n([\s\S]*?)```/g)) {
        expect(parseSequence(m[1]!).title, f).not.toBe('')
        found++
      }
    }
    expect(found).toBeGreaterThan(0)
  })
})
