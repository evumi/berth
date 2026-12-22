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
});
