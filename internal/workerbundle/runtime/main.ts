import { maxConcurrency, processCount } from './settings';
import { supervise } from './supervisor';

// The usual single process runs the Worker directly. A supervisor never imports tenant modules:
// their top-level code runs only in the processes that serve requests.
const count = processCount(Bun.env);
maxConcurrency(Bun.env); // A typo is reported once here, not by every process.
if (count === 1) await import('./runner');
else supervise(count);
