import { BerthError, responseError } from './errors.js';
import type { FetchLike } from './client.js';
import { env } from './util.js';

export type SandboxStatus =
  | 'creating'
  | 'running'
  | 'stopping'
  | 'stopped'
  | 'starting'
  | 'pausing'
  | 'paused'
  | 'resuming'
  | 'expired'
  | 'failed';
export type SandboxNetworkMode = 'isolated' | 'internet' | 'allowlist';
export type SandboxRuntimeMode = 'runsc' | 'standard';
export type SandboxRootfsMode = 'readonly' | 'writable';
export type SandboxStorageMode = 'tmpfs' | 'volume';
export type SandboxWorkspaceMode = 'workspace-write' | 'read-only';
export type SandboxLifecycleMode = 'ephemeral' | 'persistent';
export type SandboxIdleAction = 'kill' | 'stop' | 'pause';
export type SandboxEncoding = 'utf8' | 'base64';

export interface SandboxEgressSecretInput {
  name: string;
  target_base_url: string;
  header_name: string;
  header_prefix?: string;
  secret_value: string;
  env_base_url?: string;
  env_placeholder?: string;
}

export interface SandboxEgressSecretMeta {
  name: string;
  target_base_url: string;
  header_name: string;
  header_prefix?: string;
  env_base_url?: string;
  env_placeholder?: string;
  last4: string;
}

export interface SandboxEnvMeta {
  key: string;
  last4: string;
}

export type SandboxRestartPolicy = 'always' | 'on-failure' | 'never';

/** The process a sandbox runs from every start. argv is stored in plain text, so secrets belong in env. */
export interface SandboxStartupInput {
  argv: string[];
  /** Default /home/user. */
  cwd?: string;
  env?: Record<string, string>;
  /** Default always. */
  restart?: SandboxRestartPolicy;
}

export interface SandboxStartupStatus {
  state: 'running' | 'backoff' | 'exited' | 'killed' | 'stopped' | 'unknown';
  exit_code?: number;
  restart_count: number;
  started_at?: string;
  exited_at?: string;
  next_restart_at?: string;
}

export interface SandboxStartup {
  argv: string[];
  cwd: string;
  env?: SandboxEnvMeta[];
  restart: SandboxRestartPolicy;
  /** Only on get() of one sandbox. */
  status?: SandboxStartupStatus;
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
  storage_mode?: SandboxStorageMode;
  workspace_mode?: SandboxWorkspaceMode;
  lifecycle_mode?: SandboxLifecycleMode;
  idle_action?: SandboxIdleAction;
  volume_name?: string;
  external_user_id?: string;
  token_epoch?: number;
  checkpoint_state?: string;
  checkpoint_id?: string;
  checkpoint_size_bytes?: number;
  env?: SandboxEnvMeta[];
  startup?: SandboxStartup;
  egress_secrets?: SandboxEgressSecretMeta[];
  preview_ports?: SandboxPreviewPort[];
  from_snapshot_id?: string;
  idle_timeout_seconds: number;
  last_activity_at: string;
  expires_at: string;
  hard_expires_at?: string;
  error?: string;
  usage?: SandboxLiveUsage;
  data_url?: string;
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
  architectures?: string[];
  default_storage_mode?: SandboxStorageMode;
  default_lifecycle_mode?: SandboxLifecycleMode;
  default_startup?: SandboxStartupInput;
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
  storage_mode?: SandboxStorageMode;
  workspace_mode?: SandboxWorkspaceMode;
  lifecycle_mode?: SandboxLifecycleMode;
  idle_action?: SandboxIdleAction;
  external_user_id?: string;
  env?: Record<string, string>;
  egress_secrets?: SandboxEgressSecretInput[];
  idle_timeout_seconds?: number;
  from_snapshot_id?: string;
  startup?: SandboxStartupInput;
}

/** Image change of a stopped storage_mode=volume sandbox. Omitted fields keep their value. */
export interface SandboxUpdateOptions {
  image?: string;
  template?: string;
  template_id?: string;
  registry_credential_id?: string;
}

