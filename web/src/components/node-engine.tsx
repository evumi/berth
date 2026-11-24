import { useT } from '@/i18n'
import type { BerthNode } from '@/lib/types'
import { nodeEngineLabel } from '@/lib/node-engine'
import { Badge } from './ui/badge'
import { Tooltip } from './ui/menu'

/** The node's container engine and version ("Podman 6.1.3"), with what the engine changes for the node. */
export function EngineBadge({ n }: { n: Pick<BerthNode, 'container_engine' | 'engine_version'> }) {
  const t = useT()
  const label = nodeEngineLabel(n)
  // Nothing to say for an older panel that does not report an engine.
  if (!label) return null
  return (
    <Tooltip content={t.nodes.engineHint[n.container_engine] ?? t.nodes.engineOther}>
      <Badge tone="outline" tabIndex={0} data-testid="node-engine" data-engine={n.container_engine}>
        {label}
      </Badge>
    </Tooltip>
  )
}
