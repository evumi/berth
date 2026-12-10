import { describe, expect, it } from 'vitest'
import fixture from './commands.fixture.json'
import {
  CMD_SCRIPT, DEPLOY_CMD, ENTRIES, GATE_CALLS, cellTone, cmdReducer, cmdTimeline, currentCell, endChips, endTimeline, excerpt, filterCells,
  gateHops, gateOutcome, gatesFinal, gatesReducer, gatesTimeline, heroFinal, heroFresh, heroReducer, heroTimeline, llmsPath, llmsTimeline,
  mapCells, mapColumns, mcpClients, mcpToolLabel, parseCommands, pipelineSegments, stepPipeline, stepTick, stepsFinal, stepsReducer,
  stepsTimeline, visibleTools, END_COMMANDS, RELEASE_VERSION, buildEndCommands, SANDBOX_COMMANDS, SANDBOX_MODES, SANDBOX_PROBES, sandboxFinal, sandboxReducer, sandboxTimeline,
  CLOUD_COMPUTE_COMMANDS, CLOUD_COMPUTE_MODES, CLOUD_TRACKS, cloudComputeFinal, cloudComputeReducer, cloudComputeTimeline,
  type GatesEvent, type HeroEvent, type StepEvent,
} from './logic'

// Timers fire by delay, so a timeline need not be listed in order; it must not schedule into the past.
function sorted<T extends { at: number }>(list: T[]) {
  return list.every((x) => x.at >= 0)
}

describe('hero timeline', () => {
  const len = DEPLOY_CMD.length
  const run = (events: { at: number; e: HeroEvent }[], from = heroFresh()) =>
    [...events].sort((a, b) => a.at - b.at).reduce((s, x) => heroReducer(s, x.e), from)

  it('is ordered and ends idle after all three entries', () => {
    const tl = heroTimeline(ENTRIES, len, { all: true })
    expect(sorted(tl)).toBe(true)
    expect(tl.at(-1)!.e).toEqual({ k: 'idle' })
    const end = run(tl)
    expect(end).toEqual({ ...heroFinal(), depId: 'dep_8f4', audit: ['web', 'cli', 'mcp'], typed: len })
  })
  it('types the command only for the CLI', () => {
    const typing = (k: 'web' | 'cli' | 'mcp') => heroTimeline([k], len).filter((x) => x.e.k === 'type').length
    expect(typing('cli')).toBe(len)
    expect(typing('web')).toBe(0)
    expect(typing('mcp')).toBe(0)
  })
  it('shows the tool call only after the agent starts', () => {
    const tl = heroTimeline(['mcp'], len)
    const start = run(tl.filter((x) => x.e.k === 'start'))
    expect(start.mcpCall).toBe(false)
    expect(run(tl).mcpCall).toBe(true)
  })
  it('playing one entry redoes only its audit row', () => {
    const end = run(heroTimeline(['cli'], len, { all: false }), heroFinal())
    expect(end.audit).toEqual(['web', 'mcp', 'cli'])
  })
  it('delays everything by the lead-in', () => {
    const a = heroTimeline(ENTRIES, len, { delay: 900 })
    expect(a[0]!.at).toBe(900)
  })
  it('turns scope and role green before the pipeline fills', () => {
    const tl = heroTimeline(['web'], len)
    const at = (pred: (e: HeroEvent) => boolean) => tl.find((x) => pred(x.e))!.at
    expect(at((e) => e.k === 'scope')).toBeLessThan(at((e) => e.k === 'role'))
    expect(at((e) => e.k === 'role')).toBeLessThan(at((e) => e.k === 'phase' && e.phase === 'build'))
    expect(at((e) => e.k === 'seg' && e.n === 1)).toBeLessThan(at((e) => e.k === 'live'))
  })
  it('pipeline segments: done are full, the running one is half', () => {
    expect(pipelineSegments(2, true).map((x) => x.scale)).toEqual([1, 1, 0.5, 0])
    expect(pipelineSegments(4, false).map((x) => x.scale)).toEqual([1, 1, 1, 1])
    expect(pipelineSegments(0, false).map((x) => x.lit)).toEqual([false, false, false, false])
  })
})

