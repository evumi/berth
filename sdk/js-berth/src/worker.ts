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
  /**
   * Keeps background work alive after the response. A stopping Worker waits for it within its
   * 8 second shutdown limit; a failure is logged. Use a queue for work that must not be lost.
   */
  readonly waitUntil: (promise: Promise<unknown>) => void;
  /**
   * Turns this request into a WebSocket and returns the response to hand back. Check the user
   * and the Origin header first: browsers send cookies with WebSocket requests from any site.
   */
  readonly upgradeWebSocket: UpgradeWebSocket;
}

/** The server side of one WebSocket connection. */
export interface WorkerSocket {
  /** False when the message was not sent because the connection is closed or its queue is full. */
  send(data: string | ArrayBuffer | ArrayBufferView): boolean;
  close(code?: number, reason?: string): void;
  /** As in browsers: 1 open, 2 closing, 3 closed. */
  readonly readyState: number;
  /** Bytes queued for a client that reads slowly. It is disconnected above 1 MiB. */
  readonly bufferedAmount: number;
}

/** A handler that throws or rejects closes the connection with code 1011. */
export interface WorkerSocketHandlers {
  open?(socket: WorkerSocket): unknown | Promise<unknown>;
  /** Text arrives as a string, binary data as bytes. At most 1 MiB per message. */
  message?(socket: WorkerSocket, data: string | Uint8Array): unknown | Promise<unknown>;
  close?(socket: WorkerSocket, code: number, reason: string): unknown | Promise<unknown>;
}

export type UpgradeWebSocket = (handlers: WorkerSocketHandlers, options?: { headers?: HeadersInit }) => Response;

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
