// Pure logic of the landing page: demo timelines as data, gate outcomes, command filtering. The
// components only play these lists with timers, so the pacing can be tested without a DOM.

export type TimelineEvent<E> = { at: number; e: E }

export const DEPLOY_CMD = 'berth deploy --service svc_web --env env_prod --ref 0123abc --wait'
export const INSTALL_CMD = 'brew install evumi/berth/cli'
export const DOCS_PATH = '/docs/commands/deployment-create'
export const LLMS_PATH = '/llms.txt'

// ---------------------------------------------------------------------------------------------
// Hero: the same deployment started from the console, the CLI and an agent

export type EntryKey = 'web' | 'cli' | 'mcp'
export const ENTRIES: EntryKey[] = ['web', 'cli', 'mcp']
export const ENTRY_META: Record<EntryKey, { dep: string; time: string }> = {
  web: { dep: 'dep_8f2', time: '14:02' },
  cli: { dep: 'dep_8f3', time: '14:09' },
  mcp: { dep: 'dep_8f4', time: '14:15' },
}

export type HeroPhase = 'input' | 'send' | 'check' | 'build' | 'live' | 'idle'
export interface HeroState {
  active: EntryKey | null
  phase: HeroPhase
  typed: number
  mcpCall: boolean
  seg: number
  inst: number
  depId: string
  scopeOk: boolean
  roleOk: boolean
  audit: EntryKey[]
}
export type HeroEvent =
  | { k: 'clear-audit'; keys?: EntryKey[] }
  | { k: 'start'; key: EntryKey; cmdLen: number }
  | { k: 'type'; n: number }
  | { k: 'mcp-call' }
  | { k: 'phase'; phase: HeroPhase }
  | { k: 'scope' }
  | { k: 'role' }
  | { k: 'seg'; n: number }
  | { k: 'inst'; n: number }
  | { k: 'live' }
  | { k: 'idle' }

/** What a visitor sees without motion: everything done. */
export function heroFinal(): HeroState {
  return { active: null, phase: 'idle', typed: DEPLOY_CMD.length, mcpCall: true, seg: 4, inst: 3, depId: ENTRY_META.mcp.dep, scopeOk: true, roleOk: true, audit: [...ENTRIES] }
}
/** Before the first entry acts: the request has not been sent. */
export function heroFresh(): HeroState {
  return { active: null, phase: 'input', typed: 0, mcpCall: false, seg: 0, inst: 0, depId: '', scopeOk: false, roleOk: false, audit: [] }
}

export function heroReducer(s: HeroState, e: HeroEvent): HeroState {
  switch (e.k) {
    case 'clear-audit':
      return { ...s, audit: e.keys ? s.audit.filter((k) => !e.keys!.includes(k)) : [] }
    case 'start':
      return { ...s, active: e.key, phase: 'input', typed: e.key === 'cli' ? 0 : e.cmdLen, mcpCall: e.key !== 'mcp', seg: 0, inst: 0, depId: ENTRY_META[e.key].dep, scopeOk: false, roleOk: false }
    case 'type':
      return { ...s, typed: e.n }
    case 'mcp-call':
      return { ...s, mcpCall: true }
    case 'phase':
      return { ...s, phase: e.phase }
    case 'scope':
      return { ...s, scopeOk: true }
    case 'role':
      return { ...s, roleOk: true }
    case 'seg':
      return { ...s, seg: e.n }
    case 'inst':
      return { ...s, inst: e.n }
    case 'live':
      return { ...s, seg: 4, phase: 'live', audit: s.active && !s.audit.includes(s.active) ? [...s.audit, s.active] : s.audit }
    case 'idle':
      return { ...s, active: null, phase: 'idle' }
  }
}

/** When the request is sent, relative to the start of one entry (ms). */
export function heroSendAt(key: EntryKey, cmdLen: number): number {
  if (key === 'cli') return 250 + cmdLen * 22 + 350
  return key === 'mcp' ? 1300 : 700
}
export const HERO_ENTRY_TAIL = 4300

export function heroEntryDuration(key: EntryKey, cmdLen: number): number {
  return heroSendAt(key, cmdLen) + HERO_ENTRY_TAIL
}

