// WebSocket glue for GET /orgs/{org}/instances/{instance}/terminal (docs/API.md "Terminal").
// Binary frames carry terminal bytes both ways; text frames carry JSON control messages.
import { API_BASE, readCookie } from './api'
import { normalizeRole, type EnvKind, type Org, type ProjectRole, type Role } from './types'

const MOCK = import.meta.env.VITE_MOCK === '1'

/** Error codes the server sends in `{"type":"error"}`, plus two the client infers. */
export type TerminalErrorCode =
  | 'not_found'
  | 'forbidden'
  | 'node_offline'
  | 'session_limit'
  | 'unavailable'
  | 'no_shell'
  | 'invalid'
  | 'idle_timeout'
  | 'max_duration'
  | 'too_large'
  | 'output_overflow'
  | 'input_overflow'
  | 'internal'
  /** The socket never opened: signed out, blocked, or the panel is unreachable. */
  | 'handshake'
  /** The socket dropped without an exit or error message. */
  | 'disconnected'

const SERVER_CODES = new Set<string>([
  'not_found',
  'forbidden',
  'node_offline',
  'session_limit',
  'unavailable',
  'no_shell',
  'invalid',
  'idle_timeout',
  'max_duration',
  'too_large',
  'output_overflow',
  'input_overflow',
  'internal',
])

export type Control =
  | { type: 'ready'; shell: string }
  | { type: 'exit'; code: number }
  | { type: 'error'; code: TerminalErrorCode; message: string }

/** Parses a server text frame; unknown or malformed frames are ignored (null). */
export function parseControl(text: string): Control | null {
  let v: unknown
  try {
    v = JSON.parse(text)
  } catch {
    return null
  }
  if (!v || typeof v !== 'object') return null
  const o = v as Record<string, unknown>
  switch (o.type) {
    case 'ready':
      return { type: 'ready', shell: typeof o.shell === 'string' ? o.shell : '' }
    case 'exit':
      return typeof o.code === 'number' ? { type: 'exit', code: o.code } : null
    case 'error': {
      const code = typeof o.code === 'string' && SERVER_CODES.has(o.code) ? (o.code as TerminalErrorCode) : 'internal'
      return { type: 'error', code, message: typeof o.message === 'string' ? o.message : '' }
    }
  }
  return null
}

/** Who may open a terminal: owners, admin/eng when the org allows it, qa on previews only, never viewers. */
export function canUseTerminal(role: Role | ProjectRole, org: Pick<Org, 'terminal_for_members'> | undefined, envKind: EnvKind = 'production'): boolean {
  if (role === 'owner') return true
  if (!org?.terminal_for_members) return false
  if (role === 'admin') return true
  const norm = normalizeRole(role)
  if (norm === 'eng') return true
  if (norm === 'qa') return envKind === 'preview'
  return false
}

export type Shell = '' | 'sh' | 'bash' | 'ash'

export const clampCols = (n: number) => Math.min(500, Math.max(1, Math.round(n) || 80))
export const clampRows = (n: number) => Math.min(200, Math.max(1, Math.round(n) || 24))

export function terminalUrl(org: string, instance: string, o: { cols: number; rows: number; shell?: Shell }, loc: Pick<Location, 'protocol' | 'host'> = location): string {
  const q = new URLSearchParams({ cols: String(clampCols(o.cols)), rows: String(clampRows(o.rows)) })
  if (o.shell) q.set('shell', o.shell)
  const scheme = loc.protocol === 'https:' ? 'wss:' : 'ws:'
  return `${scheme}//${loc.host}${API_BASE}/orgs/${encodeURIComponent(org)}/instances/${encodeURIComponent(instance)}/terminal?${q}`
}

