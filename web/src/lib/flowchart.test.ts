import { readFileSync, readdirSync } from 'node:fs'
import { join } from 'node:path'
import { describe, expect, it } from 'vitest'
import { parseFlow } from './flowchart'

describe('parseFlow', () => {
  it('reads the start, steps with their exits, the end and a note', () => {
    expect(parseFlow('title: T\nstart: A\nstep: Check | Quietly: more\n  exit: Bad: really -> 403\n\nstep: Next\nend: Done\nnote: Or not')).toEqual({
      title: 'T',
      start: 'A',
      steps: [
        { text: 'Check', detail: 'Quietly: more', exits: [{ when: 'Bad: really', then: '403' }] },
        { text: 'Next', detail: '', exits: [] },
      ],
      end: 'Done',
      note: 'Or not',
    })
  })

  it('refuses what it cannot draw', () => {
    expect(() => parseFlow('title: T\nexit: a -> b')).toThrow('before any step')
    expect(() => parseFlow('step: a\nexit: no arrow')).toThrow('when -> then')
    expect(() => parseFlow('stap: a')).toThrow('cannot read')
    expect(() => parseFlow('title: T')).toThrow('at least one step')
  })

  it('reads every diagram in the docs', () => {
    const root = join(__dirname, '../../../docsgen/content')
    let found = 0
    for (const f of readdirSync(root, { recursive: true, encoding: 'utf8' }).filter((n) => n.endsWith('.md'))) {
      for (const m of readFileSync(join(root, f), 'utf8').matchAll(/```diagram:flow\n([\s\S]*?)```/g)) {
        const flow = parseFlow(m[1]!)
        expect([flow.title, flow.start, flow.end], f).not.toContain('')
        found++
      }
    }
    expect(found).toBeGreaterThan(0)
  })
})
