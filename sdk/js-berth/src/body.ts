import { BerthError } from './errors.js';
import { fromBase64, toBase64 } from './util.js';

/** How a message body travels: a JSON value, a string, or bytes (base64 on the wire). */
export type ContentType = 'json' | 'text' | 'bytes';

const isBytes = (v: unknown): v is Uint8Array | ArrayBuffer => v instanceof Uint8Array || v instanceof ArrayBuffer;

/** body + content_type for the wire. Bytes bodies are sent as bytes whatever contentType says. */
export function encodeBody(body: unknown, contentType?: ContentType): { body: unknown; content_type?: ContentType } {
  if (isBytes(body)) return { body: toBase64(body instanceof Uint8Array ? body : new Uint8Array(body)), content_type: 'bytes' };
  if (body === undefined) throw new BerthError('bad_request', 'body is required');
  switch (contentType) {
    case undefined:
    case 'json':
      return contentType ? { body, content_type: 'json' } : { body };
    case 'text':
      if (typeof body !== 'string') throw new BerthError('bad_request', 'contentType "text" needs a string body');
      return { body, content_type: 'text' };
    case 'bytes':
      throw new BerthError('bad_request', 'contentType "bytes" needs a Uint8Array or ArrayBuffer body');
    default:
      throw new BerthError('bad_request', `unsupported contentType ${JSON.stringify(contentType)}`);
  }
}

/** The body as the app sees it: JSON value, string, or Uint8Array. */
export function decodeBody(body: unknown, contentType: string | undefined): unknown {
  if (contentType !== 'bytes') return body;
  if (typeof body !== 'string') throw new BerthError('invalid_response', 'bytes body is not a base64 string');
  return fromBase64(body);
}
