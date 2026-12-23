import { describe, expect, it } from 'vitest';
import { SandboxDataClient, type FetchLike } from '../src/index.js';

/** Answers headers, then a body that stalls until the request's signal aborts, like fetch. */
const stalling =
  (first: string): FetchLike =>
  async (_url, init) =>
    new Response(
      new ReadableStream<Uint8Array>({
        start(c) {
          c.enqueue(new TextEncoder().encode(first));
          init.signal.addEventListener('abort', () => c.error(new DOMException('aborted', 'AbortError')), { once: true });
        },
      }),
    );

/** Answers a body of n one-byte chunks, one every ms milliseconds. */
const slow =
  (n: number, ms: number): FetchLike =>
  async (_url, init) =>
    new Response(
      new ReadableStream<Uint8Array>({
        async pull(c) {
          await new Promise((r) => setTimeout(r, ms));
          if (init.signal.aborted) return c.error(new DOMException('aborted', 'AbortError'));
          if (n-- > 0) c.enqueue(new Uint8Array([65]));
          else c.close();
        },
      }),
    );

const soon = <T>(p: Promise<T>) =>
  Promise.race([p, new Promise<never>((_, reject) => setTimeout(() => reject(new Error('still waiting')), 1000))]);

describe('sandbox data client cancellation', () => {
  it('ends a file watch when its signal aborts', async () => {
    const dc = new SandboxDataClient('https://node.example.com', 'bst_v1.x', {
      fetch: stalling('event: change\ndata: {"path":"/home/user/a"}\n\n'),
    });
    const ac = new AbortController();
    const seen: string[] = [];
    await soon(
      (async () => {
        for await (const ev of dc.watchFiles('/home/user', { signal: ac.signal })) {
          seen.push(ev.path);
          setTimeout(() => ac.abort(), 10);
        }
      })(),
    );
    expect(seen).toEqual(['/home/user/a']);
  });

  it('applies the timeout and the signal to a download body', async () => {
    const dc = new SandboxDataClient('https://node.example.com', 'bst_v1.x', { fetch: stalling('part'), timeoutMs: 50 });
    await expect(soon(dc.downloadFileStream('/home/user/big'))).rejects.toMatchObject({ code: 'timeout' });

    const ac = new AbortController();
    const dl = dc.downloadFileStream('/home/user/big', { signal: ac.signal });
    setTimeout(() => ac.abort(), 10);
    await expect(soon(dl)).rejects.toMatchObject({ code: 'network' });
  });

  it('works with a fetch whose body is not a web stream', async () => {
    const data = new Uint8Array([1, 2, 3]);
    const legacy = (async () => ({ status: 200, headers: new Headers(), body: { pipe() {} }, arrayBuffer: async () => data.buffer })) as unknown as FetchLike;
    const dc = new SandboxDataClient('https://node.example.com', 'bst_v1.x', { fetch: legacy });
    expect(await dc.downloadFileStream('/home/user/x')).toEqual(data);
  });

  it('lets a download take longer than the default timeout while data flows', async () => {
    const dc = new SandboxDataClient('https://node.example.com', 'bst_v1.x', { fetch: slow(12, 20), timeoutMs: 100 });
    expect(await soon(dc.downloadFileStream('/home/user/big'))).toEqual(new Uint8Array(12).fill(65));

    // A timeout given with the request is for all of it.
    const strict = new SandboxDataClient('https://node.example.com', 'bst_v1.x', { fetch: slow(12, 20) });
    await expect(soon(strict.downloadFileStream('/home/user/big', { timeoutMs: 100 }))).rejects.toMatchObject({ code: 'timeout' });
  });

  it('releases the response ReadableStream reader lock on completion, timeout, and abort', async () => {
    const streams: ReadableStream<Uint8Array>[] = [];
    const makeFetch = (mode: 'ok' | 'stall'): FetchLike => async (_url, init) => {
      const stream = new ReadableStream<Uint8Array>({
        start(c) {
          c.enqueue(new Uint8Array([1, 2, 3]));
          if (mode === 'ok') {
            c.close();
          } else {
            init.signal.addEventListener('abort', () => c.error(new DOMException('aborted', 'AbortError')), { once: true });
          }
        },
      });
      streams.push(stream);
      return new Response(stream);
    };

    const okClient = new SandboxDataClient('https://node.example.com', 'bst_v1.x', { fetch: makeFetch('ok') });
    expect(await okClient.downloadFileStream('/home/user/a')).toEqual(new Uint8Array([1, 2, 3]));
    expect(streams[0].locked).toBe(false);

    const stallClient = new SandboxDataClient('https://node.example.com', 'bst_v1.x', { fetch: makeFetch('stall'), timeoutMs: 30 });
    await expect(soon(stallClient.downloadFileStream('/home/user/b'))).rejects.toMatchObject({ code: 'timeout' });
    expect(streams[1].locked).toBe(false);

    const ac = new AbortController();
    const dl = stallClient.downloadFileStream('/home/user/c', { signal: ac.signal });
    setTimeout(() => ac.abort(), 10);
    await expect(soon(dl)).rejects.toMatchObject({ code: 'network' });
    expect(streams[2].locked).toBe(false);
  });

  it('ends watchFiles cleanly when aborted before response headers arrive', async () => {
    let called = 0;
    const preAborted = new AbortController();
    preAborted.abort();
    const dcPre = new SandboxDataClient('https://node.example.com', 'bst_v1.x', {
      fetch: async () => {
        called++;
        return new Response('');
      },
    });
    const preEvents: string[] = [];
    for await (const ev of dcPre.watchFiles('/home/user', { signal: preAborted.signal })) {
      preEvents.push(ev.path);
    }
    expect(preEvents).toEqual([]);
    expect(called).toBe(0);

    const hangingFetch: FetchLike = (_url, init) =>
      new Promise<Response>((_resolve, reject) => {
        init.signal.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')), { once: true });
      });
    const dcHang = new SandboxDataClient('https://node.example.com', 'bst_v1.x', { fetch: hangingFetch });
    const ac = new AbortController();
    setTimeout(() => ac.abort(), 10);
    const seen: string[] = [];
    await soon(
      (async () => {
        for await (const ev of dcHang.watchFiles('/home/user', { signal: ac.signal })) {
          seen.push(ev.path);
        }
      })(),
    );
    expect(seen).toEqual([]);
  });
});