export interface SandboxListOptions {
  status?: SandboxStatus;
  node_id?: string;
  project_id?: string;
  external_user_id?: string;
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

/** Minimal WebSocket shape accepted by execStream and pty (standard WebSocket, Node ws, or test doubles). */
export interface WebSocketLike {
  readonly readyState: number;
  binaryType?: string;
  send(data: string | Uint8Array | ArrayBuffer): void;
  close(code?: number, reason?: string): void;
  addEventListener(type: string, listener: (event: unknown) => void): void;
  removeEventListener?(type: string, listener: (event: unknown) => void): void;
}

export type WebSocketFactory = (url: string, init: { headers: Record<string, string> }) => WebSocketLike;

export interface SandboxRequestOptions {
  /** Per-request timeout override in milliseconds, for the whole request including its body. */
  timeoutMs?: number;
  /** Optional caller AbortSignal to cancel the request. */
  signal?: AbortSignal;
}

export interface SandboxTokenIssueOptions {
  capabilities?: string[];
  ttl_seconds?: number;
  external_user_id?: string;
}

export interface SandboxTokenIssueResult {
  token: string;
  jti: string;
  expires_at: string;
  capabilities: string[];
  epoch: number;
  data_url?: string;
  fallback_url: string;
}

export interface SandboxPauseOptions {
  archive_to_s3?: boolean;
  /** @deprecated Use archive_to_s3 instead. */
  archive?: boolean;
  fallback?: 'stop';
}

export interface SandboxResumeOptions {
  fallback?: 'cold_start' | string;
  /** @deprecated Use fallback: 'cold_start' instead. */
  allow_cold_fallback?: boolean;
}

export interface SandboxResumeResult {
  sandbox: Sandbox;
  restored_mode: 'memory' | 'cold_start' | string;
}

export interface SandboxForkOptions {
  name?: string;
  project_id?: string;
  storage_mode?: SandboxStorageMode;
  workspace_mode?: SandboxWorkspaceMode;
  lifecycle_mode?: SandboxLifecycleMode;
  idle_action?: SandboxIdleAction;
  disk_mb?: number;
}

export interface SandboxProcess {
  id: string;
  tag?: string;
  cmd_summary: string;
  status: 'running' | 'exited' | 'killed' | 'backoff' | string;
  exit_code: number;
  started_at: string;
  exited_at?: string;
  /** Set only for the startup process (id "startup"). */
  restart_count?: number;
  next_restart_at?: string;
}

export interface SandboxProcessStartOptions {
  argv?: string[];
  cmd?: string;
  cwd?: string;
  env?: Record<string, string>;
  tag?: string;
}

export interface SandboxWatchEvent {
  type: 'create' | 'modify' | 'delete' | 'rename' | string;
  path: string;
  is_dir?: boolean;
  at?: string;
}

export interface SandboxCodeContext {
  id: string;
  language: string;
  cwd?: string;
  status: string;
  created_at: string;
}

export interface SandboxCodeOutputItem {
  text?: string;
  html?: string;
  markdown?: string;
  svg?: string;
  png_base64?: string;
  jpeg_base64?: string;
  json?: string;
}

export interface SandboxCodeError {
  name: string;
  value: string;
  traceback?: string;
}

export interface SandboxCodeRunOptions {
  context_id?: string;
  language?: string;
  code: string;
  env?: Record<string, string>;
  timeout_ms?: number;
}

export interface SandboxCodeRunResult {
  context_id?: string;
  stdout: string;
  stderr: string;
  results?: SandboxCodeOutputItem[];
  error?: SandboxCodeError;
  execution_count: number;
  duration_ms: number;
}

export interface SandboxUsageQuery {
  granularity?: 'hour' | 'day';
  group_by?: 'org' | 'project' | 'external_user' | 'template' | 'sandbox';
  from?: string;
  to?: string;
  project_id?: string;
  external_user_id?: string;
  template?: string;
  limit?: number;
}

export interface SandboxUsageBucket {
  bucket?: string;
  project_id?: string;
  external_user_id?: string;
  template?: string;
  sandbox_id?: string;
  active_seconds: number;
  paused_seconds: number;
  stopped_seconds: number;
  vcpu_seconds: number;
  cpu_core_seconds: number;
  memory_gib_seconds: number;
  storage_gib_hours: number;
  net_rx_bytes: number;
  net_tx_bytes: number;
  data_rx_bytes: number;
  data_tx_bytes: number;
  exec_count: number;
}

export type SandboxPTYEvent =
  | { type: 'started'; shell?: string }
  | { type: 'output'; data: string }
  | { type: 'exit'; exit_code: number }
  | { type: 'error'; code?: string; message: string };

export interface SandboxPTYHandle extends AsyncIterable<SandboxPTYEvent> {
  write(data: string): void;
  resize(cols: number, rows: number): void;
  close(): void;
}

export interface SandboxClientOptions {
  /** Panel base URL with or without /api/v1. Default: BERTH_PANEL or BERTH_URL. */
  baseUrl?: string;
  /** Organization ID (org_...). Default: BERTH_ORG. */
  orgId?: string;
  /** Optional project ID to scope all requests to /orgs/{org}/projects/{project}/sandboxes... */
  projectId?: string;
  /** Bearer access token with sandboxes:read / sandboxes:write. Default: BERTH_TOKEN. */
  token?: string;
  /** Default request timeout in ms (default 90000). A download only has to keep moving. */
  timeoutMs?: number;
  /** Max retries for idempotent GET/PUT/DELETE on 429/502/503/504. Default 3. */
  maxRetries?: number;
  /** Base backoff in ms for idempotent retries. Default 150. */
  retryBaseMs?: number;
  /** Custom fetch implementation. Default: globalThis.fetch. */
  fetch?: FetchLike;
  /** Custom WebSocket factory for execStream / pty (receives Authorization header for non-browser runtimes). */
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
const SANDBOX_IDEMPOTENT_METHODS = new Set(['GET', 'PUT', 'DELETE']);
const SANDBOX_RETRYABLE_STATUSES = new Set([429, 502, 503, 504]);

function sandboxRetryDelayMs(attempt: number, baseMs: number, retryAfter: string | null): number {
  if (retryAfter) {
    const secs = Number(retryAfter.trim());
    if (Number.isFinite(secs) && secs > 0) return Math.min(secs * 1000, 5000);
  }
  const delay = Math.min(baseMs * (1 << Math.min(attempt, 4)), 5000);
  return Math.max(1, Math.round(delay * (0.5 + Math.random() * 0.5)));
}

function sleepWithSignal(ms: number, signal?: AbortSignal): Promise<void> {
  if (signal?.aborted) return Promise.reject(new BerthError('network', 'request aborted'));
  return new Promise((resolve, reject) => {
    const onAbort = () => {
      clearTimeout(t);
      reject(new BerthError('network', 'request aborted'));
    };
    const t = setTimeout(() => {
      signal?.removeEventListener('abort', onAbort);
      resolve();
    }, ms);
    // Not unref'd: Node would exit in the middle of the request the caller awaits.
    signal?.addEventListener('abort', onAbort, { once: true });
  });
}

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
  private readonly maxRetries: number;
  private readonly retryBaseMs: number;
  private readonly fixedBase?: string;
  private readonly fixedOrgId?: string;
  private readonly fixedProjectId: string;
  private readonly fixedSandboxBase?: string;

  constructor(opts: SandboxClientOptions = {}) {
    this.opts = opts;
    this.timeoutMs = opts.timeoutMs ?? DEFAULT_SANDBOX_TIMEOUT_MS;
    this.maxRetries = Math.max(0, opts.maxRetries ?? 3);
    this.retryBaseMs = Math.max(1, opts.retryBaseMs ?? 150);
    this.fixedProjectId = (opts.projectId ?? '').trim();
    if (opts.baseUrl !== undefined) {
      const trimmed = opts.baseUrl.trim();
      if (trimmed) this.fixedBase = trimmed.replace(/\/+$/, '').replace(/\/api\/v1$/, '');
    }
    if (opts.orgId !== undefined) {
      const trimmed = opts.orgId.trim();
      if (trimmed) this.fixedOrgId = trimmed;
    }
    if (this.fixedBase && this.fixedOrgId) {
      this.fixedSandboxBase = this.sandboxBaseUrl(this.fixedBase, this.fixedOrgId, this.fixedProjectId);
    }
  }

