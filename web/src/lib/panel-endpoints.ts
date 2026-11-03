import type { MeshControl, PanelEndpointNodeStatus } from './types'

export const MAX_PANEL_ENDPOINTS = 8

/** host:port with a DNS name, an IPv4 address or a bracketed IPv6 address, and a port from 1 to 65535.
 * Host characters match what the panel accepts (agentsrv shellSafe). */
export function isValidPanelEndpoint(value: string): boolean {
  const m = /^(\[[0-9a-fA-F:.]+\]|[A-Za-z0-9._-]+):(\d{1,5})$/.exec(value)
  if (!m) return false
  const port = Number(m[2])
  return port >= 1 && port <= 65535
}

export function sameEndpoints(a: string[] | null | undefined, b: string[] | null | undefined): boolean {
  // Older panels serialize an agent's empty protobuf endpoint list as null.
  const left = a ?? []
  const right = b ?? []
  return left.length === right.length && left.every((v, i) => v === right[i])
}

export type AgentEndpointState = 'current' | 'outdated' | 'unsupported'

export function agentEndpointState(list: string[], node: PanelEndpointNodeStatus): AgentEndpointState {
  if (!node.supported) return 'unsupported'
  return sameEndpoints(list, node.endpoints) ? 'current' : 'outdated'
}

export type MeshControlState = 'none' | 'unknown' | 'known'

/** none: no mesh. unknown: a mesh, but the panel host is not a member, so control streams stay
 * public. known: agents in the mesh move their stream to the address. */
export function meshControlState(m: MeshControl | undefined): MeshControlState {
  if (!m?.configured) return 'none'
  return m.address ? 'known' : 'unknown'
}
