/** State lives only in one running project/environment process and is lost on restart. */
export interface WorkerRuntime {
  readonly state: Map<string, unknown>;
  readonly startedAt: Date;
}

/** A fresh context and state map are created for each HTTP request. */
export interface FunctionContext {
  readonly request: Request & { readonly params: Record<string, string> };
  readonly params: Record<string, string>;
  readonly query: URLSearchParams;
  readonly state: Map<string, unknown>;
  readonly runtime: WorkerRuntime;
}

export type FunctionHandler = (context: FunctionContext) => unknown | Promise<unknown>;
/** May be called once. Direct imports between functions do not re-enter interception. */
export type Next = (context?: FunctionContext) => Promise<Response>;
export type Interceptor = (context: FunctionContext, next: Next) => unknown | Promise<unknown>;
export interface WorkerLifecycle {
  default?: Interceptor;
  onStart?(runtime: WorkerRuntime): unknown | Promise<unknown>;
  onStop?(runtime: WorkerRuntime): unknown | Promise<unknown>;
  onError?(error: unknown, context: FunctionContext): unknown | Promise<unknown>;
}
