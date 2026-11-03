import { describe, expect, it } from 'vitest'
import { edgeCacheOutOfRange, formatBytes, hitRate, validPurgePrefix } from './edge-cache'

describe('edge cache helpers', () => {
  it('hit rate counts stale and revalidated as hits', () => {
    expect(hitRate({ hits: 0, misses: 0, stale: 0, revalidated: 0 })).toBeNull()
    expect(hitRate({ hits: 7, misses: 3, stale: 0, revalidated: 0 })).toBe(70)
    expect(hitRate({ hits: 1, misses: 1, stale: 1, revalidated: 1 })).toBe(75)
    expect(hitRate({ hits: 2, misses: 1, stale: 0, revalidated: 0 })).toBe(66.7)
  })
  it('formats bytes', () => {
    expect(formatBytes(0)).toBe('0 B')
    expect(formatBytes(512)).toBe('512 B')
    expect(formatBytes(1536)).toBe('1.5 KiB')
    expect(formatBytes(5 * 1024 * 1024)).toBe('5.0 MiB')
    expect(formatBytes(-1)).toBe('0 B')
  })
  it('validates purge prefixes like the server', () => {
    expect(validPurgePrefix('')).toBe(true)
    expect(validPurgePrefix('/img/')).toBe(true)
    expect(validPurgePrefix('img/')).toBe(false)
    expect(validPurgePrefix('/a?b')).toBe(false)
    expect(validPurgePrefix('/a#b')).toBe(false)
    expect(validPurgePrefix('/' + 'x'.repeat(512))).toBe(false)
  })
  it('bounds mirror the server', () => {
    expect(edgeCacheOutOfRange('memory_mb', 15)).toBe(true)
    expect(edgeCacheOutOfRange('memory_mb', 256)).toBe(false)
    expect(edgeCacheOutOfRange('disk_mb', 0)).toBe(false)
    expect(edgeCacheOutOfRange('max_object_mb', 1.5)).toBe(true)
  })
})
