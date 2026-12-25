type Env = Record<string, string | undefined>;

export const MAX_PROCESSES = 16;

// A typo must stop the new version from starting (the old one keeps serving) instead of
// silently running without the limit the user asked for.
function integer(env: Env, key: string, fallback: number, max: number): number {
  const raw = env[key]?.trim();
  if (!raw) return fallback;
  const value = Number(raw);
  if (!/^\d+$/.test(raw) || value < 1 || value > max) throw new Error(`${key} must be a whole number from 1 to ${max}`);
  return value;
}

/** Bun processes sharing the port of one container. */
export const processCount = (env: Env): number => integer(env, 'WORKER_PROCESSES', 1, MAX_PROCESSES);

/** HTTP requests one process handles at once; Infinity when not limited. */
export const maxConcurrency = (env: Env): number => integer(env, 'WORKER_MAX_CONCURRENCY', Infinity, 100_000);
