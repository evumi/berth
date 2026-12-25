import { afterEach, describe, expect, test } from 'bun:test';
import { copyFileSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { connect } from 'node:net';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { maxConcurrency, processCount } from './settings';

const cleanup: (() => Promise<void> | void)[] = [];
afterEach(async () => { for (const undo of cleanup.splice(0).reverse()) await undo(); });

const until = async (check: () => boolean | Promise<boolean>, what: string) => {
  for (const end = performance.now() + 8000; performance.now() < end; await Bun.sleep(20)) if (await check()) return;
  throw new Error(`timed out waiting for ${what}`);
};

/** Runs the shipped runtime around a fixture manifest, as the image's CMD does. */
function run(manifest: string, env: Record<string, string> = {}) {
  const dir = mkdtempSync(join(tmpdir(), 'berth-runner-'));
  cleanup.push(() => rmSync(dir, { recursive: true, force: true }));
  for (const file of readdirSync(import.meta.dir)) if (!file.endsWith('.test.ts')) copyFileSync(join(import.meta.dir, file), join(dir, file));
  writeFileSync(join(dir, 'tsconfig.json'), JSON.stringify({ compilerOptions: { paths: {
    '@evumi/berth': [join(import.meta.dir, '../../../sdk/js-berth/src/index.ts')],
  } } }));
  writeFileSync(join(dir, 'manifest.ts'), `
    export const assets = null; export const events = {};
    ${manifest.includes('const app') ? '' : 'export const app = null;'}
    ${manifest.includes('const lifecycle') ? '' : 'export const lifecycle = {};'}
    ${manifest.includes('const entries') ? '' : 'export const entries = [];'}
    ${manifest}`);
  const probe = Bun.listen({ hostname: '127.0.0.1', port: 0, socket: { data() {} } });
  const port = probe.port;
  probe.stop(true);
  const log = join(dir, 'log');
  const child = Bun.spawn([process.execPath, 'run', '--no-install', join(dir, 'main.ts')], {
    env: { ...process.env, PORT: String(port), LOG: log, ...env }, stdout: 'ignore', stderr: Bun.file(join(dir, 'stderr')),
  });
  cleanup.push(async () => { child.kill('SIGTERM'); await child.exited; });
  const base = `http://127.0.0.1:${port}`;
  return {
    child, port, base,
    log: () => { try { return readFileSync(log, 'utf8'); } catch { return ''; } },
    stderr: () => readFileSync(join(dir, 'stderr'), 'utf8'),
    ready: () => until(() => fetch(base + '/__berth/health').then(r => r.ok, () => false), 'the Worker'),
  };
}

const open = async (url: string) => {
  const ws = new WebSocket(url.replace('http', 'ws'));
  const messages: unknown[] = [];
  ws.binaryType = 'arraybuffer';
  ws.onmessage = event => messages.push(event.data);
  const closed = new Promise<CloseEvent>(resolve => { ws.onclose = resolve; });
  await new Promise((resolve, reject) => { ws.onopen = resolve; ws.onerror = reject; });
  return { ws, messages, closed };
};

describe('settings', () => {
  test('defaults, values and typos', () => {
    expect(processCount({})).toBe(1);
    expect(processCount({ WORKER_PROCESSES: ' 4 ' })).toBe(4);
    expect(maxConcurrency({})).toBe(Infinity);
    expect(maxConcurrency({ WORKER_MAX_CONCURRENCY: '50' })).toBe(50);
    for (const bad of ['0', '-1', '1.5', '1e1', 'auto', '17']) expect(() => processCount({ WORKER_PROCESSES: bad })).toThrow('from 1 to 16');
  });
});

describe('requests', () => {
  test('silence longer than Bun\'s idle timeout cuts connections without a request, never a response', async () => {
    const w = run(`export const entries = [
      { path: '/slow', file: 'slow', handlers: { GET: async () => { await Bun.sleep(13000); return 'done'; } } },
      { path: '/stream', file: 'stream', handlers: { GET: () => new Response(new ReadableStream({ async start(c) {
        c.enqueue('a'); await Bun.sleep(13000); c.enqueue('b'); c.close(); } })) } },
    ];`);
    await w.ready();
    let ended = false;
    const idle = connect(w.port, '127.0.0.1');
    idle.on('data', () => {}).on('close', () => { ended = true; });
    const [slow, stream] = await Promise.all(['/slow', '/stream'].map(path => fetch(w.base + path, { timeout: false } as RequestInit).then(r => r.text())));
    expect(slow).toBe('done');
    expect(stream).toBe('ab');
    await until(() => ended, 'the idle connection to end');
  }, 30_000);

  test('waitUntil outlives the response and is awaited on shutdown', async () => {
    const w = run(`import { appendFileSync } from 'node:fs'; export const entries = [
      { path: '/', file: 'a', handlers: { GET: (ctx) => { const { waitUntil } = ctx;
        waitUntil(Bun.sleep(300).then(() => appendFileSync(Bun.env.LOG, 'background')));
        waitUntil(Promise.reject(new Error('background failure'))); return 'ok'; } } }];`);
    await w.ready();
    expect(await (await fetch(w.base)).text()).toBe('ok');
    expect(w.log()).toBe('');
    w.child.kill('SIGTERM');
    expect(await w.child.exited).toBe(0);
    expect(w.log()).toBe('background');
    expect(w.stderr()).toContain('background failure');
  });

  test('requests over the limit get 503, platform endpoints do not', async () => {
    const w = run(`export const entries = [
      { path: '/hold', file: 'h', handlers: { GET: () => new Response(new ReadableStream({ async start(c) { c.enqueue('a'); await Bun.sleep(1000); c.close(); } })) } },
      { path: '/', file: 'a', handlers: { GET: () => 'ok' } }];`, { WORKER_MAX_CONCURRENCY: '2' });
    await w.ready();
    const held = await Promise.all([fetch(w.base + '/hold'), fetch(w.base + '/hold')]);
    for (const path of ['/', '/unmatched']) {
      const refused = await fetch(w.base + path);
      expect(refused.status).toBe(503);
      expect(refused.headers.get('retry-after')).toBe('1');
    }
    expect((await fetch(w.base + '/__berth/health')).status).toBe(200);
    await Promise.all(held.map(r => r.text()));
    expect((await fetch(w.base)).status).toBe(200);
  });
});

describe('WebSocket', () => {
  const socketRoute = `import { appendFileSync } from 'node:fs';
    export const lifecycle = { async default(ctx, next) {
      if (ctx.query.has('deny')) return new Response('no', { status: 403 });
      const res = await next(ctx); const copy = new Response(res.body, res); copy.headers.set('x-seen', '1'); return copy; } };
    export const entries = [{ path: '/ws', file: 'ws', handlers: { GET: async (ctx) => { await Bun.sleep(5); return ctx.upgradeWebSocket({
      open(s) { s.send('hello ' + ctx.query.get('name')); },
      async message(s, data) {
        if (data === 'throw') throw new Error('handler failure');
        if (data === 'bye') return s.close(4000, 'bye');
        s.send(data);
      },
      close(s, code) { appendFileSync(Bun.env.LOG, code + ':' + s.send('late') + ';'); },
    }, { headers: { 'x-custom': '1' } }); } } }];`;

  test('upgrades through an interceptor that rebuilds the response', async () => {
    const w = run(socketRoute, { WORKER_MAX_CONCURRENCY: '2' });
    await w.ready();
    const a = await open(w.base + '/ws?name=a');
    const others = await Promise.all([open(w.base + '/ws?name=b'), open(w.base + '/ws?name=c')]);
    a.ws.send('text');
    a.ws.send(new Uint8Array([1, 2]));
    await until(() => a.messages.length === 3, 'echoes');
    expect(a.messages.slice(0, 2)).toEqual(['hello a', 'text']);
    expect(new Uint8Array(a.messages[2] as ArrayBuffer)).toEqual(new Uint8Array([1, 2]));
    // Open sockets are not requests in progress.
    expect((await fetch(w.base + '/ws')).status).toBe(426);
    a.ws.send('bye');
    expect((await a.closed).code).toBe(4000);
    others[0].ws.send('throw');
    expect((await others[0].closed).code).toBe(1011);
    w.child.kill('SIGTERM');
    expect((await others[1].closed).code).toBe(1001);
    expect(await w.child.exited).toBe(0);
    expect(w.log()).toBe('4000:false;1011:false;1001:false;');
    expect(w.stderr()).toContain('handler failure');
  });

  test('plain, malformed and refused requests are answered over HTTP', async () => {
    const w = run(socketRoute);
    await w.ready();
    const plain = await fetch(w.base + '/ws');
    expect([plain.status, plain.headers.get('upgrade'), plain.headers.get('x-seen')]).toEqual([426, 'websocket', '1']);
    const raw = (path: string) => new Promise<string>(resolve => {
      const c = connect(w.port, '127.0.0.1', () => c.write(`GET ${path} HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n`));
      c.once('data', d => { resolve(d.toString().split('\r\n')[0]!); c.destroy(); });
    });
    expect(await raw('/ws')).toContain(' 400 ');
    expect(await raw('/ws?deny')).toContain(' 403 ');
  });

  test('a framework entry upgrades through its third argument', async () => {
    const w = run(`export const app = { default: { fetch: (request, env, ctx) => ctx.upgradeWebSocket({ message: (s, d) => { s.send(d); } }) } };`);
    await w.ready();
    const c = await open(w.base + '/anything');
    c.ws.send('x');
    await until(() => c.messages.length === 1, 'the echo');
    c.ws.close();
  });
});

// Other systems ignore SO_REUSEPORT load balancing; production is Linux.
describe.if(process.platform === 'linux')('several processes', () => {
  const pids = `import { appendFileSync } from 'node:fs';
    export const lifecycle = { onStop() { appendFileSync(Bun.env.LOG, 'stop;'); } };
    export const entries = [{ path: '/', file: 'a', handlers: { GET: () => String(process.pid) } },
      { path: '/exit', file: 'e', handlers: { GET: () => { process.exit(3); } } }];`;
  const seen = async (base: string) => new Set(await Promise.all(Array.from({ length: 60 }, () =>
    fetch(base, { headers: { connection: 'close' } }).then(r => r.text(), () => ''))));

  test('share the port and all stop cleanly', async () => {
    const w = run(pids, { WORKER_PROCESSES: '3' });
    await w.ready();
    await until(async () => (await seen(w.base)).size === 3, 'three processes');
    w.child.kill('SIGTERM');
    expect(await w.child.exited).toBe(0);
    expect(w.log()).toBe('stop;stop;stop;');
  });

  test('a process that dies later is replaced', async () => {
    const w = run(pids, { WORKER_PROCESSES: '2' });
    await w.ready();
    await until(async () => (await seen(w.base)).size === 2, 'two processes');
    const before = await seen(w.base);
    await Bun.sleep(10_500);
    await fetch(w.base + '/exit').catch(() => {});
    await until(async () => {
      const now = await seen(w.base);
      return !now.has('') && now.size === 2 && [...now].some(pid => !before.has(pid));
    }, 'the replacement');
    expect(w.child.exitCode).toBeNull();
  }, 30_000);

  test('a start-up failure ends the container', async () => {
    const w = run(`export const lifecycle = { onStart() { throw new Error('no database'); } };`, { WORKER_PROCESSES: '2' });
    expect(await w.child.exited).toBe(1);
    expect(w.stderr()).toContain('no database');
  });

  test('an invalid count ends the container', async () => {
    const w = run('', { WORKER_PROCESSES: 'many' });
    expect(await w.child.exited).not.toBe(0);
    expect(w.stderr()).toContain('WORKER_PROCESSES must be');
  });
});
