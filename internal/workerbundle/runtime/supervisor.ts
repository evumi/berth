import { join } from 'node:path';

const STARTUP_MS = 10_000;
const CRASH_WINDOW_MS = 60_000;
// Longer than a process's own 8 s drain, shorter than the container's 10 s stop grace.
const STOP_MS = 9_000;

/** Runs count copies of the runner on one port (SO_REUSEPORT) and replaces one that dies. */
export function supervise(count: number) {
  const children = new Set<Bun.Subprocess>();
  let crashes: number[] = [];
  let stopping = false;

  const stop = async (code: number) => {
    if (stopping) return;
    stopping = true;
    for (const child of children) child.kill('SIGTERM');
    await Promise.race([Promise.all([...children].map(child => child.exited)), Bun.sleep(STOP_MS)]);
    for (const child of children) child.kill('SIGKILL');
    process.exit(code);
  };

  const start = () => {
    const started = performance.now();
    const child = Bun.spawn([process.execPath, 'run', '--no-install', join(import.meta.dir, 'runner.ts')], {
      env: process.env, stdin: 'ignore', stdout: 'inherit', stderr: 'inherit',
    });
    children.add(child);
    void child.exited.then(() => {
      children.delete(child);
      if (stopping) return;
      const now = performance.now();
      crashes = [...crashes.filter(at => now - at < CRASH_WINDOW_MS), now];
      console.error(`Worker process exited (${child.signalCode ?? `code ${child.exitCode}`})`);
      // A process that cannot start, or keeps dying, is the container's failure: exit so that the
      // platform sees it (failed deployment, restart policy) instead of hiding it in a loop.
      if (now - started < STARTUP_MS || crashes.length > 2 * count) void stop(1);
      else start();
    });
  };

  process.on('SIGTERM', () => void stop(0));
  process.on('SIGINT', () => void stop(0));
  for (let i = 0; i < count; i++) start();
}