describe('steps timeline', () => {
  const lengths = [28, 48, DEPLOY_CMD.length, 30]
  const play = (events: { at: number; e: StepEvent }[]) => [...events].sort((a, b) => a.at - b.at).reduce((s, x) => stepsReducer(s, x.e), stepsFinal(1))
  it('plays the four steps in turn and finishes on the last', () => {
    const tl = stepsTimeline(lengths)
    expect(sorted(tl)).toBe(true)
    expect(tl.filter((x) => x.e.k === 'begin').map((x) => (x.e as { step: number }).step)).toEqual([1, 2, 3, 4])
    expect(play(tl)).toMatchObject({ step: 4, phase: 2, tick: 3 })
  })
  it('a single step starts immediately', () => {
    expect(stepsTimeline(lengths, 2)[0]).toEqual({ at: 0, e: { k: 'begin', step: 2 } })
  })
  it('visual ticks and tool batches', () => {
    expect(stepTick({ step: 4, typed: 3, phase: 0, tick: 0 })).toBe(0)
    expect(stepTick({ step: 4, typed: 3, phase: 1, tick: 2 })).toBe(2)
    expect(stepTick(stepsFinal())).toBe(3)
    expect([0, 1, 2, 3].map((t) => visibleTools(t).length)).toEqual([0, 3, 6, 6])
    expect(stepPipeline(2, false)).toEqual({ done: 3, running: true })
    expect(stepPipeline(3, true)).toEqual({ done: 4, running: false })
  })
})

describe('llms timeline', () => {
  it('types .md, switches to markdown, then types /llms.txt and shows the index', () => {
    const tl = llmsTimeline('/docs/x')
    expect(sorted(tl)).toBe(true)
    const paths = tl.map((x) => x.e.patch.path).filter((p): p is string => p !== undefined)
    expect(paths).toContain('/docs/x.md')
    expect(paths.at(-1)).toBe('/llms.txt')
    const views = tl.map((x) => x.e.patch.view).filter(Boolean)
    expect(views).toEqual(['page', 'md', 'llms'])
  })
  it('paths per view', () => {
    expect(llmsPath('page', '/docs/x')).toBe('/docs/x')
    expect(llmsPath('md', '/docs/x')).toBe('/docs/x.md')
    expect(llmsPath('llms')).toBe('/llms.txt')
  })
  it('excerpt takes the first lines and rejects an HTML shell', () => {
    expect(excerpt('a\nb\nc\nd', 2)).toBe('a\nb')
    expect(excerpt('<!doctype html><html></html>', 5)).toBeNull()
    expect(excerpt('  \n', 5)).toBeNull()
  })
})

describe('gates', () => {
  it('hops and outcome per call', () => {
    const out = GATE_CALLS.map((c) => gateOutcome(c, false))
    expect(out.map((o) => o.kind)).toEqual(['pass', 'pass', 'blocked', 'blocked', 'blocked', 'skipped'])
    expect(GATE_CALLS.map(gateHops)).toEqual([4, 4, 1, 2, 3, 0])
    expect(out.map((o) => o.failAt)).toEqual([null, null, 0, 1, 2, null])
  })
  it('read-only mode never sends a call that changes state', () => {
    const out = GATE_CALLS.map((c) => gateOutcome(c, true))
    expect(out.map((o) => o.kind)).toEqual(['pass', 'skipped', 'skipped', 'skipped', 'blocked', 'skipped'])
    expect(out[1]!.verdict).toBe('readOnly')
    expect(out[5]!.verdict).toBe('notOnMcp')
  })
  it('the timeline reveals a row per second and ends in the final state', () => {
    const tl = gatesTimeline()
    expect(sorted(tl)).toBe(true)
    const end = [...tl].sort((a, b) => a.at - b.at).reduce((s, x: { e: GatesEvent }) => gatesReducer(s, x.e), gatesFinal())
    expect(end).toEqual(gatesFinal())
    const first = tl.filter((x) => x.e.k === 'shown').map((x) => x.at)
    expect(first).toEqual([300, 1300, 2300, 3300, 4300, 5300])
  })
  it('client lines use the panel address', () => {
    const c = mcpClients('https://p.test/mcp')
    expect(c.map((x) => x.id)).toEqual(['cc', 'cd', 'cu', 'vs', 'cx'])
    expect(c[0]!.code).toBe('claude mcp add --transport http berth https://p.test/mcp')
    expect(c[0]!.file).toBeNull()
    expect(c[4]!.code).toContain('url = "https://p.test/mcp"')
  })
})

