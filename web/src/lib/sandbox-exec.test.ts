import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  openSandboxExecSocket,
  parseSandboxExecFrame,
  sandboxExecProtocols,
  sandboxExecWsUrl,
  type SandboxExecFrame,
} from './sandbox-exec'

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('sandbox exec websocket helpers', () => {
  it('builds ws and wss URLs with encoded org and sandbox IDs', () => {
    expect(sandboxExecWsUrl('org_1', 'sbx_abc', { protocol: 'https:', host: 'berth.example.com' })).toBe(
      'wss://berth.example.com/api/v1/orgs/org_1/sandboxes/sbx_abc/exec/ws',
    )
    expect(sandboxExecWsUrl('org 1', 'sbx/1', { protocol: 'http:', host: '127.0.0.1:7000' })).toBe(
      'ws://127.0.0.1:7000/api/v1/orgs/org%201/sandboxes/sbx%2F1/exec/ws',
    )
  })

  it('adds CSRF token to subprotocols only when token is valid', () => {
    expect(sandboxExecProtocols('berth-sandbox.v1', 'tok_abc-123')).toEqual(['berth-sandbox.v1', 'berth-csrf.tok_abc-123'])
    expect(sandboxExecProtocols('berth-sandbox.v1', 'bad token')).toEqual(['berth-sandbox.v1'])
    expect(sandboxExecProtocols('berth-sandbox.v1', undefined)).toEqual(['berth-sandbox.v1'])
  })

  it('parses stdout, stderr, exit, and error frames', () => {
    expect(parseSandboxExecFrame('{"type":"stdout","data":"hello\\n"}')).toEqual({ type: 'stdout', data: 'hello\n' })
    expect(parseSandboxExecFrame('{"type":"stderr","data":"warn"}')).toEqual({ type: 'stderr', data: 'warn' })
    expect(
      parseSandboxExecFrame(
        '{"type":"exit","exit_code":124,"duration_ms":60000,"timed_out":true,"truncated":false,"error_code":"","error_message":""}',
      ),
    ).toEqual({
      type: 'exit',
      exit_code: 124,
      duration_ms: 60000,
      timed_out: true,
      truncated: false,
      error_code: '',
      error_message: '',
    })
    expect(parseSandboxExecFrame('{"type":"error","code":"forbidden","message":"denied"}')).toEqual({
      type: 'error',
      code: 'forbidden',
      message: 'denied',
    })
    expect(parseSandboxExecFrame('not-json')).toBeNull()
    expect(parseSandboxExecFrame('{"type":"unknown"}')).toBeNull()
  })

  it('catches synchronous WebSocket constructor errors and notifies onError/onClose (M14)', async () => {
    const boom = new Error('blocked by CSP')
    class ThrowingWebSocket {
      constructor(_url: string, _protocols?: string | string[]) {
        throw boom
      }
    }
    vi.stubGlobal('location', { protocol: 'https:', host: 'panel.example.com' })
    vi.stubGlobal('WebSocket', ThrowingWebSocket)

    const onError = vi.fn()
    const onClose = vi.fn()
    const onFrame = vi.fn()

    const sock = openSandboxExecSocket('org_1', 'sbx_1', { onFrame, onError, onClose })
    await Promise.resolve()
    await Promise.resolve()

    expect(onError).toHaveBeenCalledTimes(1)
    expect(onError).toHaveBeenCalledWith(boom)
    expect(onClose).toHaveBeenCalledTimes(1)
    expect(onClose).toHaveBeenCalledWith({ opened: false, code: 1006 })
    expect(sock.exec({ cmd: 'ls' })).toBe(false)
    expect(sock.cancel()).toBe(false)
    expect(() => sock.close()).not.toThrow()
  })

  it('delivers frames, guards send errors, and reports close cleanly', async () => {
    const created: FakeWebSocket[] = []
    class FakeWebSocket {
      readyState = 0
      onopen: (() => void) | null = null
      onmessage: ((ev: { data: unknown }) => void) | null = null
      onerror: ((ev: unknown) => void) | null = null
      onclose: ((ev: { code: number }) => void) | null = null
      sent: string[] = []
      failSend = false
      constructor(_url: string, _protocols?: string | string[]) {
        created.push(this)
      }
      send(data: string) {
        if (this.failSend) throw new Error('socket closing')
        this.sent.push(data)
      }
      close(_code?: number) {
        this.readyState = 3
      }
    }
    vi.stubGlobal('location', { protocol: 'https:', host: 'panel.example.com' })
    vi.stubGlobal('WebSocket', FakeWebSocket)

    const frames: SandboxExecFrame[] = []
    const onOpen = vi.fn()
    const onClose = vi.fn()

    const sock = openSandboxExecSocket('org_1', 'sbx_1', {
      onOpen,
      onFrame: (f) => frames.push(f),
      onClose,
    })
    await Promise.resolve()
    await Promise.resolve()

    expect(created).toHaveLength(1)
    const ws = created[0]!
    ws.readyState = 1
    ws.onopen?.()
    expect(onOpen).toHaveBeenCalledTimes(1)

    expect(sock.exec({ cmd: 'echo hi', cwd: '/home/user' })).toBe(true)
    expect(ws.sent).toHaveLength(1)

    ws.onmessage?.({ data: JSON.stringify({ type: 'error', code: 'revoked', message: 'session revoked' }) })
    expect(frames).toEqual([{ type: 'error', code: 'revoked', message: 'session revoked' }])

    ws.failSend = true
    expect(sock.cancel()).toBe(false)

    ws.onclose?.({ code: 1008 })
    expect(onClose).toHaveBeenCalledWith({ opened: true, code: 1008 })
  })
})