  private resolveConfig(): { base: string; orgId: string; projectId: string; token: string; sandboxBase: string } {
    const base =
      this.fixedBase ??
      (this.opts.baseUrl ?? env('BERTH_PANEL') ?? env('BERTH_URL'))?.trim().replace(/\/+$/, '').replace(/\/api\/v1$/, '');
    const orgId = this.fixedOrgId ?? (this.opts.orgId ?? env('BERTH_ORG'))?.trim();
    const projectId = this.fixedProjectId;
    const token = (this.opts.token ?? env('BERTH_TOKEN'))?.trim();
    if (!base || !orgId || !token) {
      throw new BerthError('missing_env', 'baseUrl, orgId, and token are required (or set BERTH_PANEL, BERTH_ORG, BERTH_TOKEN)');
    }
    const sandboxBase = this.fixedSandboxBase ?? this.sandboxBaseUrl(base, orgId, projectId);
    return { base, orgId, projectId, token, sandboxBase };
  }

  private sandboxBaseUrl(base: string, orgId: string, projectId: string): string {
    if (projectId) {
      return `${base}/api/v1/orgs/${seg(orgId)}/projects/${seg(projectId)}/sandboxes`;
    }
    return `${base}/api/v1/orgs/${seg(orgId)}/sandboxes`;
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
    const { sandboxBase, token } = this.resolveConfig();
    const f: FetchLike | undefined = this.opts.fetch ?? (globalThis.fetch as FetchLike | undefined);
    if (!f) throw new BerthError('network', 'no fetch available: pass one in SandboxClient({ fetch })');

    const params = new URLSearchParams();
    if (query) {
      for (const [k, v] of Object.entries(query)) {
        if (v !== undefined && v !== '') params.set(k, String(v));
      }
    }
    const qs = params.toString();
    const url = `${sandboxBase}${suffix}${qs ? `?${qs}` : ''}`;
    const headers: Record<string, string> = { authorization: `Bearer ${token}`, accept: 'application/json' };
    const encodedBody = body === undefined ? undefined : JSON.stringify(body);
    if (encodedBody !== undefined) headers['content-type'] = 'application/json';

    const effectiveTimeoutMs =
      reqOpts?.timeoutMs !== undefined ? reqOpts.timeoutMs : reqOpts?.signal ? undefined : this.timeoutMs;
    const extSignal = reqOpts?.signal;
    const canRetry = SANDBOX_IDEMPOTENT_METHODS.has(method);
    const maxAttempts = 1 + (canRetry ? this.maxRetries : 0);
    let maybeDone = false; // an earlier attempt may have gone through, only its answer was lost

    for (let attempt = 0; attempt < maxAttempts; attempt++) {
      const ctrl = new AbortController();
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
          body: encodedBody,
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
      if (method === 'DELETE' && maybeDone && status === 404) return undefined as T;
      if (status < 200 || status > 299) {
        if (canRetry && SANDBOX_RETRYABLE_STATUSES.has(status) && attempt + 1 < maxAttempts) {
          maybeDone ||= status !== 429;
          await sleepWithSignal(sandboxRetryDelayMs(attempt, this.retryBaseMs, retryAfter), extSignal);
          continue;
        }
        throw responseError(status, text, retryAfter);
      }
      if (status === 204 || text === '') return undefined as T;
      try {
        return JSON.parse(text) as T;
      } catch (e) {
        throw new BerthError('invalid_response', 'response is not JSON', { status, cause: e });
      }
    }
    throw new BerthError('network', 'request failed');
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
      project_id: opts.project_id?.trim() || undefined,
      external_user_id: opts.external_user_id?.trim() || undefined,
      limit: typeof opts.limit === 'number' && opts.limit > 0 ? opts.limit : undefined,
    });
    return extractList<Sandbox>(data, ['items', 'sandboxes']);
  }

  async get(sandboxId: string): Promise<Sandbox> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    return this.request<Sandbox>('GET', `/${seg(id)}`);
  }

  /** Changes the image a stopped volume sandbox uses from its next start. */
  async update(sandboxId: string, opts: SandboxUpdateOptions): Promise<Sandbox> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    return this.request<Sandbox>('PATCH', `/${seg(id)}`, undefined, opts);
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

    const { sandboxBase, token } = this.resolveConfig();
    const wsBase = sandboxBase
      .replace(/^http:\/\//i, 'ws://')
      .replace(/^https:\/\//i, 'wss://');
    const wsUrl = `${wsBase}/${seg(id)}/exec/ws`;
    const factory = this.opts.webSocket ?? defaultWebSocketFactory;
    const ws = factory(wsUrl, { headers: { authorization: `Bearer ${token}` } });

    const queue: SandboxExecStreamEvent[] = [];
    let queueHead = 0;
    let waiter: (() => void) | null = null;
    let done = false;
    let socketClosed = false;
    let cancelled = false;
    let streamErr: Error | null = null;
    const stdoutChunks: string[] = [];
    const stderrChunks: string[] = [];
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
        if (typ === 'stdout') stdoutChunks.push(chunk);
        else stderrChunks.push(chunk);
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
          stdout: stdoutChunks.join(''),
          stderr: stderrChunks.join(''),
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
            if (queueHead < queue.length) {
              const ev = queue[queueHead++]!;
              if (queueHead >= queue.length) {
                queue.length = 0;
                queueHead = 0;
              } else if (queueHead >= 64 && queueHead * 2 >= queue.length) {
                queue.splice(0, queueHead);
                queueHead = 0;
              }
              yield ev;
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

  private requireOrgScope(op: string): void {
    const projectId = (this.opts.projectId ?? '').trim();
    if (projectId) {
      throw new BerthError('bad_request', `${op} requires an org-scoped SandboxClient (omit projectId)`);
    }
  }

  async exposePort(sandboxId: string, containerPort: number, opts: { protected?: boolean } = {}): Promise<SandboxExposePortResult> {
    this.requireOrgScope('exposePort');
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
    this.requireOrgScope('unexposePort');
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    if (!Number.isInteger(containerPort) || containerPort < 1 || containerPort > 65535) {
      throw new BerthError('bad_request', 'containerPort must be an integer between 1 and 65535');
    }
    await this.request<void>('DELETE', `/${seg(id)}/ports/${containerPort}`);
  }

  async createSnapshot(sandboxId: string, name: string, reqOpts?: SandboxRequestOptions): Promise<SandboxSnapshot> {
    this.requireOrgScope('createSnapshot');
    const id = sandboxId.trim();
    const trimmedName = name.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    if (!trimmedName) throw new BerthError('bad_request', 'name is required');
    const timeoutMs = this.computeLongOpTimeoutMs(reqOpts);
    return this.request<SandboxSnapshot>('POST', `/${seg(id)}/snapshots`, undefined, { name: trimmedName }, this.withTimeout(reqOpts, timeoutMs));
  }

  async listSnapshots(): Promise<SandboxSnapshot[]> {
    this.requireOrgScope('listSnapshots');
    const data = await this.request<unknown>('GET', '/snapshots');
    return extractList<SandboxSnapshot>(data, ['items', 'snapshots']);
  }

  async deleteSnapshot(snapshotId: string): Promise<void> {
    this.requireOrgScope('deleteSnapshot');
    const id = snapshotId.trim();
    if (!id) throw new BerthError('bad_request', 'snapshotId is required');
    await this.request<void>('DELETE', `/snapshots/${seg(id)}`);
  }

  // ---- P2b–P2f Platform Operations ----

  async stats(sandboxId: string): Promise<SandboxStats> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    return this.request<SandboxStats>('GET', `/${seg(id)}/stats`);
  }

  async stop(sandboxId: string, reqOpts?: SandboxRequestOptions): Promise<Sandbox> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    return this.request<Sandbox>('POST', `/${seg(id)}/stop`, undefined, {}, this.withTimeout(reqOpts, this.computeLongOpTimeoutMs(reqOpts)));
  }

  async start(sandboxId: string, reqOpts?: SandboxRequestOptions): Promise<Sandbox> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    return this.request<Sandbox>('POST', `/${seg(id)}/start`, undefined, {}, this.withTimeout(reqOpts, this.computeLongOpTimeoutMs(reqOpts)));
  }

  async pause(sandboxId: string, opts: SandboxPauseOptions = {}, reqOpts?: SandboxRequestOptions): Promise<Sandbox> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    const body: Record<string, unknown> = {};
    if (opts.archive_to_s3 || opts.archive) body.archive_to_s3 = true;
    if (opts.fallback) body.fallback = opts.fallback;
    return this.request<Sandbox>('POST', `/${seg(id)}/pause`, undefined, body, this.withTimeout(reqOpts, this.computeLongOpTimeoutMs(reqOpts)));
  }

  async resume(sandboxId: string, opts: SandboxResumeOptions = {}, reqOpts?: SandboxRequestOptions): Promise<SandboxResumeResult> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    const body: Record<string, unknown> = {};
    const fb = opts.fallback?.trim() || (opts.allow_cold_fallback ? 'cold_start' : '');
    if (fb) body.fallback = fb;
    return this.request<SandboxResumeResult>('POST', `/${seg(id)}/resume`, undefined, body, this.withTimeout(reqOpts, this.computeLongOpTimeoutMs(reqOpts)));
  }

  async revert(sandboxId: string, snapshotId: string, reqOpts?: SandboxRequestOptions): Promise<Sandbox> {
    const id = sandboxId.trim();
    const sid = snapshotId.trim();
    if (!id || !sid) throw new BerthError('bad_request', 'sandboxId and snapshotId are required');
    return this.request<Sandbox>('POST', `/${seg(id)}/revert`, undefined, { snapshot_id: sid }, this.withTimeout(reqOpts, this.computeLongOpTimeoutMs(reqOpts)));
  }

  async fork(sandboxId: string, opts: SandboxForkOptions = {}, reqOpts?: SandboxRequestOptions): Promise<Sandbox> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    return this.request<Sandbox>('POST', `/${seg(id)}/fork`, undefined, opts, this.withTimeout(reqOpts, this.computeLongOpTimeoutMs(reqOpts)));
  }

  async issueToken(sandboxId: string, opts: SandboxTokenIssueOptions = {}): Promise<SandboxTokenIssueResult> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    return this.request<SandboxTokenIssueResult>('POST', `/${seg(id)}/tokens`, undefined, opts);
  }

  async revokeTokens(sandboxId: string, opts: { jti?: string; all?: boolean } = {}): Promise<{ epoch: number }> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    return this.request<{ epoch: number }>('POST', `/${seg(id)}/tokens/revoke`, undefined, opts);
  }

  /** Creates a direct worker SandboxDataClient (auto-falling back to fallback_url when data_url is empty). */
  openDataClient(issued: SandboxTokenIssueResult): SandboxDataClient {
    const { base } = this.resolveConfig();
    return SandboxDataClient.fromIssued(base, issued, {
      fetch: this.opts.fetch,
      webSocket: this.opts.webSocket,
      timeoutMs: this.timeoutMs,
    });
  }

  /** Opens an interactive PTY WebSocket session (`berth-terminal.v1`) on the sandbox. */
  pty(sandboxId: string, opts: { cols?: number; rows?: number } = {}): SandboxPTYHandle {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    const { base, orgId, projectId, token } = this.resolveConfig();
    const wsBase = this.sandboxBaseUrl(base, orgId, projectId)
      .replace(/^http:\/\//i, 'ws://')
      .replace(/^https:\/\//i, 'wss://');
    const q = new URLSearchParams();
    if (opts.cols) q.set('cols', String(opts.cols));
    if (opts.rows) q.set('rows', String(opts.rows));
    const qs = q.toString();
    const wsUrl = `${wsBase}/${seg(id)}/terminal${qs ? `?${qs}` : ''}`;
    return openPTYHandle(wsUrl, token, this.opts.webSocket ?? defaultWebSocketFactory);
  }

  async startProcess(sandboxId: string, opts: SandboxProcessStartOptions): Promise<SandboxProcess> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    return this.request<SandboxProcess>('POST', `/${seg(id)}/processes`, undefined, opts);
  }

  async listProcesses(sandboxId: string): Promise<SandboxProcess[]> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    const data = await this.request<unknown>('GET', `/${seg(id)}/processes`);
    return extractList<SandboxProcess>(data, ['items']);
  }

  async getProcess(sandboxId: string, procId: string): Promise<SandboxProcess> {
    const id = sandboxId.trim();
    const pid = procId.trim();
    if (!id || !pid) throw new BerthError('bad_request', 'sandboxId and procId are required');
    return this.request<SandboxProcess>('GET', `/${seg(id)}/processes/${seg(pid)}`);
  }

  async processLogs(sandboxId: string, procId: string, opts: { tail_bytes?: number } = {}): Promise<string> {
    const id = sandboxId.trim();
    const pid = procId.trim();
    if (!id || !pid) throw new BerthError('bad_request', 'sandboxId and procId are required');
    if (opts.tail_bytes !== undefined && (!Number.isInteger(opts.tail_bytes) || opts.tail_bytes <= 0)) {
      throw new BerthError('bad_request', 'tail_bytes must be a positive integer');
    }
    const data = await this.request<{ logs?: string }>('GET', `/${seg(id)}/processes/${seg(pid)}/logs`, {
      tail_bytes: opts.tail_bytes,
    });
    return data?.logs ?? '';
  }

  async sendProcessInput(sandboxId: string, procId: string, data: string, encoding?: SandboxEncoding): Promise<void> {
    const id = sandboxId.trim();
    const pid = procId.trim();
    if (!id || !pid) throw new BerthError('bad_request', 'sandboxId and procId are required');
    await this.request<void>('POST', `/${seg(id)}/processes/${seg(pid)}/input`, undefined, { data, encoding });
  }

  async signalProcess(sandboxId: string, procId: string, signal: 'INT' | 'TERM' | 'KILL' | 'HUP' | string): Promise<void> {
    const id = sandboxId.trim();
    const pid = procId.trim();
    const sig = signal.trim();
    if (!id || !pid || !sig) throw new BerthError('bad_request', 'sandboxId, procId, and signal are required');
    await this.request<void>('POST', `/${seg(id)}/processes/${seg(pid)}/signal`, undefined, { signal: sig });
  }

  async killProcess(sandboxId: string, procId: string): Promise<void> {
    const id = sandboxId.trim();
    const pid = procId.trim();
    if (!id || !pid) throw new BerthError('bad_request', 'sandboxId and procId are required');
    await this.request<void>('DELETE', `/${seg(id)}/processes/${seg(pid)}`);
  }

  async createCodeContext(sandboxId: string, opts: { language?: string; cwd?: string; env?: Record<string, string> } = {}): Promise<SandboxCodeContext> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    return this.request<SandboxCodeContext>('POST', `/${seg(id)}/code/contexts`, undefined, opts);
  }

  async listCodeContexts(sandboxId: string): Promise<SandboxCodeContext[]> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    const data = await this.request<unknown>('GET', `/${seg(id)}/code/contexts`);
    return extractList<SandboxCodeContext>(data, ['items']);
  }

  async deleteCodeContext(sandboxId: string, contextId: string): Promise<void> {
    const id = sandboxId.trim();
    const cid = contextId.trim();
    if (!id || !cid) throw new BerthError('bad_request', 'sandboxId and contextId are required');
    await this.request<void>('DELETE', `/${seg(id)}/code/contexts/${seg(cid)}`);
  }

  async restartCodeContext(sandboxId: string, contextId: string): Promise<SandboxCodeContext> {
    const id = sandboxId.trim();
    const cid = contextId.trim();
    if (!id || !cid) throw new BerthError('bad_request', 'sandboxId and contextId are required');
    return this.request<SandboxCodeContext>('POST', `/${seg(id)}/code/contexts/${seg(cid)}/restart`, undefined, {});
  }

  async runCode(sandboxId: string, opts: SandboxCodeRunOptions, reqOpts?: SandboxRequestOptions): Promise<SandboxCodeRunResult> {
    const id = sandboxId.trim();
    if (!id) throw new BerthError('bad_request', 'sandboxId is required');
    if (!opts.code) throw new BerthError('bad_request', 'code is required');
    const timeoutMs = this.computeExecTimeoutMs({ timeout_ms: opts.timeout_ms }, reqOpts);
    return this.request<SandboxCodeRunResult>('POST', `/${seg(id)}/code/run`, undefined, opts, this.withTimeout(reqOpts, timeoutMs));
  }

  async queryUsage(query: SandboxUsageQuery = {}): Promise<SandboxUsageBucket[]> {
    const data = await this.request<unknown>('GET', '/usage', {
      granularity: query.granularity,
      group_by: query.group_by,
      from: query.from,
      to: query.to,
      project_id: query.project_id,
      external_user_id: query.external_user_id,
      template: query.template,
      limit: query.limit,
    });
    return extractList<SandboxUsageBucket>(data, ['items']);
  }

  async exportUsage(
    format: 'ndjson' | 'csv' = 'ndjson',
    query: SandboxUsageQuery = {},
    reqOpts?: SandboxRequestOptions,
  ): Promise<string> {
    const { base, orgId, projectId, token } = this.resolveConfig();
    const f: FetchLike | undefined = this.opts.fetch ?? (globalThis.fetch as FetchLike | undefined);
    if (!f) throw new BerthError('network', 'no fetch available: pass one in SandboxClient({ fetch })');
    const params = new URLSearchParams();
    params.set('format', format);
    if (query.from) params.set('from', query.from);
    if (query.to) params.set('to', query.to);
    if (query.project_id) params.set('project_id', query.project_id);
    if (query.external_user_id) params.set('external_user_id', query.external_user_id);
    if (query.template) params.set('template', query.template);
    const url = `${this.sandboxBaseUrl(base, orgId, projectId)}/usage/export?${params.toString()}`;
    return fetchWithTimeout(f, url, { method: 'GET', headers: { authorization: `Bearer ${token}` } }, this.timeoutMs, reqOpts, async (res, progress) => {
      const text = isStreamed(res) ? new TextDecoder().decode(await readBody(res, progress)) : await res.text();
      if (res.status < 200 || res.status > 299) throw responseError(res.status, text, res.headers.get('retry-after'));
      return text;
    });
  }
}