/** `list` entries in turn. `all`: the audit log starts empty; otherwise only that entry's row is redone. */
export function heroTimeline(list: EntryKey[], cmdLen = DEPLOY_CMD.length, opts: { delay?: number; all?: boolean } = {}): TimelineEvent<HeroEvent>[] {
  const out: TimelineEvent<HeroEvent>[] = []
  let base = opts.delay ?? 0
  out.push({ at: base, e: { k: 'clear-audit', keys: opts.all === false ? list : undefined } })
  for (const key of list) {
    const t = heroSendAt(key, cmdLen)
    const at = (ms: number, e: HeroEvent) => out.push({ at: base + ms, e })
    at(0, { k: 'start', key, cmdLen })
    if (key === 'cli') for (let n = 1; n <= cmdLen; n++) at(250 + n * 22, { k: 'type', n })
    if (key === 'mcp') at(500, { k: 'mcp-call' })
    at(t, { k: 'phase', phase: 'send' })
    at(t + 380, { k: 'phase', phase: 'check' })
    at(t + 560, { k: 'scope' })
    at(t + 740, { k: 'role' })
    at(t + 1100, { k: 'phase', phase: 'build' })
    at(t + 1550, { k: 'seg', n: 1 })
    at(t + 2000, { k: 'seg', n: 2 })
    at(t + 2150, { k: 'inst', n: 1 })
    at(t + 2350, { k: 'inst', n: 2 })
    at(t + 2550, { k: 'inst', n: 3 })
    at(t + 2750, { k: 'seg', n: 3 })
    at(t + 3200, { k: 'live' })
    base += t + HERO_ENTRY_TAIL
  }
  out.push({ at: base, e: { k: 'idle' } })
  return out
}

/** Segment fill for the four-step pipeline: done = fully filled segments, running = the next is half. */
export function pipelineSegments(done: number, running: boolean): { scale: number; lit: boolean }[] {
  return [0, 1, 2, 3].map((i) => {
    const cur = running && i === done
    return { scale: i < done ? 1 : cur ? 0.5 : 0, lit: i < done || cur }
  })
}

// ---------------------------------------------------------------------------------------------
// "Four commands" player

export type StepIndex = 1 | 2 | 3 | 4
export interface StepState {
  step: StepIndex
  typed: number
  /** 0 typing, 1 running, 2 done */
  phase: 0 | 1 | 2
  tick: number
}
export type StepEvent =
  | { k: 'begin'; step: StepIndex }
  | { k: 'type'; n: number }
  | { k: 'run'; tick: number }
  | { k: 'done' }

export function stepsFinal(step: StepIndex = 3): StepState {
  return { step, typed: 999, phase: 2, tick: 3 }
}

export function stepsReducer(s: StepState, e: StepEvent): StepState {
  switch (e.k) {
    case 'begin':
      return { step: e.step, typed: 0, phase: 0, tick: 0 }
    case 'type':
      return { ...s, typed: e.n }
    case 'run':
      return { ...s, phase: 1, tick: e.tick }
    case 'done':
      return { ...s, phase: 2, tick: 3 }
  }
}

/** `lengths[i]` is the length of step i+1's command. `only`: that step alone, no lead-in. */
export function stepsTimeline(lengths: number[], only?: StepIndex): TimelineEvent<StepEvent>[] {
  const list: StepIndex[] = only ? [only] : [1, 2, 3, 4]
  const out: TimelineEvent<StepEvent>[] = []
  let at = only ? 0 : 400
  for (const step of list) {
    const len = lengths[step - 1] ?? 0
    out.push({ at, e: { k: 'begin', step } })
    for (let n = 1; n <= len; n++) out.push({ at: at + 150 + n * 18, e: { k: 'type', n } })
    const ran = at + 150 + len * 18 + 250
    out.push({ at: ran, e: { k: 'run', tick: 1 } })
    out.push({ at: ran + 500, e: { k: 'run', tick: 2 } })
    out.push({ at: ran + 1000, e: { k: 'run', tick: 3 } })
    out.push({ at: ran + 1500, e: { k: 'done' } })
    at = ran + 1500 + 1300
  }
  return out
}

/** The visual tick of a step: 0..3, 3 once done. */
export function stepTick(s: StepState): number {
  return s.phase === 2 ? 3 : s.phase === 1 ? s.tick : 0
}

/** Step 3 pipeline: how many segments are done for a tick, and whether one is running. */
export function stepPipeline(tick: number, done: boolean): { done: number; running: boolean } {
  return { done: tick === 0 ? 0 : tick === 1 ? 1 : tick === 2 ? 3 : 4, running: !done && tick > 0 }
}

export const MCP_TOOLS = [
  { name: 'berth_context', writes: false },
  { name: 'berth_search', writes: false },
  { name: 'berth_read', writes: false },
  { name: 'berth_logs', writes: false },
  { name: 'berth_write', writes: true },
  { name: 'berth_deploy', writes: true },
]
/** Six tool chips arrive in two batches of three. */
export function visibleTools(tick: number): typeof MCP_TOOLS {
  return MCP_TOOLS.slice(0, tick >= 2 ? 6 : tick >= 1 ? 3 : 0)
}