describe('command map', () => {
  const data = parseCommands(fixture)!
  const cells = mapCells(data)

  it('parses the generated shape and rejects anything else', () => {
    expect(data.total).toBe(7)
    expect(data.groups.map((g) => g.name)).toEqual(['deployment', 'variable', 'logs'])
    expect(parseCommands(null)).toBeNull()
    expect(parseCommands('<!doctype html>')).toBeNull()
    expect(parseCommands({ groups: [] })).toBeNull()
    expect(parseCommands({ groups: [{ name: 'x', commands: [{ slug: 'a' }] }] })).toBeNull()
  })
  it('lays cells out one row per group, columns from 2', () => {
    expect(cells.find((c) => c.cmd.name === 'deployment create')).toMatchObject({ row: 1, col: 2 })
    expect(cells.find((c) => c.cmd.name === 'variable reveal')).toMatchObject({ row: 2, col: 3 })
    expect(mapColumns(data)).toBe(3)
  })
  it('filters by name, case-insensitively', () => {
    expect(filterCells(cells, '').length).toBe(7)
    expect(filterCells(cells, ' ROLLBACK ').map((c) => c.cmd.name)).toEqual(['deployment rollback'])
    expect(filterCells(cells, 'zzz')).toEqual([])
  })
  it('current command: the selected one, else the first match of a query', () => {
    expect(currentCell(cells, 'variable list', '')!.cmd.name).toBe('variable list')
    expect(currentCell(cells, '', 'reveal')!.cmd.name).toBe('variable reveal')
    expect(currentCell(cells, '', '')).toBeNull()
    expect(currentCell(cells, '', 'zzz')).toBeNull()
  })
  it('MCP tool label comes from the JSON, empty means not available', () => {
    const by = (n: string) => cells.find((c) => c.cmd.name === n)!.cmd
    expect(mcpToolLabel(by('deployment create').mcpTool, 'n/a')).toBe('berth_deploy')
    expect(mcpToolLabel(by('logs').mcpTool, 'n/a')).toBe('berth_logs')
    expect(mcpToolLabel(by('variable reveal').mcpTool, 'n/a')).toBe('n/a')
  })
  it('cell tones: read-only light, state-changing dark, unmatched off, current accent', () => {
    const c = (n: string) => cells.find((x) => x.cmd.name === n)!
    expect(cellTone(c('variable list'), true, false)).toBe('read')
    expect(cellTone(c('deployment create'), true, false)).toBe('write')
    expect(cellTone(c('deployment create'), false, false)).toBe('off')
    expect(cellTone(c('deployment create'), false, true)).toBe('current')
  })
  it('the demo types three queries and picks after each', () => {
    const tl = cmdTimeline()
    expect(sorted(tl)).toBe(true)
    expect(tl.filter((x) => 'pick' in x.e).map((x) => (x.e as { pick: string }).pick)).toEqual(CMD_SCRIPT.map((s) => s.pick))
    const end = [...tl].sort((a, b) => a.at - b.at).reduce((s, x) => cmdReducer(s, x.e), { cq: '', sel: '', flip: false })
    expect(end).toMatchObject({ cq: 'scale', sel: 'service scale-now' })
  })
})

describe('closing', () => {
  it('retypes the command per system and lights the words in order', () => {
    for (const os of ['mac', 'linux', 'win'] as const) {
      const tl = endTimeline(os)
      expect(sorted(tl)).toBe(true)
      expect(tl.filter((x) => x.e.patch.typed !== undefined && x.e.patch.typed > 0).length).toBe(END_COMMANDS[os].length)
      expect(tl.map((x) => x.e.patch.stage).filter((s) => s !== undefined)).toEqual([0, 1, 2, 3])
    }
    expect(END_COMMANDS.linux).toContain(RELEASE_VERSION)
    expect(buildEndCommands('v0.3.3').linux).toBe('curl -fSLo berth https://releases.evumi.dev/berth/v0.3.3/berth-linux-amd64')
    expect(buildEndCommands('v0.3.3').win).toBe('curl.exe -fSLo berth.exe https://releases.evumi.dev/berth/v0.3.3/berth-windows-amd64.exe')
    expect(buildEndCommands('').linux).toContain('vX.Y.Z')
  })
  it('follow-up chips appear one by one', () => {
    expect([0, 1, 2, 3].map((s) => endChips(s).length)).toEqual([0, 0, 1, 2])
  })
})

describe('isolated sandboxes', () => {
  it('plays all three modes in sorted order and lands on each mode final state', () => {
    const all = sandboxTimeline()
    expect(sorted(all)).toBe(true)
    for (const mode of SANDBOX_MODES) {
      const tl = sandboxTimeline([mode])
      expect(sorted(tl)).toBe(true)
      const end = tl.reduce((s, x) => sandboxReducer(s, x.e), sandboxFinal('isolated'))
      expect(end).toEqual(sandboxFinal(mode))
      expect(end.typed).toBe(SANDBOX_COMMANDS[mode].length)
      expect(end.redacted).toBe(true)
      expect(end.pos).toEqual(SANDBOX_PROBES[mode].map((p) => p.stop))
    }
  })
})

describe('cloud compute timeline', () => {
  it('types, glides across cost tiers / VM lifecycle, and settles cleanly for every mode', () => {
    for (const mode of CLOUD_COMPUTE_MODES) {
      const tl = cloudComputeTimeline([mode])
      expect(sorted(tl)).toBe(true)
      const end = tl.reduce((s, x) => cloudComputeReducer(s, x.e), cloudComputeFinal('runner'))
      expect(end).toEqual(cloudComputeFinal(mode))
      expect(end.typed).toBe(CLOUD_COMPUTE_COMMANDS[mode].length)
      expect(end.pos).toEqual(CLOUD_TRACKS[mode].map((r) => r.stop))
      expect(end.done.every(Boolean)).toBe(true)
    }
  })
})