/** Not every fetch that can be passed in has a web stream as its body. */
const isStreamed = (res: Response) => typeof res.body?.getReader === 'function';

/** The whole body; calls progress for every chunk of it. */
async function readBody(res: Response, progress: () => void): Promise<Uint8Array> {
  if (!res.body || !isStreamed(res)) return new Uint8Array(await res.arrayBuffer());
  const chunks: Uint8Array[] = [];
  let size = 0;
  const reader = res.body.getReader();
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      chunks.push(value);
      size += value.byteLength;
      progress();
    }
  } catch (e) {
    try {
      await reader.cancel();
    } catch {
      // ignore cancel failures on an already-errored stream
    }
    throw e;
  } finally {
    reader.releaseLock();
  }
  const out = new Uint8Array(size);
  let at = 0;
  for (const chunk of chunks) {
    out.set(chunk, at);
    at += chunk.byteLength;
  }
  return out;
}

/**
 * read consumes the response, so the signal and a timeout given with the request cover the body as
 * well as the headers. The default timeout knows nothing about the size of the body: it only ends a
 * transfer that stalls, and starts again whenever read calls progress.
 */
async function fetchWithTimeout<T>(
  f: FetchLike,
  url: string,
  init: { method: string; headers: Record<string, string>; body?: string | Uint8Array },
  defaultTimeoutMs: number | undefined,
  reqOpts: SandboxRequestOptions | undefined,
  read: (res: Response, progress: () => void) => Promise<T>,
): Promise<T> {
  const effectiveTimeoutMs =
    reqOpts?.timeoutMs !== undefined ? reqOpts.timeoutMs : reqOpts?.signal ? undefined : defaultTimeoutMs;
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
  const startTimer = () => {
    if (effectiveTimeoutMs === undefined || effectiveTimeoutMs <= 0) return;
    clearTimeout(timer);
    timer = setTimeout(() => {
      timedOut = true;
      ctrl.abort();
    }, effectiveTimeoutMs);
    (timer as unknown as { unref?: () => void }).unref?.();
  };
  const progress = reqOpts?.timeoutMs === undefined ? startTimer : () => {};
  startTimer();
  try {
    return await read(await f(url, { ...init, signal: ctrl.signal }), progress);
  } catch (e) {
    if (e instanceof BerthError) throw e;
    if (timedOut) throw new BerthError('timeout', `request timed out after ${effectiveTimeoutMs} ms`);
    throw new BerthError('network', `request failed: ${(e as Error)?.message ?? e}`, { cause: e });
  } finally {
    if (timer !== undefined) clearTimeout(timer);
    if (extSignal && onExtAbort) extSignal.removeEventListener('abort', onExtAbort);
  }
}

