import { describe, expect, it } from 'vitest'
import { projectCanvasMessages } from './project-canvas'

function collectKeys(obj: unknown, prefix = ''): string[] {
  if (!obj || typeof obj !== 'object') return [prefix]
  const out: string[] = []
  for (const [k, v] of Object.entries(obj as Record<string, unknown>)) {
    const next = prefix ? `${prefix}.${k}` : k
    if (v && typeof v === 'object') out.push(...collectKeys(v, next))
    else out.push(next)
  }
  return out.sort()
}

describe('projectCanvasMessages parity', () => {
  it('keeps en and zh keys identical', () => {
    expect(collectKeys(projectCanvasMessages.zh)).toEqual(collectKeys(projectCanvasMessages.en))
  })
})
