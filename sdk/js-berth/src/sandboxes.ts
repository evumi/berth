import { BerthError, responseError } from './errors.js';
import type { FetchLike } from './client.js';
import { env } from './util.js';

export type SandboxStatus = 'creating' | 'running' | 'stopping' | 'stopped' | 'expired' | 'failed';
export type SandboxNetworkMode = 'isolated' | 'internet' | 'allowlist';
export type SandboxRuntimeMode = 'runsc' | 'standard';
export type SandboxRootfsMode = 'readonly' | 'writable';
export type SandboxEncoding = 'utf8' | 'base64';

export interface SandboxEnvMeta {
  key: string;
  last4: string;
}

export interface SandboxPreviewPort {
  container_port: number;
  host_port?: number;
  backend_addr?: string;
  hostname: string;
  protected: boolean;
  created_at: string;
}

export interface Sandbox {
  id: string;
  org_id: string;
  project_id?: string;
  created_by?: string;
  name?: string;
  template?: string;
  image: string;
  registry_credential_id?: string;
  node_id?: string;
  container_id?: string;
  status: SandboxStatus;
  cpu_milli: number;
  memory_mb: number;
  disk_mb: number;
  pids_limit: number;
  network_mode: SandboxNetworkMode;
  egress_allowlist?: string[];
  runtime_mode: SandboxRuntimeMode;
  rootfs_mode: SandboxRootfsMode;
  env?: SandboxEnvMeta[];
  preview_ports?: SandboxPreviewPort[];
  from_snapshot_id?: string;
  idle_timeout_seconds: number;
  last_activity_at: string;
  expires_at: string;
  hard_expires_at: string;
  error?: string;
  usage?: SandboxLiveUsage;
  created_at: string;
  stopped_at?: string;
}

export interface SandboxLiveUsage {
  cpu_milli: number;
  memory_mb: number;
  net_rx_bytes?: number;
  net_tx_bytes?: number;
  sampled_at?: string;
}

export interface SandboxMountUsage {
  path: string;
  label: string;
  fstype: string;
  read_only: boolean;
  used_bytes: number;
  limit_bytes: number;
}

export interface SandboxStats {
  cpu_milli: number;
  memory_mb: number;
  net_rx_bytes?: number;
  net_tx_bytes?: number;
  sampled_at?: string;
  mounts: SandboxMountUsage[];
}

export interface SandboxTemplate {
  key: string;
  name: string;
  description: string;
  category?: string;
  image: string;
  default_cpu_milli: number;
  default_memory_mb: number;
  default_disk_mb: number;
  default_network_mode?: SandboxNetworkMode;
  default_egress_allowlist?: string[];
  recommended_env_keys?: string[];
}

export interface SandboxCreateOptions {
  name?: string;
  project_id?: string;
  template?: string;
  template_id?: string;
  image?: string;
  registry_credential_id?: string;
  node_id?: string;
  cpu_milli?: number;
  memory_mb?: number;
  disk_mb?: number;
  pids_limit?: number;
  network_mode?: SandboxNetworkMode;
  egress_allowlist?: string[];
  runtime_mode?: SandboxRuntimeMode;
  rootfs_mode?: SandboxRootfsMode;
  env?: Record<string, string>;
  idle_timeout_seconds?: number;
  from_snapshot_id?: string;
}

export interface SandboxListOptions {
  status?: SandboxStatus;
  node_id?: string;
  limit?: number;
}

export interface SandboxExecOptions {
  argv?: string[];
  cmd?: string;
  cwd?: string;
  env?: Record<string, string>;
  stdin?: string;
  stdin_encoding?: SandboxEncoding;
  timeout_ms?: number;
  max_output_bytes?: number;
}

export interface SandboxExecResult {
  exit_code: number;
  stdout: string;
  stderr: string;
  duration_ms: number;
  timed_out: boolean;
  truncated: boolean;
  error_code?: string;
  error_message?: string;
}

export type SandboxExecStreamEvent =
  | { type: 'stdout'; data: string }
  | { type: 'stderr'; data: string }
  | {
      type: 'exit';
      exit_code: number;
      duration_ms: number;
      timed_out: boolean;
      truncated: boolean;
      error_code?: string;
      error_message?: string;
    }
  | { type: 'error'; code?: string; message: string };