export function sandboxTerminalUrl(org: string, sandbox: string, o: { cols: number; rows: number; shell?: Shell }, loc: Pick<Location, 'protocol' | 'host'> = location): string {
  const q = new URLSearchParams({ cols: String(clampCols(o.cols)), rows: String(clampRows(o.rows)) })
  if (o.shell) q.set('shell', o.shell)
  const scheme = loc.protocol === 'https:' ? 'wss:' : 'ws:'
  return `${scheme}//${loc.host}${API_BASE}/orgs/${encodeURIComponent(org)}/sandboxes/${encodeURIComponent(sandbox)}/terminal?${q}`
}

/** WebSocket subprotocols carrying the CSRF double-submit token outside the request URL. */
export function terminalProtocols(csrf: string | undefined = readCookie('berth_csrf')): string[] {
  const protos = ['berth-terminal.v1']
  if (csrf && /^[A-Za-z0-9._~-]+$/.test(csrf)) protos.push(`berth-csrf.${csrf}`)
  return protos
}

export interface TerminalHandlers {
  onReady?: (shell: string) => void
  onOutput: (data: Uint8Array) => void
  onExit?: (code: number) => void
  /** The session ended with an error (only once, and never after onExit). */
  onError?: (code: TerminalErrorCode, message: string) => void
}

export interface TerminalSession {
  send(data: string): void
  resize(cols: number, rows: number): void
  close(): void
}

type WSCtor = new (url: string, protocols?: string | string[]) => WebSocket
let mockWS: Promise<WSCtor> | null = null
function socketCtor(): Promise<WSCtor> {
  if (MOCK) {
    mockWS ??= import('../mock/server').then((m) => m.MockWebSocket as unknown as WSCtor)
    return mockWS
  }
  return Promise.resolve(WebSocket)
}

const enc = new TextEncoder()
const MAX_FRAME = 16 << 10

export function openTerminal(org: string, instance: string, size: { cols: number; rows: number; shell?: Shell }, h: TerminalHandlers): TerminalSession {
  return openTerminalUrl(terminalUrl(org, instance, size), h)
}

export function openSandboxTerminal(org: string, sandbox: string, size: { cols: number; rows: number; shell?: Shell }, h: TerminalHandlers): TerminalSession {
  return openTerminalUrl(sandboxTerminalUrl(org, sandbox, size), h)
}

function openTerminalUrl(url: string, h: TerminalHandlers): TerminalSession {
  let ws: WebSocket | null = null
  let closed = false
  let opened = false
  let ended = false
  const end = (fn: () => void) => {
    if (ended) return
    ended = true
    fn()
  }
  void socketCtor().then((Ctor) => {
    if (closed) return
    const s = new Ctor(url, terminalProtocols())
    s.binaryType = 'arraybuffer'
    ws = s
    s.onopen = () => {
      opened = true
    }
    s.onmessage = (e: MessageEvent) => {
      if (typeof e.data === 'string') {
        const c = parseControl(e.data)
        if (!c) return
        if (c.type === 'ready') h.onReady?.(c.shell)
        else if (c.type === 'exit') end(() => h.onExit?.(c.code))
        else end(() => h.onError?.(c.code, c.message))
        return
      }
      if (e.data instanceof ArrayBuffer) h.onOutput(new Uint8Array(e.data))
    }
    s.onclose = () => {
      ws = null
      if (closed) return
      end(() => h.onError?.(opened ? 'disconnected' : 'handshake', ''))
    }
  })
  return {
    send(data) {
      if (ws?.readyState !== 1 || !data) return
      // The server takes at most 64 KiB per frame: split large pastes.
      const b = enc.encode(data)
      for (let i = 0; i < b.length; i += MAX_FRAME) ws.send(b.subarray(i, i + MAX_FRAME))
    },
    resize(cols, rows) {
      if (ws?.readyState === 1) ws.send(JSON.stringify({ type: 'resize', cols: clampCols(cols), rows: clampRows(rows) }))
    },
    close() {
      closed = true
      ws?.close(1000)
      ws = null
    },
  }
}
