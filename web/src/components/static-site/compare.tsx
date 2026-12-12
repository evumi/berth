import * as React from 'react'
import { useInfiniteQuery, useQuery } from '@tanstack/react-query'
import { GitCompareArrows } from 'lucide-react'
import { fmtDateTime, useLang, useT } from '@/i18n'
import { useArtifacts } from '@/i18n/artifacts'
import { api } from '@/lib/api'
import type { ArtifactDiff, ArtifactDiffFile, Deployment } from '@/lib/types'
import { cn, fmtBytes } from '@/lib/utils'
import { fencedLanguage } from '@/lib/highlight/types'
import { useServiceEnv } from '../service-ctx'
import { ErrorState, Segmented } from '../common'
import { CodeDiff, useWideDiff } from '../code-diff'
import { Button } from '../ui/button'
import { Dialog, DialogContent } from '../ui/dialog'
import { Field, NativeSelect } from '../ui/input'
import { Callout, Skeleton } from '../ui/feedback'
import { useSnapshotText } from './artifact-preview'

export function CompareVersions({ deployment }: { deployment?: Deployment }) {
  const a = useArtifacts()
  const [open, setOpen] = React.useState(false)
  return (
    <>
      <Button variant="outline" onClick={() => setOpen(true)}>
        <GitCompareArrows />
        {a.compare}
      </Button>
      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent title={a.compare} className="sm:max-w-[1120px] sm:top-[6vh] sm:max-h-[88vh]">
          {open && <ChooseVersions deployment={deployment} />}
        </DialogContent>
      </Dialog>
    </>
  )
}

function ChooseVersions({ deployment }: { deployment?: Deployment }) {
  const a = useArtifacts()
  const t = useT()
  const lang = useLang()
  const { org, svc } = useServiceEnv()
  const [pair, setPair] = React.useState<{ from: string; to: string }>()
  const list = useInfiniteQuery({
    queryKey: ['org', org, 'service', svc.id, 'static-history'],
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam }) => api.deploymentPage(org, svc.id, { before: pageParam, limit: 100 }),
    getNextPageParam: (page) => page.next || undefined,
  })
  if (list.isPending) return <Skeleton className="h-40" />
  if (list.error) return <ErrorState error={list.error} onRetry={() => void list.refetch()} />
  const versions = list.data.pages.flatMap((page) => page.items).filter((d) => d.static_bundle_id)
  if (deployment && !versions.some((d) => d.id === deployment.id)) versions.unshift(deployment)
  const to = pair?.to ?? deployment?.id ?? versions[0]?.id ?? ''
  const from =
    pair?.from ||
    versions[versions.findIndex((v) => v.id === to) + 1]?.id ||
    versions.find((v) => v.id !== to)?.id ||
    ''
  return (
    <div className="flex min-w-0 flex-col gap-4">
      <div className="grid min-w-0 gap-3 md:grid-cols-2">
        {(['from', 'to'] as const).map((key) => {
          const label = key === 'from' ? a.before : a.after
          return (
            <Field label={label} htmlFor={'compare-' + key} key={key}>
              <NativeSelect
                id={'compare-' + key}
                aria-label={label}
                value={key === 'from' ? from : to}
                onChange={(e) => setPair({ from, to, [key]: e.target.value })}
                disabled={!versions.length}
              >
                {versions.map((d) => (
                  <option key={d.id} value={d.id}>
                    {fmtDateTime(lang, d.created_at)} · {d.id.slice(-8)} {d.commit_message}
                  </option>
                ))}
              </NativeSelect>
            </Field>
          )
        })}
      </div>
      {list.hasNextPage && (
        <Button
          size="sm"
          className="self-start"
          loading={list.isFetchingNextPage}
          onClick={() => void list.fetchNextPage()}
        >
          {t.staticSite.workbench.more}
        </Button>
      )}
      {from && to && from !== to ? (
        <Changes key={from + to} {...{ org, service: svc.id, from, to }} />
      ) : (
        <Callout>{a.needTwo}</Callout>
      )}
    </div>
  )
}