export interface SandboxFileContent {
  path: string;
  content: string;
  encoding?: SandboxEncoding;
  size?: number;
  truncated?: boolean;
}

export interface SandboxFileWriteOptions {
  path: string;
  content: string;
  encoding?: SandboxEncoding;
  mode?: string;
}

export interface SandboxFileWriteResult {
  path: string;
  size?: number;
}

export interface SandboxFileEntry {
  name: string;
  path: string;
  is_dir: boolean;
  size: number;
  mode: string;
  mod_time?: string;
}

export interface SandboxExposePortResult {
  port: SandboxPreviewPort;
  url: string;
  access_token?: string;
}

export interface SandboxSnapshot {
  id: string;
  org_id: string;
  sandbox_id?: string;
  name: string;
  template?: string;
  image: string;
  storage_key?: string;
  sha256?: string;
  size_bytes: number;
  created_by?: string;
  created_at: string;
}

/** Minimal WebSocket shape accepted by execStream (standard WebSocket, Node ws, or test doubles). */
export interface WebSocketLike {
  readonly readyState: number;
  send(data: string): void;
  close(code?: number, reason?: string): void;
  addEventListener(type: string, listener: (event: unknown) => void): void;
  removeEventListener?(type: string, listener: (event: unknown) => void): void;
}

export type WebSocketFactory = (url: string, init: { headers: Record<string, string> }) => WebSocketLike;

export interface SandboxRequestOptions {
  /** Per-request timeout override in milliseconds. */
  timeoutMs?: number;
  /** Optional caller AbortSignal to cancel the request. */
  signal?: AbortSignal;
}

export interface SandboxClientOptions {
  /** Panel base URL with or without /api/v1. Default: BERTH_PANEL or BERTH_URL. */
  baseUrl?: string;
  /** Organization ID (org_...). Default: BERTH_ORG. */
  orgId?: string;
  /** Bearer access token with sandboxes:read / sandboxes:write. Default: BERTH_TOKEN. */
  token?: string;
  /** Default request timeout in ms (default 90000). */
  timeoutMs?: number;
  /** Custom fetch implementation. Default: globalThis.fetch. */
  fetch?: FetchLike;
  /** Custom WebSocket factory for execStream (receives Authorization header for non-browser runtimes). */
  webSocket?: WebSocketFactory;
}

export interface SandboxExecStreamHandle extends AsyncIterable<SandboxExecStreamEvent> {
  /** Requests cancellation of the in-flight command execution. */
  cancel(): void;
  /** Closes the underlying WebSocket connection. */
  close(): void;
  /** Resolves with the aggregated stdout/stderr and exit metadata when the stream finishes. */
  readonly result: Promise<SandboxExecResult>;
}

const DEFAULT_SANDBOX_TIMEOUT_MS = 90_000;
const EXEC_DEFAULT_TIMEOUT_MS = 60_000;
const EXEC_TIMEOUT_BUFFER_MS = 30_000;
const EXEC_MAX_TIMEOUT_MS = 630_000;
const LONG_OP_TIMEOUT_MS = 330_000;

const seg = (s: string) => encodeURIComponent(s);

function extractList<T>(data: unknown, keys: string[]): T[] {
  if (Array.isArray(data)) return data as T[];
  if (data && typeof data === 'object') {
    const rec = data as Record<string, unknown>;
    for (const k of keys) {
      if (Array.isArray(rec[k])) return rec[k] as T[];
    }
  }
  return [];
}

type WebSocketCtor = (new (...args: unknown[]) => WebSocketLike) & {
  createWebSocketStream?: unknown;
  prototype?: { ping?: unknown; terminate?: unknown };
};

function isNativeFunction(fn: unknown): boolean {
  if (typeof fn !== 'function') return false;
  try {
    return Function.prototype.toString.call(fn).includes('[native code]');
  } catch {
    return false;
  }
}

function isHeaderCapableWebSocket(ctor: WebSocketCtor): boolean {
  // Node `ws` exposes .ping() / .terminate() / createWebSocketStream() and accepts `{ headers }`.
  if (
    typeof ctor.createWebSocketStream === 'function' ||
    typeof ctor.prototype?.ping === 'function' ||
    typeof ctor.prototype?.terminate === 'function'
  ) {
    return true;
  }
  // Bun's native globalThis.WebSocket accepts `{ headers }` as its second argument.
  if (typeof (globalThis as { Bun?: unknown }).Bun !== 'undefined' && isNativeFunction(ctor)) {
    return true;
  }
  return false;
}

