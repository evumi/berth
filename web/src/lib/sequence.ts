/**
 * The text of a `diagram:sequence` block in the docs, which stays readable in the Markdown twins:
 *
 *   title: From push to live
 *   actors: You | GitHub | Berth
 *   You -> GitHub: Push code       (solid: a request)
 *   Berth --> GitHub: Live         (dashed: an answer)
 *   GitHub -> GitHub: Run tests    (a step of its own)
 *   note: What happens otherwise
 */
export interface SequenceStep { kind: 'step'; number: number; from: number; to: number; dashed: boolean; text: string }
export interface SequenceNote { kind: 'note'; text: string }
export interface Sequence { title: string; actors: string[]; rows: (SequenceStep | SequenceNote)[] }

export function parseSequence(source: string): Sequence {
  const out: Sequence = { title: '', actors: [], rows: [] }
  let number = 0
  for (const raw of source.split('\n')) {
    const line = raw.trim()
    if (!line) continue
    const step = /^(.+?)\s+(-->|->)\s+(.+?):\s+(.+)$/.exec(line)
    if (step) {
      const from = out.actors.indexOf(step[1]!)
      const to = out.actors.indexOf(step[3]!)
      if (from < 0 || to < 0) throw new Error(`unknown actor in "${line}"`)
      out.rows.push({ kind: 'step', number: ++number, from, to, dashed: step[2] === '-->', text: step[4]! })
      continue
    }
    const field = /^(title|actors|note):\s+(.+)$/.exec(line)
    if (!field) throw new Error(`cannot read "${line}"`)
    if (field[1] === 'title') out.title = field[2]!
    else if (field[1] === 'actors') out.actors = field[2]!.split('|').map((a) => a.trim())
    else out.rows.push({ kind: 'note', text: field[2]! })
  }
  return out
}