// ---------------------------------------------------------------------------------------------
// llms.txt

export type LlmsView = 'page' | 'md' | 'llms'
export interface LlmsState {
  view: LlmsView
  /** The address line after the origin. */
  path: string
  caret: boolean
}
export type PatchEvent<S> = { patch: Partial<S> }

export function llmsPath(view: LlmsView, pagePath = DOCS_PATH): string {
  if (view === 'llms') return LLMS_PATH
  return view === 'md' ? pagePath + '.md' : pagePath
}

export function llmsFinal(pagePath = DOCS_PATH): LlmsState {
  return { view: 'md', path: llmsPath('md', pagePath), caret: false }
}

export function llmsTimeline(pagePath = DOCS_PATH): TimelineEvent<PatchEvent<LlmsState>>[] {
  const out: TimelineEvent<PatchEvent<LlmsState>>[] = []
  const put = (at: number, patch: Partial<LlmsState>) => out.push({ at, e: { patch } })
  put(0, { view: 'page', path: pagePath, caret: false })
  let at = 1100
  put(at, { caret: true })
  ;['.', '.m', '.md'].forEach((part, i) => put(at + 200 + i * 140, { path: pagePath + part }))
  at += 200 + 3 * 140 + 250
  put(at, { view: 'md', caret: false })
  at += 1900
  put(at, { path: '', caret: true })
  for (let i = 1; i <= LLMS_PATH.length; i++) put(at + 150 + i * 70, { path: LLMS_PATH.slice(0, i) })
  at += 150 + LLMS_PATH.length * 70 + 250
  put(at, { view: 'llms', caret: false })
  return out
}

/** First n lines of a fetched text, or null when the body is not plain text (an HTML shell). */
export function excerpt(body: string, lines: number): string | null {
  const text = body.replace(/\r\n/g, '\n').trim()
  if (!text || /^<(!doctype|html|\?xml)/i.test(text)) return null
  return text.split('\n').slice(0, lines).join('\n')
}

// ---------------------------------------------------------------------------------------------
// MCP gates

/** 1 passes the check, 0 fails it, 2 the call is never sent. */
export type GateResult = 0 | 1 | 2
export type VerdictKey = 'allowed' | 'allowedAsk' | 'ownerOnly' | 'needAdmin' | 'notFound' | 'notOnMcp'
export interface GateCall {
  cmd: string
  /** role, scopes, organization */
  gates: [GateResult, GateResult, GateResult]
  verdict: VerdictKey
  write: boolean
}
export const GATE_CALLS: GateCall[] = [
  { cmd: 'service list', gates: [1, 1, 1], verdict: 'allowed', write: false },
  { cmd: 'deployment create', gates: [1, 1, 1], verdict: 'allowedAsk', write: true },
  { cmd: 'deployment create --override-reason', gates: [0, 2, 2], verdict: 'ownerOnly', write: true },
  { cmd: 'node drain', gates: [1, 0, 2], verdict: 'needAdmin', write: true },
  { cmd: 'service get svc_other', gates: [1, 1, 0], verdict: 'notFound', write: false },
  { cmd: 'variable reveal', gates: [2, 2, 2], verdict: 'notOnMcp', write: false },
]

/** Gates the dot travels through: 0 when never sent, the failing gate's number, 4 (the API) when it passes. */
export function gateHops(row: GateCall): number {
  if (row.gates[0] === 2) return 0
  const fail = row.gates.indexOf(0)
  return fail >= 0 ? fail + 1 : 4
}

export type GateOutcome =
  | { kind: 'pass'; hops: 4; failAt: null; verdict: VerdictKey }
  | { kind: 'blocked'; hops: 1 | 2 | 3; failAt: 0 | 1 | 2; verdict: VerdictKey }
  | { kind: 'skipped'; hops: 0; failAt: null; verdict: VerdictKey | 'readOnly' }

/** Read-only mode: a call that changes state is never sent. */
export function gateOutcome(row: GateCall, readOnly: boolean): GateOutcome {
  if (readOnly && row.write) return { kind: 'skipped', hops: 0, failAt: null, verdict: 'readOnly' }
  const hops = gateHops(row)
  if (hops === 0) return { kind: 'skipped', hops: 0, failAt: null, verdict: row.verdict }
  if (hops === 4) return { kind: 'pass', hops: 4, failAt: null, verdict: row.verdict }
  return { kind: 'blocked', hops: hops as 1 | 2 | 3, failAt: (hops - 1) as 0 | 1 | 2, verdict: row.verdict }
}

