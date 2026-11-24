import { Dot, Segmented } from './common'
import { Spinner } from './ui/button'
import { useT } from '@/i18n'
import type { ProjectValkey } from '@/lib/types'
import { cellKey, cellsOf } from '@/lib/valkey-cells'

const tone = { none: 'neutral', provisioning: 'progress', ready: 'ok', failed: 'danger', deleting: 'warn' } as const

/**
 * The region of a regional project's KV store or queues: one segment per cell, the home cell
 * first. The value is the `?region=` key ('' is the home cell). `loading` shows a spinner while
 * the next cell's data arrives; the previous cell's stays on screen.
 */
export function RegionSwitcher({
  valkey,
  value,
  onChange,
  label,
  loading,
}: {
  valkey: ProjectValkey
  value: string
  onChange: (region: string) => void
  label: string
  loading?: boolean
}) {
  const t = useT()
  const cells = cellsOf(valkey)
  return (
    <div className="flex items-center gap-2" data-testid="region-switcher">
      {loading && <Spinner className="text-description" />}
      <Segmented
        size="sm"
        aria-label={label}
        value={value}
        onChange={onChange}
        options={cells.map((c) => ({
          value: cellKey(c),
          label: (
            <>
              <span className="font-mono">{c.region || t.kvCells.home}</span>
              {c.status !== 'ready' && <Dot tone={tone[c.status]} pulse={c.status === 'provisioning'} />}
            </>
          ),
        }))}
      />
    </div>
  )
}
