/**
 * The text of a `diagram:flow` block in the docs, which stays readable in the Markdown twins:
 *
 *   title: How a request is handled
 *   start: A request arrives
 *   step: Firewall | Checks this one request   (the part after | is a second, quieter line)
 *     exit: A rule matches -> 403              (a way out of the step above)
 *   end: Your program answers
 *   note: What else to know
 */
export interface FlowExit { when: string; then: string }
export interface FlowStep { text: string; detail: string; exits: FlowExit[] }
export interface Flow { title: string; start: string; steps: FlowStep[]; end: string; note: string }

export function parseFlow(source: string): Flow {
  const out: Flow = { title: '', start: '', steps: [], end: '', note: '' }
  for (const raw of source.split('\n')) {
    const line = raw.trim()
    if (!line) continue
    const field = /^(title|start|step|exit|end|note):\s+(.+)$/.exec(line)
    if (!field) throw new Error(`cannot read "${line}"`)
    const [, key, value] = field as unknown as [string, 'title' | 'start' | 'step' | 'exit' | 'end' | 'note', string]
    if (key === 'step') {
      const [text, ...detail] = value.split('|')
      out.steps.push({ text: text!.trim(), detail: detail.join('|').trim(), exits: [] })
    } else if (key === 'exit') {
      const step = out.steps.at(-1)
      const way = /^(.+?)\s+->\s+(.+)$/.exec(value)
      if (!step) throw new Error(`exit before any step: "${line}"`)
      if (!way) throw new Error(`an exit is "when -> then": "${line}"`)
      step.exits.push({ when: way[1]!, then: way[2]! })
    } else out[key] = value
  }
  if (out.steps.length === 0) throw new Error('a flow needs at least one step')
  return out
}