export interface GatesState {
  shown: number
  pos: number[]
  done: boolean[]
}
export type GatesEvent = { k: 'shown'; n: number } | { k: 'pos'; i: number; n: number } | { k: 'done'; i: number } | { k: 'reset' }

export function gatesFinal(calls = GATE_CALLS): GatesState {
  return { shown: calls.length, pos: calls.map(gateHops), done: calls.map(() => true) }
}
export function gatesReducer(s: GatesState, e: GatesEvent): GatesState {
  const n = s.pos.length
  switch (e.k) {
    case 'reset':
      return { shown: 0, pos: Array(n).fill(0), done: Array(n).fill(false) }
    case 'shown':
      return { ...s, shown: e.n }
    case 'pos':
      return { ...s, pos: s.pos.map((p, i) => (i === e.i ? e.n : p)) }
    case 'done':
      return { ...s, done: s.done.map((d, i) => (i === e.i ? true : d)) }
  }
}
export function gatesTimeline(calls = GATE_CALLS): TimelineEvent<GatesEvent>[] {
  const out: TimelineEvent<GatesEvent>[] = [{ at: 0, e: { k: 'reset' } }]
  calls.forEach((row, i) => {
    const at = 300 + i * 1000
    const hops = gateHops(row)
    out.push({ at, e: { k: 'shown', n: i + 1 } })
    for (let h = 1; h <= hops; h++) out.push({ at: at + 200 + (h - 1) * 300, e: { k: 'pos', i, n: h } })
    out.push({ at: at + 250 + hops * 300, e: { k: 'done', i } })
  })
  return out
}

export interface McpClient {
  id: 'cc' | 'cd' | 'cu' | 'vs' | 'cx'
  label: string
  /** The file the line goes into; null for the terminal. */
  file: string | null
  code: string
}
export function mcpClients(url: string): McpClient[] {
  return [
    { id: 'cc', label: 'Claude Code', file: null, code: `claude mcp add --transport http berth ${url}` },
    { id: 'cd', label: 'Claude Desktop', file: 'claude_desktop_config.json', code: '{ "mcpServers": { "berth": { "command": "berth", "args": ["mcp"] } } }' },
    { id: 'cu', label: 'Cursor', file: '~/.cursor/mcp.json', code: `{ "mcpServers": { "berth": { "url": "${url}" } } }` },
    { id: 'vs', label: 'VS Code', file: '.vscode/mcp.json', code: `{ "servers": { "berth": { "type": "http", "url": "${url}" } } }` },
    { id: 'cx', label: 'Codex', file: '~/.codex/config.toml', code: `[mcp_servers.berth]\nurl = "${url}"` },
  ]
}

// ---------------------------------------------------------------------------------------------
// Command map (data comes from /docs/commands.json)

export interface CommandEntry {
  name: string
  slug: string
  use: string
  method: string
  path: string
  scope: string
  readOnly: boolean
  /** berth_read, berth_write, berth_deploy, berth_logs, or "" when the command is not offered over MCP. */
  mcpTool: string
}
export interface CommandGroup {
  name: string
  commands: CommandEntry[]
}
export interface CommandsData {
  total: number
  groups: CommandGroup[]
}

const str = (v: unknown): string => (typeof v === 'string' ? v : '')

/** Validates the generated file; null when it is not the expected shape (or is an HTML fallback page). */
export function parseCommands(raw: unknown): CommandsData | null {
  if (!raw || typeof raw !== 'object') return null
  const groupsRaw = (raw as { groups?: unknown }).groups
  if (!Array.isArray(groupsRaw)) return null
  const groups: CommandGroup[] = []
  for (const g of groupsRaw) {
    if (!g || typeof g !== 'object') return null
    const list = (g as { commands?: unknown }).commands
    if (!Array.isArray(list)) return null
    const commands: CommandEntry[] = []
    for (const c of list) {
      if (!c || typeof c !== 'object') return null
      const o = c as Record<string, unknown>
      if (typeof o.name !== 'string' || !o.name || typeof o.slug !== 'string') return null
      commands.push({ name: o.name, slug: o.slug, use: str(o.use), method: str(o.method), path: str(o.path), scope: str(o.scope), readOnly: o.readOnly === true, mcpTool: str(o.mcpTool) })
    }
    if (commands.length) groups.push({ name: str((g as { name?: unknown }).name), commands })
  }
  const count = groups.reduce((n, g) => n + g.commands.length, 0)
  if (!count) return null
  return { total: count, groups }
}