const PTY_MAX_WRITE_CHUNK = 16 * 1024;

function openPTYHandle(wsUrl: string, token: string, factory: WebSocketFactory): SandboxPTYHandle {
  const ws = factory(wsUrl, { headers: { authorization: `Bearer ${token}` } });
  try {
    ws.binaryType = 'arraybuffer';
  } catch {
    // ignore read-only test doubles
  }
  const encoder = new TextEncoder();
  const decoder = new TextDecoder('utf-8');
  const queue: SandboxPTYEvent[] = [];
  let queueHead = 0;
  const pendingSends: Array<string | Uint8Array> = [];
  let pendingHead = 0;
  let waiter: (() => void) | null = null;
  let done = false;
  let opened = ws.readyState === 1;
  let socketClosed = false;

  const wake = () => {
    const w = waiter;
    waiter = null;
    w?.();
  };

  const closeSocket = (code = 1000) => {
    if (socketClosed) return;
    socketClosed = true;
    try {
      ws.close(code);
    } catch {
      // ignore
    }
  };

  const sendOrQueue = (frame: string | Uint8Array) => {
    if (done || socketClosed) return;
    if (!opened && ws.readyState !== 1) {
      pendingSends.push(frame);
      return;
    }
    try {
      ws.send(frame);
    } catch {
      // ignore write errors on closing sockets
    }
  };

  const onOpen = () => {
    opened = true;
    if (done || socketClosed) {
      closeSocket(1000);
      return;
    }
    while (pendingHead < pendingSends.length && !done && !socketClosed) {
      const next = pendingSends[pendingHead++]!;
      try {
        ws.send(next);
      } catch {
        break;
      }
    }
    pendingSends.length = 0;
    pendingHead = 0;
  };

  const pushBinaryOutput = (bytes: Uint8Array) => {
    const text = decoder.decode(bytes, { stream: true });
    if (text) {
      queue.push({ type: 'output', data: text });
      wake();
    }
  };

  const onMessage = (ev: unknown) => {
    const raw = (ev as { data?: unknown })?.data;
    if (raw instanceof ArrayBuffer) {
      pushBinaryOutput(new Uint8Array(raw));
      return;
    }
    if (ArrayBuffer.isView(raw)) {
      pushBinaryOutput(new Uint8Array(raw.buffer, raw.byteOffset, raw.byteLength));
      return;
    }
    if (typeof Blob !== 'undefined' && raw instanceof Blob) {
      void raw.arrayBuffer().then((buf) => {
        if (!done) pushBinaryOutput(new Uint8Array(buf));
      });
      return;
    }
    if (typeof raw !== 'string') return;
    try {
      const m = JSON.parse(raw) as Record<string, unknown>;
      if (m.type === 'ready' || m.type === 'started') {
        queue.push({ type: 'started', shell: typeof m.shell === 'string' ? m.shell : undefined });
      } else if (m.type === 'output') {
        queue.push({ type: 'output', data: typeof m.data === 'string' ? m.data : '' });
      } else if (m.type === 'exit') {
        const trailing = decoder.decode();
        if (trailing) queue.push({ type: 'output', data: trailing });
        queue.push({ type: 'exit', exit_code: Number(m.code ?? m.exit_code ?? 0) });
        finish();
        return;
      } else if (m.type === 'error') {
        queue.push({ type: 'error', code: typeof m.code === 'string' ? m.code : undefined, message: String(m.message ?? 'terminal error') });
        finish();
        return;
      }
      wake();
    } catch {
      // ignore malformed frames
    }
  };

  const onClose = () => {
    socketClosed = true;
    const trailing = decoder.decode();
    if (trailing) queue.push({ type: 'output', data: trailing });
    finish();
  };

  const onError = (ev: unknown) => {
    queue.push({ type: 'error', code: 'network', message: String((ev as { message?: string })?.message ?? 'terminal error') });
    finish();
  };

  function finish() {
    if (done) return;
    done = true;
    pendingSends.length = 0;
    ws.removeEventListener?.('open', onOpen);
    ws.removeEventListener?.('message', onMessage);
    ws.removeEventListener?.('close', onClose);
    ws.removeEventListener?.('error', onError);
    closeSocket(1000);
    wake();
  }

  ws.addEventListener('open', onOpen);
  ws.addEventListener('message', onMessage);
  ws.addEventListener('close', onClose);
  ws.addEventListener('error', onError);

  return {
    write(data: string) {
      const bytes = encoder.encode(data);
      for (let off = 0; off < bytes.length; off += PTY_MAX_WRITE_CHUNK) {
        sendOrQueue(bytes.subarray(off, Math.min(off + PTY_MAX_WRITE_CHUNK, bytes.length)));
      }
    },
    resize(cols: number, rows: number) {
      sendOrQueue(JSON.stringify({ type: 'resize', cols, rows }));
    },
    close() {
      finish();
    },
    async *[Symbol.asyncIterator](): AsyncIterator<SandboxPTYEvent> {
      try {
        while (true) {
          if (queueHead < queue.length) {
            const ev = queue[queueHead++]!;
            if (queueHead >= queue.length) {
              queue.length = 0;
              queueHead = 0;
            } else if (queueHead >= 64 && queueHead * 2 >= queue.length) {
              queue.splice(0, queueHead);
              queueHead = 0;
            }
            yield ev;
            continue;
          }
          if (done) return;
          await new Promise<void>((r) => {
            waiter = r;
          });
        }
      } finally {
        finish();
      }
    },
  };
}