function tryLoadNodeWS(): WebSocketCtor | null {
  const proc = (
    globalThis as {
      process?: { getBuiltinModule?: (id: string) => unknown; cwd?: () => string };
    }
  ).process;
  if (!proc || typeof proc.getBuiltinModule !== 'function') return null;
  try {
    const mod = proc.getBuiltinModule('module') as
      | { createRequire?: (filename: string) => (id: string) => unknown }
      | undefined;
    if (!mod || typeof mod.createRequire !== 'function') return null;
    const base = typeof proc.cwd === 'function' ? `${proc.cwd()}/package.json` : '/package.json';
    const req = mod.createRequire(base);
    const loaded = req('ws') as { default?: unknown; WebSocket?: unknown } | WebSocketCtor | undefined;
    const ctor = (typeof loaded === 'function'
      ? loaded
      : loaded?.WebSocket ?? loaded?.default) as WebSocketCtor | undefined;
    if (typeof ctor === 'function' && isHeaderCapableWebSocket(ctor)) {
      return ctor;
    }
  } catch {
    // `ws` is not installed or module loading is unavailable in this runtime.
  }
  return null;
}

function defaultWebSocketFactory(url: string, init: { headers: Record<string, string> }): WebSocketLike {
  const WS = (globalThis as unknown as { WebSocket?: WebSocketCtor }).WebSocket;
  const hasHeaders = Object.keys(init.headers).length > 0;
  if (!hasHeaders) {
    if (!WS) {
      throw new BerthError('network', 'no WebSocket available: pass webSocket in SandboxClient options');
    }
    return new WS(url);
  }
  if (WS && isHeaderCapableWebSocket(WS)) {
    return new WS(url, init);
  }
  // Only probe Node's optional `ws` package when globalThis.WebSocket is absent or is the
  // runtime's built-in native WHATWG WebSocket (never override an explicit non-native stub).
  if (!WS || isNativeFunction(WS)) {
    const NodeWS = tryLoadNodeWS();
    if (NodeWS) {
      return new NodeWS(url, init);
    }
  }
  if (!WS) {
    throw new BerthError(
      'network',
      'no header-capable WebSocket available for bearer-authenticated execStream: install the "ws" package in Node.js or pass a custom webSocket factory in SandboxClient options',
    );
  }
  throw new BerthError(
    'network',
    'globalThis.WebSocket is a standard WHATWG WebSocket and cannot send Authorization headers for bearer-authenticated execStream: install the "ws" package in Node.js or pass a custom webSocket factory in SandboxClient options',
  );
}

/** Client for Berth's Isolated Sandboxes API (/api/v1/orgs/{org}/sandboxes...). */
export class SandboxClient {
  private readonly opts: SandboxClientOptions;
  private readonly timeoutMs: number;

  constructor(opts: SandboxClientOptions = {}) {
    this.opts = opts;
    this.timeoutMs = opts.timeoutMs ?? DEFAULT_SANDBOX_TIMEOUT_MS;
  }

  private resolveConfig(): { base: string; orgId: string; token: string } {
    const rawUrl = (this.opts.baseUrl ?? env('BERTH_PANEL') ?? env('BERTH_URL'))?.trim();
    const orgId = (this.opts.orgId ?? env('BERTH_ORG'))?.trim();
    const token = (this.opts.token ?? env('BERTH_TOKEN'))?.trim();
    if (!rawUrl || !orgId || !token) {
      throw new BerthError('missing_env', 'baseUrl, orgId, and token are required (or set BERTH_PANEL, BERTH_ORG, BERTH_TOKEN)');
    }
    const base = rawUrl.replace(/\/+$/, '').replace(/\/api\/v1$/, '');
    return { base, orgId, token };
  }

  private computeExecTimeoutMs(opts: SandboxExecOptions, reqOpts?: SandboxRequestOptions): number | undefined {
    if (reqOpts?.timeoutMs !== undefined) return reqOpts.timeoutMs;
    if (reqOpts?.signal) return undefined;
    const cmdMs = typeof opts.timeout_ms === 'number' && opts.timeout_ms > 0 ? opts.timeout_ms : EXEC_DEFAULT_TIMEOUT_MS;
    const needed = Math.min(cmdMs + EXEC_TIMEOUT_BUFFER_MS, EXEC_MAX_TIMEOUT_MS);
    return Math.max(this.timeoutMs, needed);
  }

