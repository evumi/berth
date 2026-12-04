// WebSocket client for GET /api/v1/orgs/{org}/sandboxes/{sandbox}/exec/ws.
// Text frames carry JSON commands and streaming stdout/stderr/exit/error events.
import { API_BASE, readCookie } from './api'

const MOCK = import.meta.env.VITE_MOCK === '1'

export interface SandboxExecCommand {
  cmd?: string
  argv?: string[]
  cwd?: string
  env?: Record<string, string>
  timeout_ms?: number
}

export type SandboxExecFrame =
  | { type: 'stdout'; data: string }
  | { type: 'stderr'; data: string }
  | {
      type: 'exit'
      exit_code: number
      duration_ms: number
      timed_out: boolean
      truncated: boolean
      error_code: string
      error_message: string
    }
  | { type: 'error'; code: string; message: string }

/** Parses one JSON server frame from /exec/ws; returns null for unknown or malformed payloads. */
export function parseSandboxExecFrame(text: string): SandboxExecFrame | null {
  let raw: unknown
  try {
    raw = JSON.parse(text)
  } catch {
    return null
  }
  if (!raw || typeof raw !== 'object') return null
  const o = raw as Record<string, unknown>
  switch (o.type) {
    case 'stdout':
    case 'stderr':
      return { type: o.type, data: typeof o.data === 'string' ? o.data : '' }
    case 'exit':
      return {
        type: 'exit',
        exit_code: typeof o.exit_code === 'number' ? o.exit_code : 0,
        duration_ms: typeof o.duration_ms === 'number' ? o.duration_ms : 0,
        timed_out: Boolean(o.timed_out),
        truncated: Boolean(o.truncated),
        error_code: typeof o.error_code === 'string' ? o.error_code : '',
        error_message: typeof o.error_message === 'string' ? o.error_message : '',
      }
    case 'error':
      return {
        type: 'error',
        code: typeof o.code === 'string' ? o.code : 'internal',
        message: typeof o.message === 'string' ? o.message : '',
      }
  }
  return null
}

export function sandboxExecWsUrl(
  org: string,
  sandbox: string,
  loc: Pick<Location, 'protocol' | 'host'> = location,
): string {
  const scheme = loc.protocol === 'https:' ? 'wss:' : 'ws:'
  return `${scheme}//${loc.host}${API_BASE}/orgs/${encodeURIComponent(org)}/sandboxes/${encodeURIComponent(sandbox)}/exec/ws`
}

/** Subprotocols carrying the CSRF double-submit token outside the URL query string. */
export function sandboxExecProtocols(
  subprotocol = 'berth-sandbox.v1',
  csrf: string | undefined = readCookie('berth_csrf'),
): string[] {
  const protos: string[] = []
  if (subprotocol) protos.push(subprotocol)
  if (csrf && /^[A-Za-z0-9._~-]+$/.test(csrf)) protos.push(`berth-csrf.${csrf}`)
  return protos
}

export interface SandboxExecSocketHandlers {
  onOpen?: () => void
  onFrame: (frame: SandboxExecFrame) => void
  onError?: (err: unknown) => void
  onClose?: (info: { opened: boolean; code: number }) => void
}

export interface SandboxExecSocket {
  exec(cmd: SandboxExecCommand): boolean
  cancel(): boolean
  close(): void
}

type WSCtor = new (url: string, protocols?: string | string[]) => WebSocket
let mockCtor: Promise<WSCtor> | null = null

function socketCtor(): Promise<WSCtor> {
  if (MOCK) {
    mockCtor ??= import('../mock/sandboxes').then((m) => m.MockSandboxExecWebSocket as unknown as WSCtor)
    return mockCtor
  }
  return Promise.resolve(WebSocket)
}

const SANDBOX_SUBPROTOCOL = 'berth-sandbox.v1'

export function openSandboxExecSocket(
  org: string,
  sandbox: string,
  h: SandboxExecSocketHandlers,
): SandboxExecSocket {
  let ws: WebSocket | null = null
  let closed = false
  let opened = false

  const fail = (err: unknown) => {
    if (closed) return
    closed = true
    ws = null
    h.onError?.(err)
    h.onClose?.({ opened, code: 1006 })
  }

  const connect = (Ctor: WSCtor) => {
    if (closed) return
    const protos = sandboxExecProtocols(SANDBOX_SUBPROTOCOL)
    let s: WebSocket
    try {
      s = new Ctor(sandboxExecWsUrl(org, sandbox), protos)
    } catch (err) {
      fail(err)
      return
    }
    ws = s
    s.onopen = () => {
      if (closed || ws !== s) {
        s.close(1000)
        return
      }
      opened = true
      h.onOpen?.()
    }
    s.onmessage = (ev: MessageEvent) => {
      if (closed || ws !== s || typeof ev.data !== 'string') return
      const frame = parseSandboxExecFrame(ev.data)
      if (frame) h.onFrame(frame)
    }
    s.onerror = (ev: Event) => {
      if (closed || ws !== s) return
      h.onError?.(ev)
    }
    s.onclose = (ev: CloseEvent) => {
      if (ws === s) ws = null
      if (closed) return
      h.onClose?.({ opened, code: ev.code })
    }
  }

  void socketCtor().then(connect, fail)

  return {
    exec(cmd) {
      if (ws?.readyState !== 1) return false
      try {
        ws.send(JSON.stringify({ type: 'exec', ...cmd }))
        return true
      } catch {
        return false
      }
    },
    cancel() {
      if (ws?.readyState !== 1) return false
      try {
        ws.send(JSON.stringify({ type: 'cancel' }))
        return true
      } catch {
        return false
      }
    },
    close() {
      closed = true
      try {
        ws?.close(1000)
      } catch {
        // ignore close errors on already-closed sockets
      }
      ws = null
    },
  }
}