/** Direct worker data-plane client using a per-sandbox bst_v1.* token (auto-falls back to panel fallback_url). */
export class SandboxDataClient {
  readonly baseUrl: string;
  private readonly token: string;
  private readonly fetchImpl?: FetchLike;
  private readonly webSocketImpl?: WebSocketFactory;
  private readonly timeoutMs: number;
  private readonly maxRetries: number;
  private readonly retryBaseMs: number;

  constructor(
    baseUrl: string,
    token: string,
    opts: { fetch?: FetchLike; webSocket?: WebSocketFactory; timeoutMs?: number; maxRetries?: number; retryBaseMs?: number } = {},
  ) {
    this.baseUrl = baseUrl.trim().replace(/\/+$/, '');
    this.token = token.trim();
    this.fetchImpl = opts.fetch;
    this.webSocketImpl = opts.webSocket;
    this.timeoutMs = opts.timeoutMs ?? DEFAULT_SANDBOX_TIMEOUT_MS;
    this.maxRetries = Math.max(0, opts.maxRetries ?? 3);
    this.retryBaseMs = Math.max(1, opts.retryBaseMs ?? 150);
  }

  static fromIssued(
    panelBaseUrl: string,
    issued: SandboxTokenIssueResult,
    opts: { fetch?: FetchLike; webSocket?: WebSocketFactory; timeoutMs?: number } = {},
  ): SandboxDataClient {
    const direct = issued.data_url?.trim();
    if (direct) return new SandboxDataClient(direct, issued.token, opts);
    const fb = issued.fallback_url?.trim() ?? '';
    if (/^https?:\/\//i.test(fb)) return new SandboxDataClient(fb, issued.token, opts);
    const panel = panelBaseUrl.trim().replace(/\/+$/, '').replace(/\/api\/v1$/, '');
    return new SandboxDataClient(`${panel}${fb}`, issued.token, opts);
  }

  private getFetch(): FetchLike {
    const f = this.fetchImpl ?? (globalThis.fetch as FetchLike | undefined);
    if (!f) throw new BerthError('network', 'no fetch available');
    return f;
  }

  private requireReady(): void {
    if (!this.baseUrl || !this.token) {
      throw new BerthError('missing_env', 'baseUrl and token are required');
    }
  }

  async uploadFileStream(
    path: string,
    body: Uint8Array | string,
    opts: { mode?: string; archiveTarGz?: boolean } & SandboxRequestOptions = {},
  ): Promise<SandboxFileWriteResult> {
    this.requireReady();
    const p = path.trim();
    if (!p) throw new BerthError('bad_request', 'path is required');
    const f = this.getFetch();
    const params = new URLSearchParams({ path: p });
    if (opts.mode) params.set('mode', opts.mode);
    if (opts.archiveTarGz) params.set('format', 'tar.gz');
    const url = `${this.baseUrl}/files/stream?${params.toString()}`;
    const init = {
      method: 'PUT',
      headers: {
        authorization: `Bearer ${this.token}`,
        'content-type': opts.archiveTarGz ? 'application/gzip' : 'application/octet-stream',
      },
      body,
    };
    const maxAttempts = 1 + this.maxRetries;
    for (let attempt = 0; attempt < maxAttempts; attempt++) {
      try {
        return await fetchWithTimeout(f, url, init, this.timeoutMs, opts, async (res) => {
          const text = await res.text();
          if (res.status < 200 || res.status > 299) throw responseError(res.status, text, res.headers.get('retry-after'));
          return text ? (JSON.parse(text) as SandboxFileWriteResult) : { path: p };
        });
      } catch (e) {
        if (e instanceof BerthError && e.status !== undefined && SANDBOX_RETRYABLE_STATUSES.has(e.status) && attempt + 1 < maxAttempts) {
          const ra = e.retryAfterMs !== undefined ? String(e.retryAfterMs / 1000) : null;
          await sleepWithSignal(sandboxRetryDelayMs(attempt, this.retryBaseMs, ra), opts.signal);
          continue;
        }
        throw e;
      }
    }
    throw new BerthError('network', 'upload failed');
  }

  async downloadFileStream(
    path: string,
    opts: { archiveTarGz?: boolean } & SandboxRequestOptions = {},
  ): Promise<Uint8Array> {
    this.requireReady();
    const p = path.trim();
    if (!p) throw new BerthError('bad_request', 'path is required');
    const f = this.getFetch();
    const params = new URLSearchParams({ path: p });
    if (opts.archiveTarGz) params.set('format', 'tar.gz');
    const url = `${this.baseUrl}/files/stream?${params.toString()}`;
    const init = {
      method: 'GET',
      headers: { authorization: `Bearer ${this.token}` },
    };
    const maxAttempts = 1 + this.maxRetries;
    for (let attempt = 0; attempt < maxAttempts; attempt++) {
      try {
        return await fetchWithTimeout(f, url, init, this.timeoutMs, opts, async (res, progress) => {
          if (res.status < 200 || res.status > 299) {
            const text = await res.text();
            throw responseError(res.status, text, res.headers.get('retry-after'));
          }
          return readBody(res, progress);
        });
      } catch (e) {
        if (e instanceof BerthError && e.status !== undefined && SANDBOX_RETRYABLE_STATUSES.has(e.status) && attempt + 1 < maxAttempts) {
          const ra = e.retryAfterMs !== undefined ? String(e.retryAfterMs / 1000) : null;
          await sleepWithSignal(sandboxRetryDelayMs(attempt, this.retryBaseMs, ra), opts.signal);
          continue;
        }
        throw e;
      }
    }
    throw new BerthError('network', 'download failed');
  }

  async *watchFiles(path = '/home/user', opts: { debounceMs?: number; signal?: AbortSignal } = {}): AsyncIterable<SandboxWatchEvent> {
    this.requireReady();
    const f = this.getFetch();
    const p = path.trim() || '/home/user';
    const params = new URLSearchParams({ path: p });
    if (opts.debounceMs) params.set('debounce_ms', String(opts.debounceMs));
    if (opts.signal?.aborted) return;
    let res: Response;
    try {
      // No timeout: SSE watch streams are long-lived. The signal goes to fetch itself so it
      // still cancels the stream after the headers arrived.
      res = await f(`${this.baseUrl}/files/watch?${params.toString()}`, {
        method: 'GET',
        headers: { authorization: `Bearer ${this.token}`, accept: 'text/event-stream' },
        signal: opts.signal ?? new AbortController().signal,
      });
    } catch (e) {
      if (opts.signal?.aborted) return;
      throw new BerthError('network', `request failed: ${(e as Error)?.message ?? e}`, { cause: e });
    }
    if (res.status < 200 || res.status > 299) {
      const text = await res.text();
      throw responseError(res.status, text, res.headers.get('retry-after'));
    }

    let eventName = '';
    const processLine = (rawLine: string): SandboxWatchEvent | null => {
      const line = rawLine.trim();
      if (line === '') {
        eventName = '';
        return null;
      }
      if (line.startsWith('event:')) {
        eventName = line.slice(6).trim();
        return null;
      }
      if (line.startsWith('data:')) {
        const payload = line.slice(5).trim();
        if (!payload) return null;
        if (eventName === 'error') {
          let code = 'unavailable';
          let message = payload;
          try {
            const parsed = JSON.parse(payload) as { code?: string; message?: string };
            if (parsed.code) code = parsed.code;
            if (parsed.message) message = parsed.message;
          } catch {
            // keep raw message
          }
          throw new BerthError(code, message);
        }
        if (eventName === '' || eventName === 'change') {
          return JSON.parse(payload) as SandboxWatchEvent;
        }
      }
      return null;
    };

    const body = res.body as ReadableStream<Uint8Array> | null | undefined;
    if (body && typeof body.getReader === 'function') {
      const reader = body.getReader();
      const decoder = new TextDecoder('utf-8');
      let buf = '';
      try {
        while (true) {
          const { done, value } = await reader.read();
          if (done) break;
          buf += decoder.decode(value, { stream: true });
          const lines = buf.split(/\r?\n/);
          buf = lines.pop() ?? '';
          for (const rawLine of lines) {
            const ev = processLine(rawLine);
            if (ev) yield ev;
          }
        }
        buf += decoder.decode();
        if (buf) {
          for (const rawLine of buf.split(/\r?\n/)) {
            const ev = processLine(rawLine);
            if (ev) yield ev;
          }
        }
      } catch (e) {
        if (e instanceof BerthError) throw e;
        if (opts.signal?.aborted) return;
        throw new BerthError('network', `watch stream failed: ${(e as Error)?.message ?? e}`, { cause: e });
      } finally {
        try {
          await reader.cancel();
        } catch {
          // ignore
        }
        reader.releaseLock();
      }
      return;
    }

    let text: string;
    try {
      text = await res.text();
    } catch (e) {
      if (opts.signal?.aborted) return;
      throw new BerthError('network', `watch stream failed: ${(e as Error)?.message ?? e}`, { cause: e });
    }
    for (const rawLine of text.split(/\r?\n/)) {
      const ev = processLine(rawLine);
      if (ev) yield ev;
    }
  }

  pty(opts: { cols?: number; rows?: number } = {}): SandboxPTYHandle {
    this.requireReady();
    const wsBase = this.baseUrl.replace(/^http:\/\//i, 'ws://').replace(/^https:\/\//i, 'wss://');
    const q = new URLSearchParams();
    if (opts.cols) q.set('cols', String(opts.cols));
    if (opts.rows) q.set('rows', String(opts.rows));
    const qs = q.toString();
    return openPTYHandle(`${wsBase}/terminal${qs ? `?${qs}` : ''}`, this.token, this.webSocketImpl ?? defaultWebSocketFactory);
  }
}

export function createSandboxClient(opts: SandboxClientOptions = {}): SandboxClient {
  return new SandboxClient(opts);
}