export interface MapCell {
  cmd: CommandEntry
  /** 1-based grid row (one per group) and column (2.. : column 1 holds the group name). */
  row: number
  col: number
}
export function mapCells(data: CommandsData): MapCell[] {
  return data.groups.flatMap((g, row) => g.commands.map((cmd, col) => ({ cmd, row: row + 1, col: col + 2 })))
}
/** Cells in the widest group. */
export function mapColumns(data: CommandsData): number {
  return data.groups.reduce((n, g) => Math.max(n, g.commands.length), 0)
}

export function filterCells(cells: MapCell[], query: string): MapCell[] {
  const q = query.trim().toLowerCase()
  return q ? cells.filter((c) => c.cmd.name.toLowerCase().includes(q)) : cells
}

/** The command shown in the detail: the selected one, else the first match of a non-empty query. */
export function currentCell(cells: MapCell[], sel: string, query: string): MapCell | null {
  const picked = cells.find((c) => c.cmd.name === sel)
  if (picked) return picked
  return query.trim() ? (filterCells(cells, query)[0] ?? null) : null
}

export function mcpToolLabel(tool: string, none: string): string {
  return tool || none
}

export type CellTone = 'read' | 'write' | 'off' | 'current'
export function cellTone(cell: MapCell, matched: boolean, current: boolean): CellTone {
  if (current) return 'current'
  if (!matched) return 'off'
  return cell.cmd.readOnly ? 'read' : 'write'
}

/** Three queries the demo types, and the command it then lands on (the first match when absent). */
export const CMD_SCRIPT: { q: string; pick: string }[] = [
  { q: 'rollback', pick: 'deployment rollback' },
  { q: 'reveal', pick: 'variable reveal' },
  { q: 'scale', pick: 'service scale-now' },
]
export interface CmdState {
  cq: string
  sel: string
  /** Toggles on every pick so the detail panel replays its entrance. */
  flip: boolean
}
export type CmdEvent = { patch: Partial<CmdState> } | { pick: string }
export const cmdFinal = (): CmdState => ({ cq: 'scale', sel: 'service scale-now', flip: false })
export function cmdReducer(s: CmdState, e: CmdEvent): CmdState {
  if ('pick' in e) return { ...s, sel: e.pick, flip: !s.flip }
  return { ...s, ...e.patch }
}
export function cmdTimeline(): TimelineEvent<CmdEvent>[] {
  const out: TimelineEvent<CmdEvent>[] = []
  let at = 400
  for (const step of CMD_SCRIPT) {
    out.push({ at, e: { patch: { cq: '', sel: '' } } })
    for (let i = 1; i <= step.q.length; i++) out.push({ at: at + 200 + i * 80, e: { patch: { cq: step.q.slice(0, i) } } })
    const typedAt = at + 200 + step.q.length * 80
    out.push({ at: typedAt + 350, e: { pick: step.pick } })
    at = typedAt + 350 + 1500
  }
  return out
}

// ---------------------------------------------------------------------------------------------
// Closing: install per system

export type OsKey = 'mac' | 'linux' | 'win'
export const END_COMMANDS: Record<OsKey, string> = {
  mac: INSTALL_CMD,
  linux: 'curl -fSLo berth https://releases.evumi.dev/berth/vX.Y.Z/berth-linux-amd64',
  win: 'curl.exe -fSLo berth.exe https://releases.evumi.dev/berth/vX.Y.Z/berth-windows-amd64.exe',
}
export const END_NEXT = ['berth login', 'berth deploy --wait']

export interface EndState {
  os: OsKey
  typed: number
  /** 0 typing, 1..3 one more headline word turns ink each */
  stage: number
}
export const endFinal = (os: OsKey = 'mac'): EndState => ({ os, typed: 999, stage: 3 })
export function endTimeline(os: OsKey): TimelineEvent<PatchEvent<EndState>>[] {
  const len = END_COMMANDS[os].length
  const out: TimelineEvent<PatchEvent<EndState>>[] = [{ at: 0, e: { patch: { os, typed: 0, stage: 0 } } }]
  for (let n = 1; n <= len; n++) out.push({ at: 200 + n * 16, e: { patch: { typed: n } } })
  const at = 200 + len * 16
  out.push({ at: at + 250, e: { patch: { stage: 1 } } })
  out.push({ at: at + 750, e: { patch: { stage: 2 } } })
  out.push({ at: at + 1250, e: { patch: { stage: 3 } } })
  return out
}
/** Follow-up chips shown at a stage: the first at stage 2, both at stage 3. */
export function endChips(stage: number): string[] {
  return END_NEXT.slice(0, Math.max(0, stage - 1))
}
