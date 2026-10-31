import type { BerthNode, OfflineState } from './types'

export const NODE_POLL_IDLE_MS = 15_000
export const NODE_POLL_MOVING_MS = 3_000

/** Taking a node offline requires typing its exact name. A node without a name never matches. */
export function confirmMatches(typed: string, name: string): boolean {
  return name !== '' && typed === name
}

export function canTakeOffline(state: OfflineState | '' | undefined): boolean {
  return state !== 'moving' && state !== 'offline'
}

export function canBringOnline(state: OfflineState | '' | undefined): boolean {
  return state === 'offline' || state === 'failed'
}

export interface OfflineBadge {
  key: OfflineState
  tone: 'progress' | 'danger' | 'neutral'
}

export function offlineBadge(state: OfflineState | '' | undefined): OfflineBadge | null {
  switch (state) {
    case 'moving':
      return { key: 'moving', tone: 'progress' }
    case 'failed':
      return { key: 'failed', tone: 'danger' }
    case 'offline':
      return { key: 'offline', tone: 'neutral' }
    default:
      return null
  }
}

/** Polls quickly while any node is moving services off, so progress shows without a reload. */
export function nodesPollInterval(nodes: Pick<BerthNode, 'offline_state'>[] | undefined): number {
  return nodes?.some((n) => n.offline_state === 'moving') ? NODE_POLL_MOVING_MS : NODE_POLL_IDLE_MS
}
