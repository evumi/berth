export type JSONScalar = string | number | boolean | null;
export type JSONValue = JSONScalar | JSONValue[] | { [key: string]: JSONValue };
export const MAX_DOCUMENT_BYTES = 1024 * 1024;

const utf8 = new TextEncoder();

export class DocumentError extends Error {
  constructor(public readonly code: 'invalid_input' | 'database_error' | 'invalid_data', message: string) {
    super(message);
    this.name = 'DocumentError';
  }
}

export function invalid(message: string): never {
  throw new DocumentError('invalid_input', message);
}

// Read descriptors rather than properties: validation must not execute getters/toJSON.
export function entries(value: unknown, label = 'object'): [string, unknown][] {
  if (value === null || typeof value !== 'object' || Array.isArray(value) ||
      ![Object.prototype, null].includes(Object.getPrototypeOf(value))) invalid(`${label} must be a plain object`);
  return Reflect.ownKeys(value).map(key => {
    const desc = Object.getOwnPropertyDescriptor(value, key)!;
    if (typeof key !== 'string' || !desc.enumerable || !('value' in desc)) invalid(`${label} must contain enumerable data properties only`);
    return [key, desc.value];
  });
}

export function validateJSON(value: unknown, ancestors = new Set<object>(), depth = 0): asserts value is JSONValue {
  if (depth > 32) invalid('JSON nesting exceeds 32 levels');
  if (value === null || typeof value === 'string' || typeof value === 'boolean') return;
  if (typeof value === 'number') {
    if (!Number.isFinite(value)) invalid('JSON numbers must be finite');
    return;
  }
  if (typeof value !== 'object') invalid('Value is not JSON');
  if (ancestors.has(value)) invalid('JSON must not contain cycles');
  ancestors.add(value);
  if (Array.isArray(value)) {
    if (Object.getPrototypeOf(value) !== Array.prototype || Reflect.ownKeys(value).length !== value.length + 1) invalid('JSON arrays must not contain holes or extra properties');
    for (let i = 0; i < value.length; i++) {
      const desc = Object.getOwnPropertyDescriptor(value, String(i));
      if (!desc || !('value' in desc) || !desc.enumerable) invalid('JSON arrays must contain data values');
      validateJSON(desc.value, ancestors, depth + 1);
    }
  } else {
    for (const [, child] of entries(value, 'JSON object')) validateJSON(child, ancestors, depth + 1);
  }
  ancestors.delete(value);
}

/** Serializes an already-validated JSON value and checks the 1 MiB UTF-8 byte limit. */
export function serializeValidatedJSON(value: unknown): string {
  const text = JSON.stringify(value);
  // Every UTF-16 code unit encodes to at most 3 UTF-8 bytes, so length * 3 <= MAX_DOCUMENT_BYTES
  // guarantees the UTF-8 byte size fits without allocating a TextEncoder buffer.
  if (text.length * 3 > MAX_DOCUMENT_BYTES && utf8.encode(text).byteLength > MAX_DOCUMENT_BYTES) {
    invalid('Document exceeds 1 MiB');
  }
  return text;
}

export function jsonText(value: unknown): string {
  validateJSON(value);
  return serializeValidatedJSON(value);
}

export function scalar(value: unknown): asserts value is JSONScalar {
  if (value !== null && typeof value !== 'string' && typeof value !== 'boolean' && typeof value !== 'number') invalid('Query operands must be JSON scalars');
  if (typeof value === 'number' && !Number.isFinite(value)) invalid('Query numbers must be finite');
  if (typeof value === 'string' && value.length > MAX_DOCUMENT_BYTES) invalid('Query string is too large');
}