  private computeLongOpTimeoutMs(reqOpts?: SandboxRequestOptions): number | undefined {
    if (reqOpts?.timeoutMs !== undefined) return reqOpts.timeoutMs;
    if (reqOpts?.signal) return undefined;
    return Math.max(this.timeoutMs, LONG_OP_TIMEOUT_MS);
  }

  private async request<T>(
    method: string,
    suffix: string,
    query?: Record<string, string | number | undefined>,
    body?: unknown,
    reqOpts?: SandboxRequestOptions,
  ): Promise<T> {
    const { base, orgId, token } = this.resolveConfig();
    const f: FetchLike | undefined = this.opts.fetch ?? (globalThis.fetch as FetchLike | undefined);
    if (!f) throw new BerthError('network', 'no fetch available: pass one in SandboxClient({ fetch })');

    const params = new URLSearchParams();
    if (query) {
      for (const [k, v] of Object.entries(query)) {
        if (v !== undefined && v !== '') params.set(k, String(v));
      }
    }
    const qs = params.toString();
    const url = `${base}/api/v1/orgs/${seg(orgId)}/sandboxes${suffix}${qs ? `?${qs}` : ''}`;
    const headers: Record<string, string> = { authorization: `Bearer ${token}`, accept: 'application/json' };
    if (body !== undefined) headers['content-type'] = 'application/json';

    const effectiveTimeoutMs =
      reqOpts?.timeoutMs !== undefined ? reqOpts.timeoutMs : reqOpts?.signal ? undefined : this.timeoutMs;
    const ctrl = new AbortController();
    const extSignal = reqOpts?.signal;
    let onExtAbort: (() => void) | undefined;
    if (extSignal) {
      if (extSignal.aborted) {
        ctrl.abort(extSignal.reason);
      } else {
        onExtAbort = () => ctrl.abort(extSignal.reason);
        extSignal.addEventListener('abort', onExtAbort, { once: true });
      }
    }

    let timedOut = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    if (effectiveTimeoutMs !== undefined && effectiveTimeoutMs > 0) {
      timer = setTimeout(() => {
        timedOut = true;
        ctrl.abort();
      }, effectiveTimeoutMs);
      (timer as unknown as { unref?: () => void }).unref?.();
    }

    let status: number;
    let text: string;
    let retryAfter: string | null;
    try {
      const res = await f(url, {
        method,
        headers,
        body: body === undefined ? undefined : JSON.stringify(body),
        signal: ctrl.signal,
      });
      status = res.status;
      retryAfter = res.headers.get('retry-after');
      text = await res.text();
    } catch (e) {
      if (timedOut) throw new BerthError('timeout', `request timed out after ${effectiveTimeoutMs} ms`);
      throw new BerthError('network', `request failed: ${(e as Error)?.message ?? e}`, { cause: e });
    } finally {
      if (timer !== undefined) clearTimeout(timer);
      if (extSignal && onExtAbort) extSignal.removeEventListener('abort', onExtAbort);
    }
    if (status < 200 || status > 299) throw responseError(status, text, retryAfter);
    if (status === 204 || text === '') return undefined as T;
    try {
      return JSON.parse(text) as T;
    } catch (e) {
      throw new BerthError('invalid_response', 'response is not JSON', { status, cause: e });
    }
  }

  private withTimeout(reqOpts: SandboxRequestOptions | undefined, timeoutMs: number | undefined): SandboxRequestOptions | undefined {
    if (timeoutMs === undefined) return reqOpts;
    return reqOpts ? { ...reqOpts, timeoutMs } : { timeoutMs };
  }

  async templates(): Promise<SandboxTemplate[]> {
    const data = await this.request<unknown>('GET', '/templates');
    return extractList<SandboxTemplate>(data, ['templates', 'items']);
  }

  async create(opts: SandboxCreateOptions = {}, reqOpts?: SandboxRequestOptions): Promise<Sandbox> {
    const timeoutMs = this.computeLongOpTimeoutMs(reqOpts);
    return this.request<Sandbox>('POST', '', undefined, opts, this.withTimeout(reqOpts, timeoutMs));
  }

