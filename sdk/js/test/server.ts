// A small server implementing the Config HTTP contract, for tests.
import { createHash } from 'node:crypto';
import http from 'node:http';
import type { AddressInfo } from 'node:net';

export const TOKEN = 'bcfg_test_secret_token';

export interface Seen {
  url: string;
  wait: boolean;
  ifNoneMatch?: string;
  at: number;
}

export class ConfigServer {
  doc: Record<string, unknown> = {};
  version = 0;
  seen: Seen[] = [];
  /** Responses to send instead of the normal one, consumed per request (wait requests only when waitOnly). */
  failures: { status: number; headers?: Record<string, string>; body?: string; waitOnly?: boolean }[] = [];
  aborted = 0;
  private waiters = new Set<() => void>();
  private server = http.createServer((req, res) => this.handle(req, res));
  url = '';

  async start(): Promise<this> {
    await new Promise<void>((r) => this.server.listen(0, '127.0.0.1', r));
    this.url = `http://127.0.0.1:${(this.server.address() as AddressInfo).port}`;
    return this;
  }

  async stop(): Promise<void> {
    for (const w of this.waiters) w();
    this.server.closeAllConnections();
    await new Promise((r) => this.server.close(r));
  }

  get etag(): string {
    return `"${createHash('sha256').update(JSON.stringify(this.doc)).digest('hex').slice(0, 16)}"`;
  }

  set(doc: Record<string, unknown>): void {
    this.doc = doc;
    this.version++;
    for (const w of [...this.waiters]) w();
  }

  polls(): Seen[] {
    return this.seen.filter((s) => s.wait);
  }

  private send(res: http.ServerResponse, status: number, body?: unknown, headers: Record<string, string> = {}): void {
    res.writeHead(status, { 'content-type': 'application/json', ...headers });
    res.end(body === undefined ? undefined : JSON.stringify(body));
  }

  private handle(req: http.IncomingMessage, res: http.ServerResponse): void {
    const u = new URL(req.url!, 'http://x');
    const wait = Number(u.searchParams.get('wait') ?? 0);
    const inm = req.headers['if-none-match'] as string | undefined;
    this.seen.push({ url: req.url!, wait: wait > 0, ifNoneMatch: inm, at: Date.now() });

    const f = this.failures[0];
    if (f && (!f.waitOnly || wait > 0)) {
      this.failures.shift();
      res.writeHead(f.status, { 'content-type': 'application/json', ...f.headers });
      res.end(f.body ?? JSON.stringify({ error: { code: 'unavailable', message: 'down' } }));
      return;
    }
    if (req.headers.authorization !== `Bearer ${TOKEN}`) {
      return this.send(res, 401, { error: { code: 'unauthorized', message: 'bad token' } });
    }
    const m = /^\/v1\/config(?:\/(.+))?$/.exec(u.pathname);
    if (!m) return this.send(res, 404, { error: { code: 'not_found', message: 'no route' } });

    const reply = () => {
      const headers = { etag: this.etag, 'berth-config-version': String(this.version) };
      if (inm === this.etag) return this.send(res, 304, undefined, headers);
      if (m[1] === undefined) return this.send(res, 200, this.doc, headers);
      const key = decodeURIComponent(m[1]);
      if (!Object.hasOwn(this.doc, key)) return this.send(res, 404, { error: { code: 'not_found', message: 'no key' } });
      this.send(res, 200, this.doc[key], headers);
    };
    if (!(wait > 0 && inm === this.etag)) return reply();

    let timer: NodeJS.Timeout;
    const done = () => {
      clearTimeout(timer);
      this.waiters.delete(done);
      if (!res.writableEnded && !res.destroyed) reply();
    };
    timer = setTimeout(done, Math.min(wait, 60) * 1000);
    this.waiters.add(done);
    res.on('close', () => {
      if (!res.writableEnded) this.aborted++;
      clearTimeout(timer);
      this.waiters.delete(done);
    });
  }
}