type Pair = { org: string; from: string; to: string }
function Changes({ org, service, from, to }: Pair & { service: string }) {
  const a = useArtifacts()
  const wide = useWideDiff()
  const [layout, setLayout] = React.useState<'split' | 'stacked'>('split')
  const [selected, setSelected] = React.useState<ArtifactDiffFile>()
  const diff = useQuery({
    queryKey: ['org', org, 'service', service, 'static-diff', from, to],
    queryFn: () => api.staticDiff(org, service, from, to),
    staleTime: Infinity,
  })
  if (diff.isPending) return <Skeleton className="h-60" />
  if (diff.error) return <ErrorState error={diff.error} onRetry={() => void diff.refetch()} />
  const data = diff.data
  const entry = selected ?? data.modified[0] ?? data.added[0] ?? data.removed[0]
  return (
    <div className="grid min-w-0 gap-4 md:grid-cols-[13rem_minmax(0,1fr)]">
      <div className="max-h-48 overflow-y-auto rounded-lg border border-border-light p-2 md:max-h-[52vh]">
        {(['modified', 'added', 'removed', 'unchanged'] as const).map((group) => (
          <ChangeGroup key={group} {...{ group, data, entry }} onSelect={setSelected} />
        ))}
      </div>
      <div className="flex min-w-0 flex-col gap-3">
        {entry ? (
          <>
            <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
              <h3 className="min-w-0 flex-1 font-mono text-sm text-title [overflow-wrap:anywhere]">{entry.path}</h3>
              {wide && (
                <Segmented
                  value={layout}
                  onChange={setLayout}
                  aria-label={a.compare}
                  size="sm"
                  options={[
                    { value: 'split', label: a.split },
                    { value: 'stacked', label: a.stacked },
                  ]}
                />
              )}
            </div>
            {entry.before_sha256 && entry.before_sha256 === entry.after_sha256 ? (
              <Callout>{a.unchanged}</Callout>
            ) : entry.text ? (
              <FileDiff {...{ org, from, to, entry, layout }} />
            ) : (
              <Callout>{a.noText}</Callout>
            )}
          </>
        ) : (
          <Callout>{a.unchanged}</Callout>
        )}
      </div>
    </div>
  )
}

function ChangeGroup({
  group,
  data,
  entry,
  onSelect,
}: {
  group: keyof ArtifactDiff
  data: ArtifactDiff
  entry?: ArtifactDiffFile
  onSelect: (item: ArtifactDiffFile) => void
}) {
  const a = useArtifacts()
  const w = useT().staticSite.workbench
  const [limit, setLimit] = React.useState(100)
  const [open, setOpen] = React.useState(group !== 'unchanged')
  const files = data[group]
  return (
    <details open={open} onToggle={(e) => setOpen(e.currentTarget.open)}>
      <summary className="cursor-pointer rounded-md px-2 py-2 text-sm font-medium text-subtitle hover:bg-tertiary-hover">
        {a[group]} · {files.length}
      </summary>
      {open &&
        files.slice(0, limit).map((file) => (
          <button
            key={file.path}
            type="button"
            aria-pressed={file.path === entry?.path}
            onClick={() => onSelect(file)}
            className={cn(
              'block w-full rounded-md px-2 py-2 text-left text-sm hover:bg-tertiary-hover',
              file.path === entry?.path && 'bg-fill-weak',
            )}
          >
            <span className="block truncate font-mono text-title" title={file.path}>
              {file.path}
            </span>
            <span
              className="block text-xs tabular-nums text-description"
              title={[file.before_sha256, file.after_sha256].filter(Boolean).join(' → ')}
            >
              {file.before_size == null ? '—' : fmtBytes(file.before_size)} →{' '}
              {file.after_size == null ? '—' : fmtBytes(file.after_size)}
            </span>
          </button>
        ))}
      {files.length > limit && (
        <Button size="sm" variant="ghost" onClick={() => setLimit((l) => l + 100)}>
          {w.more}
        </Button>
      )}
    </details>
  )
}

function FileDiff({ org, from, to, entry, layout }: Pair & { entry: ArtifactDiffFile; layout: 'split' | 'stacked' }) {
  const a = useArtifacts()
  const before = useSnapshotText(org, from, entry.path, !!entry.before_sha256)
  const after = useSnapshotText(org, to, entry.path, !!entry.after_sha256)
  if (before.error || after.error) return <Callout>{a.noText}</Callout>
  if (before.isLoading || after.isLoading) return <Skeleton className="h-60" />
  return (
    <div className="max-h-[52vh] overflow-y-auto">
      <CodeDiff
        before={before.data ?? ''}
        after={after.data ?? ''}
        beforeLabel={from.slice(-8)}
        afterLabel={to.slice(-8)}
        layout={layout}
        wrap
        testId="artifact-diff"
        language={fencedLanguage(entry.path.split('.').at(-1))}
      />
    </div>
  )
}
