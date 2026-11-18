import type { BerthNode } from './types'

// Product names, the same in every locale.
const engineNames: Record<string, string> = { docker: 'Docker', podman: 'Podman' }

/** "Docker 29.5.2" / "Podman 6.1.3"; the name alone without a version, "" without an engine (older panel). */
export function nodeEngineLabel(n: Pick<BerthNode, 'container_engine' | 'engine_version'>): string {
  const engine = n.container_engine
  if (!engine) return ''
  const name = engineNames[engine] ?? engine
  return n.engine_version ? `${name} ${n.engine_version}` : name
}