  async list(opts: SandboxListOptions = {}): Promise<Sandbox[]> {
    const data = await this.request<unknown>('GET', '', {
      status: opts.status?.trim() || undefined,
      node_id: opts.node_id?.trim() || undefined,
      limit: typeof opts.limit === 'number' && opts.limit > 0 ? opts.limit : undefined,
    });
    return extractList<Sandbox>(data, ['items', 'sandboxes']);
  }

  async get(sandboxId: string): Promise<Sandbox> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    return this.request<Sandbox>('GET', `/${seg(id)}`);
  }

  async exec(sandboxId: string, opts: SandboxExecOptions, reqOpts?: SandboxRequestOptions): Promise<SandboxExecResult> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    const hasCmd = typeof opts.cmd === 'string' && opts.cmd.length > 0;
    const hasArgv = Array.isArray(opts.argv) && opts.argv.length > 0;
    if (!hasCmd && !hasArgv) throw new BerthError('bad_request', 'one of cmd or argv is required');
    if (hasCmd && hasArgv) throw new BerthError('bad_request', 'cmd and argv are mutually exclusive');
    const timeoutMs = this.computeExecTimeoutMs(opts, reqOpts);
    return this.request<SandboxExecResult>('POST', `/${seg(id)}/exec`, undefined, opts, this.withTimeout(reqOpts, timeoutMs));
  }

  /**
   * Streams command output over WebSocket (/api/v1/orgs/{org}/sandboxes/{sandbox}/exec/ws).
   * Iterate over events with `for await (const ev of handle)` or await `handle.result`.
   */
  execStream(sandboxId: string, opts: SandboxExecOptions): SandboxExecStreamHandle {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    const hasCmd = typeof opts.cmd === 'string' && opts.cmd.length > 0;
    const hasArgv = Array.isArray(opts.argv) && opts.argv.length > 0;
    if (!hasCmd && !hasArgv) throw new BerthError('bad_request', 'one of cmd or argv is required');
    if (hasCmd && hasArgv) throw new BerthError('bad_request', 'cmd and argv are mutually exclusive');

    const { base, orgId, token } = this.resolveConfig();
    const wsBase = base.replace(/^http:\/\//i, 'ws://').replace(/^https:\/\//i, 'wss://');
    const wsUrl = `${wsBase}/api/v1/orgs/${seg(orgId)}/sandboxes/${seg(id)}/exec/ws`;
    const factory = this.opts.webSocket ?? defaultWebSocketFactory;
    const ws = factory(wsUrl, { headers: { authorization: `Bearer ${token}` } });

    const queue: SandboxExecStreamEvent[] = [];
    let waiter: (() => void) | null = null;
    let done = false;
    let socketClosed = false;
    let cancelled = false;
    let streamErr: Error | null = null;
    let stdout = '';
    let stderr = '';
    let exitInfo: SandboxExecResult | null = null;
    let resolveResult!: (res: SandboxExecResult) => void;
    let rejectResult!: (err: unknown) => void;
    const result = new Promise<SandboxExecResult>((res, rej) => {
      resolveResult = res;
      rejectResult = rej;
    });
    // Avoid unhandledRejection if caller only iterates via async iterator.
    result.catch(() => {});

    const wake = () => {
      const w = waiter;
      waiter = null;
      w?.();
    };

    const closeSocket = (code = 1000, reason?: string) => {
      if (socketClosed) return;
      socketClosed = true;
      try {
        ws.close(code, reason);
      } catch {
        // ignore
      }
    };

    const cancelExec = () => {
      cancelled = true;
      if (ws.readyState === 1) {
        try {
          ws.send(JSON.stringify({ type: 'cancel' }));
        } catch {
          // ignore
        }
      }
    };

    const onOpen = () => {
      if (done || cancelled) {
        closeSocket(1000);
        return;
      }
      try {
        ws.send(JSON.stringify({ type: 'exec', ...opts }));
      } catch (e) {
        finish(new BerthError('network', `failed to send exec request: ${(e as Error)?.message ?? e}`, { cause: e }));
      }
    };

    const onMessage = (ev: unknown) => {
      const raw = (ev as { data?: unknown })?.data;
      if (typeof raw !== 'string') return;
      let msg: Record<string, unknown>;
      try {
        msg = JSON.parse(raw) as Record<string, unknown>;
      } catch {
        return;
      }
      const typ = msg.type;
      if (typ === 'stdout' || typ === 'stderr') {
        const chunk = typeof msg.data === 'string' ? msg.data : '';
        if (typ === 'stdout') stdout += chunk;
        else stderr += chunk;
        queue.push({ type: typ, data: chunk });
        wake();
      } else if (typ === 'exit') {
        const exitEvent: SandboxExecStreamEvent = {
          type: 'exit',
          exit_code: Number(msg.exit_code ?? 0),
          duration_ms: Number(msg.duration_ms ?? 0),
          timed_out: msg.timed_out === true,
          truncated: msg.truncated === true,
          error_code: typeof msg.error_code === 'string' ? msg.error_code : undefined,
          error_message: typeof msg.error_message === 'string' ? msg.error_message : undefined,
        };
        exitInfo = {
          exit_code: exitEvent.exit_code,
          stdout,
          stderr,
          duration_ms: exitEvent.duration_ms,
          timed_out: exitEvent.timed_out,
          truncated: exitEvent.truncated,
          error_code: exitEvent.error_code,
          error_message: exitEvent.error_message,
        };
        queue.push(exitEvent);
        finish();
      } else if (typ === 'error') {
        const code = typeof msg.code === 'string' ? msg.code : 'unavailable';
        const message = typeof msg.message === 'string' ? msg.message : 'sandbox exec stream failed';
        queue.push({ type: 'error', code, message });
        finish(new BerthError(code, message));
      }
    };

    const onError = (ev: unknown) => {
      const msg = (ev as { message?: string })?.message ?? 'sandbox exec WebSocket error';
      finish(new BerthError('network', msg));
    };

    const onClose = () => {
      socketClosed = true;
      finish();
    };

    const cleanupListeners = () => {
      ws.removeEventListener?.('open', onOpen);
      ws.removeEventListener?.('message', onMessage);
      ws.removeEventListener?.('error', onError);
      ws.removeEventListener?.('close', onClose);
    };

    function finish(err?: Error) {
      if (done) return;
      done = true;
      cleanupListeners();
      if (err) {
        closeSocket(1000);
        streamErr = err;
        rejectResult(err);
      } else if (exitInfo) {
        closeSocket(1000);
        resolveResult(exitInfo);
      } else {
        const unexpected = new BerthError('network', 'Sandbox exec stream closed unexpectedly before exit');
        closeSocket(1000);
        streamErr = unexpected;
        rejectResult(unexpected);
      }
      wake();
    }

    ws.addEventListener('open', onOpen);
    ws.addEventListener('message', onMessage);
    ws.addEventListener('error', onError);
    ws.addEventListener('close', onClose);

    return {
      cancel() {
        cancelExec();
      },
      close() {
        if (!done) {
          cancelExec();
          finish(new BerthError('network', 'Sandbox exec stream closed before exit'));
        } else {
          closeSocket(1000);
        }
      },
      result,
      async *[Symbol.asyncIterator](): AsyncIterator<SandboxExecStreamEvent> {
        try {
          while (true) {
            if (queue.length > 0) {
              yield queue.shift()!;
              continue;
            }
            if (done) {
              if (streamErr) throw streamErr;
              return;
            }
            await new Promise<void>((resolve) => {
              waiter = resolve;
            });
          }
        } finally {
          if (!done) {
            cancelExec();
            finish(new BerthError('network', 'Sandbox exec stream closed before exit'));
          } else {
            closeSocket(1000);
          }
        }
      },
    };
  }

  async readFile(sandboxId: string, path: string, opts: { encoding?: SandboxEncoding } = {}): Promise<SandboxFileContent> {
    const id = sandboxId.trim();
    const p = path.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    if (!p) throw new BerthError('bad_request', 'path is required');
    const r = await this.request<SandboxFileContent>('GET', `/${seg(id)}/files`, { path: p, encoding: opts.encoding });
    return { ...r, path: r.path || p };
  }

  async writeFile(sandboxId: string, opts: SandboxFileWriteOptions): Promise<SandboxFileWriteResult> {
    const id = sandboxId.trim();
    const p = opts.path.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    if (!p) throw new BerthError('bad_request', 'path is required');
    const r = await this.request<SandboxFileWriteResult | undefined>('PUT', `/${seg(id)}/files`, undefined, { ...opts, path: p });
    return { path: r?.path || p, size: r?.size };
  }

  async listFiles(sandboxId: string, path = '/home/user', opts: { depth?: number } = {}): Promise<SandboxFileEntry[]> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    const p = path.trim() || '/home/user';
    const data = await this.request<unknown>('GET', `/${seg(id)}/files`, {
      list: 1,
      path: p,
      depth: typeof opts.depth === 'number' && opts.depth > 0 ? opts.depth : undefined,
    });
    return extractList<SandboxFileEntry>(data, ['entries', 'items']);
  }

  async deleteFile(sandboxId: string, path: string): Promise<void> {
    const id = sandboxId.trim();
    const p = path.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    if (!p) throw new BerthError('bad_request', 'path is required');
    await this.request<void>('DELETE', `/${seg(id)}/files`, { path: p });
  }

  async extendTimeout(sandboxId: string, idleTimeoutSeconds: number): Promise<Sandbox> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    if (!Number.isInteger(idleTimeoutSeconds) || idleTimeoutSeconds <= 0) {
      throw new BerthError('bad_request', 'idleTimeoutSeconds must be a positive integer');
    }
    return this.request<Sandbox>('PATCH', `/${seg(id)}/timeout`, undefined, { idle_timeout_seconds: idleTimeoutSeconds });
  }

  /** Alias for extendTimeout. */
  setTimeout(sandboxId: string, idleTimeoutSeconds: number): Promise<Sandbox> {
    return this.extendTimeout(sandboxId, idleTimeoutSeconds);
  }

  async kill(sandboxId: string, reason?: string): Promise<Sandbox | undefined> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    const trimmedReason = reason?.trim();
    const body = trimmedReason ? { reason: trimmedReason } : {};
    return this.request<Sandbox | undefined>('POST', `/${seg(id)}/kill`, undefined, body);
  }

  async delete(sandboxId: string): Promise<void> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    await this.request<void>('DELETE', `/${seg(id)}`);
  }

  async exposePort(sandboxId: string, containerPort: number, opts: { protected?: boolean } = {}): Promise<SandboxExposePortResult> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    if (!Number.isInteger(containerPort) || containerPort < 1 || containerPort > 65535) {
      throw new BerthError('bad_request', 'containerPort must be an integer between 1 and 65535');
    }
    const body: Record<string, unknown> = { container_port: containerPort };
    if (opts.protected !== undefined) body.protected = opts.protected;
    return this.request<SandboxExposePortResult>('POST', `/${seg(id)}/ports`, undefined, body);
  }

  async unexposePort(sandboxId: string, containerPort: number): Promise<void> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    if (!Number.isInteger(containerPort) || containerPort < 1 || containerPort > 65535) {
      throw new BerthError('bad_request', 'containerPort must be an integer between 1 and 65535');
    }
    await this.request<void>('DELETE', `/${seg(id)}/ports/${containerPort}`);
  }

  async createSnapshot(sandboxId: string, name: string, reqOpts?: SandboxRequestOptions): Promise<SandboxSnapshot> {
    const id = sandboxId.trim();
    const trimmedName = name.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    if (!trimmedName) throw new BerthError('bad_request', 'name is required');
    const timeoutMs = this.computeLongOpTimeoutMs(reqOpts);
    return this.request<SandboxSnapshot>('POST', `/${seg(id)}/snapshots`, undefined, { name: trimmedName }, this.withTimeout(reqOpts, timeoutMs));
  }

  async listSnapshots(): Promise<SandboxSnapshot[]> {
    const data = await this.request<unknown>('GET', '/snapshots');
    return extractList<SandboxSnapshot>(data, ['items', 'snapshots']);
  }

  async deleteSnapshot(snapshotId: string): Promise<void> {
    const id = snapshotId.trim();
    if (!id) throw new BerthError('bad_request', 'snapshotId is required');
    await this.request<void>('DELETE', `/snapshots/${seg(id)}`);
  }
}

export function createSandboxClient(opts: SandboxClientOptions = {}): SandboxClient {
  return new SandboxClient(opts);
}
