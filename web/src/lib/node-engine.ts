import type { BerthNode } from './types'

// Product names, the same in every locale.
const engineNames: Record<string, string> = { docker: 'Docker', podman: 'Podman' }

/** "Docker" / "Podman"; an unknown engine keeps its own name. */
export const engineName = (engine: string): string => engineNames[engine] ?? engine

/** "Docker · Podman": the distinct engines of a region's nodes, sorted; "" when the panel reports none. */
export function enginesLabel(engines: readonly string[] | undefined): string {
  return [...new Set(engines ?? [])].filter(Boolean).sort().map(engineName).join(' · ')
}

/** "Docker 29.5.2" / "Podman 6.1.3"; the name alone without a version, "" without an engine (older panel). */
export function nodeEngineLabel(n: Pick<BerthNode, 'container_engine' | 'engine_version'>): string {
  const engine = n.container_engine
  if (!engine) return ''
  const name = engineName(engine)
  return n.engine_version ? `${name} ${n.engine_version}` : name
}
