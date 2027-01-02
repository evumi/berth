import * as React from 'react'
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useParams } from '@tanstack/react-router'
import { Plus } from 'lucide-react'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { ApiError, type BlockProblem } from '@/lib/api'
import { q as queries } from '@/lib/queries'
import {
  WAF_MAX_BLOCK_MINUTES, blockActive, blockReason, listActiveBlocks, ipv6Prefix64, wafBlocksAPI,
  type WAFBlockOwner, type WAFBlockScope, type WAFIPBlock, type WAFIPBlockInput,
} from '@/lib/waf-ip-blocks'
import type { WAFDetectionNode } from '@/lib/waf-detection'
import { ErrorState } from './common'
import { ConfirmDialog } from './confirm'
import { useMe } from './shell'
import { toastError } from './toast-error'
import { Button } from './ui/button'
import { DataTable, columnHelper } from './ui/data-table'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, Skeleton, toast } from './ui/feedback'
import { Field, Input, NativeSelect } from './ui/input'
import { Pagination } from './ui/pagination'
import { Tooltip } from './ui/menu'

const useBlockText = () => useT().extensions.waf.detection.blocks

/** A node's name, or undefined for those who cannot read the node list (it is the platform admins'). */
export function useNodeName() {
  const admin = !!useMe().platform_admin
  const nodes = useQuery({ ...queries.nodes(), enabled: admin })
  return (id: string) => (admin ? nodes.data?.items.find((n) => n.id === id)?.name || id : undefined)
}

/** Several nodes in words: their names, or how many they are. */
export function useNodeList() {
  const name = useNodeName(), t = useBlockText()
  return (ids: string[]) => {
    if (!ids.length) return ''
    const names = ids.map(name)
    return names.every(Boolean) ? names.join(', ') : t.nodeCount(ids.length)
  }
}

/** What the nodes say about the list, by name. */
export function NodeNotes({ nodes }: { nodes: WAFDetectionNode[] }) {
  const t = useT().extensions.waf.detection.nodes
  const nodeList = useNodeList()
  const named = (state: WAFDetectionNode['state']) => nodeList(nodes.filter((n) => n.state === state).map((n) => n.node))
  const notes = [
    { state: 'unsupported', tone: 'danger', title: t.unsupportedTitle, body: t.unsupported },
    { state: 'offline', tone: 'warn', title: t.offlineTitle, body: t.offline },
    { state: 'partial', tone: 'danger', title: t.partialTitle, body: t.partial },
    { state: 'routes', tone: 'warn', title: t.routesTitle, body: t.routes },
    { state: 'unsaved', tone: 'warn', title: t.unsavedTitle, body: t.unsaved },
    { state: 'unverified', tone: 'info', title: t.unverifiedTitle, body: t.unverified },
    { state: 'syncing', tone: 'info', title: t.syncingTitle, body: t.syncing },
  ] as const
  return <>{notes.map((n) => { const names = named(n.state); return names && <Callout key={n.state} tone={n.tone}><span className="font-medium">{n.title(names)}</span>{t.sep}{n.body}</Callout> })}</>
}

/** The entries in force. The nodes say which of them can enforce them. */
export function useActiveBlocks(owner: WAFBlockOwner) {
  return useQuery({
    queryKey: ['waf-ip-blocks', owner?.org ?? '', owner?.project ?? ''],
    queryFn: () => listActiveBlocks(owner),
    refetchInterval: 10000,
  })
}

// ---------- the dialog ----------

export type BlockPrefill = { address?: string; scope?: WAFBlockScope; environmentId?: string; reason?: string }

const PRESETS = { m15: 15, h1: 60, h24: 1440 } as const
type Duration = keyof typeof PRESETS | 'custom' | 'permanent'
const UNITS = { minutes: 1, hours: 60, days: 1440 } as const

type ProjectScope = { environments: { id: string; name: string }[] }

/** Block an address. Without a project scope it is the platform's list, which has no scope to choose. */
export function BlockDialog({ open, onOpenChange, owner, project, isOwner = true, prefill }: {
  open: boolean; onOpenChange: (v: boolean) => void; owner: WAFBlockOwner; project?: ProjectScope; isOwner?: boolean; prefill?: BlockPrefill
}) {
  return <Dialog open={open} onOpenChange={onOpenChange}>
    {open && <BlockForm owner={owner} project={project} isOwner={isOwner} prefill={prefill} onDone={() => onOpenChange(false)} />}
  </Dialog>
}

function BlockForm({ owner, project, isOwner, prefill, onDone }: { owner: WAFBlockOwner; project?: ProjectScope; isOwner: boolean; prefill?: BlockPrefill; onDone: () => void }) {
  const T = useT(), t = useBlockText(), d = T.extensions.waf.detection, qc = useQueryClient(), nodeList = useNodeList()
  const [address, setAddress] = React.useState(prefill?.address ?? '')
  const [scope, setScope] = React.useState<WAFBlockScope>(prefill?.scope ?? 'project')
  const [chosenEnv, setEnv] = React.useState(prefill?.environmentId ?? '')
  const [duration, setDuration] = React.useState<Duration>('h1')
  const [amount, setAmount] = React.useState('7')
  const [unit, setUnit] = React.useState<keyof typeof UNITS>('days')
  const [reason, setReason] = React.useState(prefill?.reason ?? '')
  const [touched, setTouched] = React.useState(false)
  const [problems, setProblems] = React.useState<{ refused: boolean; list: BlockProblem[] } | null>(null)
  const [error, setError] = React.useState('')
  // An answer is about what was sent: any change makes it stale.
  const edit = <V,>(set: (v: V) => void) => (v: V) => { set(v); setProblems(null); setError('') }

  const env = project?.environments.find((e) => e.id === chosenEnv) ?? project?.environments[0]
  const minutes = duration === 'custom' ? Number(amount) * UNITS[unit] : duration === 'permanent' ? 0 : PRESETS[duration]
  const badAmount = duration === 'custom' && (!/^\d+$/.test(amount.trim()) || minutes < 1 || minutes > WAF_MAX_BLOCK_MINUTES)
  const wide64 = ipv6Prefix64(address)
  // The server counts bytes, so a character limit on the field would not do.
  const longReason = blockReason(reason.trim()) !== reason.trim()

  const save = useMutation({
    mutationFn: (body: WAFIPBlockInput) => wafBlocksAPI.create(owner, body),
    onSuccess: (b) => {
      const notes = [
        b.pending_nodes?.length ? t.pending(nodeList(b.pending_nodes)) : '',
        b.unsupported_nodes?.length ? t.unsupported(nodeList(b.unsupported_nodes)) : '',
        b.unverified_nodes?.length ? t.unverified(nodeList(b.unverified_nodes)) : '',
      ].filter(Boolean)
      toast([t.done(b.address), ...notes].join(' · '), b.unsupported_nodes?.length ? 'info' : undefined)
      void qc.invalidateQueries({ queryKey: ['waf-ip-blocks'] })
      onDone()
    },
    onError: (e) => {
      if (e instanceof ApiError && (e.code === 'ip_block_confirm' || e.code === 'ip_block_refused')) setProblems({ refused: e.code === 'ip_block_refused', list: e.problems ?? [] })
      else if (e instanceof ApiError && e.status === 422 && e.field === 'address') setError(t.addressInvalid)
      else if (e instanceof ApiError && e.code === 'ip_block_limit') setError(t.full)
      else if (e instanceof ApiError && e.status === 409) setError(t.exists)
      else toastError(T, e)
    },
  })

  const submit = (e: React.FormEvent) => {
    e.preventDefault()
    setTouched(true)
    if (!address.trim() || badAmount || longReason || problems?.refused || save.isPending) return
    setError('')
    save.mutate({
      address: address.trim(), reason: reason.trim(),
      ...(project ? { scope, ...(scope === 'environment' ? { environment_id: env?.id } : {}) } : {}),
      ...(duration === 'permanent' ? { permanent: true } : { duration_minutes: minutes }),
      ...(problems ? { confirm: true } : {}),
    })
  }

  const problemText = (p: BlockProblem) => (p.kind === 'allow_list' ? t.problems[p.hard ? 'allowAll' : 'allowPart'] : t.problems[p.kind])?.(p.value ?? '') ?? p.kind
  const formId = 'waf-block-form'
  return <DialogContent title={t.title} description={project ? t.description : t.platformDescription}
    footer={<>
      <Button type="button" onClick={onDone}>{T.common.cancel}</Button>
      <Button type="submit" form={formId} variant={problems && !problems.refused ? 'danger' : 'primary'} loading={save.isPending} disabled={problems?.refused}>{problems && !problems.refused ? t.submitAnyway : t.submit}</Button>
    </>}>
    <form id={formId} noValidate onSubmit={submit} className="flex flex-col gap-4 pt-1">
      <Field label={t.address} htmlFor="waf-block-address" error={error || (touched && !address.trim() ? t.addressRequired : undefined)} hint={t.addressHint}>
        <Input id="waf-block-address" className="font-mono" autoComplete="off" spellCheck={false} placeholder="203.0.113.7" aria-invalid={!!error || undefined} value={address} onChange={(e) => edit(setAddress)(e.target.value)} />
        {wide64 && <Button type="button" variant="link" className="self-start text-sm" onClick={() => edit(setAddress)(wide64)}>{t.useWide64}</Button>}
      </Field>
      <div className="grid gap-4 sm:grid-cols-2">
        {project && <Field label={t.scope} htmlFor="waf-block-scope">
          <NativeSelect id="waf-block-scope" value={scope} onChange={(e) => edit(setScope)(e.target.value as WAFBlockScope)}>
            <option value="environment">{d.environment}</option>
            <option value="project">{d.scopes.project}</option>
            <option value="organization" disabled={!isOwner}>{d.scopes.organization}</option>
          </NativeSelect>
        </Field>}
        {project && scope === 'environment' && <Field label={t.environment} htmlFor="waf-block-env">
          <NativeSelect id="waf-block-env" value={env?.id ?? ''} onChange={(e) => edit(setEnv)(e.target.value)}>
            {project.environments.map((e) => <option key={e.id} value={e.id}>{e.name}</option>)}
          </NativeSelect>
        </Field>}
        <Field label={t.duration} htmlFor="waf-block-duration">
          <NativeSelect id="waf-block-duration" value={duration} onChange={(e) => edit(setDuration)(e.target.value as Duration)}>
            {(['m15', 'h1', 'h24', 'custom', 'permanent'] as const).map((k) => <option key={k} value={k} disabled={k === 'permanent' && !isOwner}>{t.durations[k]}</option>)}
          </NativeSelect>
        </Field>
        {duration === 'custom' && <Field label={t.customLength} htmlFor="waf-block-amount" error={badAmount ? t.customRange : undefined}>
          <div className="flex gap-2">
            <Input id="waf-block-amount" inputMode="numeric" className="font-mono" aria-invalid={badAmount || undefined} value={amount} onChange={(e) => edit(setAmount)(e.target.value)} />
            <NativeSelect aria-label={t.unit} className="w-28 shrink-0" value={unit} onChange={(e) => edit(setUnit)(e.target.value as keyof typeof UNITS)}>
              {(Object.keys(UNITS) as (keyof typeof UNITS)[]).map((k) => <option key={k} value={k}>{t.units[k]}</option>)}
            </NativeSelect>
          </div>
        </Field>}
      </div>
      {!isOwner && <p className="-mt-2 font-desc text-xs text-description">{t.ownerOnly}</p>}
      <Field label={t.reason} htmlFor="waf-block-reason" hint={t.reasonHint} error={longReason ? t.reasonTooLong : undefined}>
        <Input id="waf-block-reason" aria-invalid={longReason || undefined} value={reason} onChange={(e) => edit(setReason)(e.target.value)} />
      </Field>
      {problems && <Callout tone={problems.refused ? 'danger' : 'warn'}>
        <p className="font-medium">{problems.refused ? t.refused : t.warning}</p>
        {/* A refusal is explained by what refuses; the rest would only distract from it. */}
        <ul className="mt-1 flex list-disc flex-col gap-1 pl-4">{problems.list.filter((p) => p.hard || !problems.refused).map((p) => <li key={p.kind} className="break-words">{problemText(p)}</li>)}</ul>
      </Callout>}
    </form>
  </DialogContent>
}

// ---------- the list ----------

/** One thing that is (or was) kept out, by hand or by detection. */
export type BlockRow = {
  id: string
  address: string
  /** Source and scope, under the address. */
  meta: string
  reason: string
  /** Time left, "permanent", or how it ended. */
  left: string
  refused: number
  onOpen: () => void
  /** Absent: no action column entry. */
  onLift?: () => void
  /** Why it cannot be lifted by this person. */
  locked?: string
}

const rowCol = columnHelper<BlockRow>()

export function BlockTable({ rows, actions, ended }: { rows: BlockRow[]; actions: boolean; ended?: boolean }) {
  const T = useT(), t = useBlockText(), d = T.extensions.waf.detection
  const columns = [
    rowCol.accessor('address', { header: d.columns.client, cell: (c) => <div className="min-w-0">
      {/* The button makes the row's detail reachable by keyboard; the whole row opens it by pointer. */}
      <Button type="button" variant="link" className="h-auto whitespace-normal break-all text-left font-mono text-sm no-underline hover:underline">{c.getValue()}</Button>
      <div className="font-desc text-xs text-description">{c.row.original.meta}<span className="sm:hidden"> · {c.row.original.left}</span></div>
    </div> }),
    rowCol.accessor('reason', { header: d.columns.reason, cell: (c) => <span className="block max-w-[220px] truncate text-sm text-body lg:max-w-[360px]">{c.getValue() || '—'}</span> }),
    rowCol.accessor('left', { header: ended ? t.status : d.columns.left, cell: (c) => <span className="whitespace-nowrap font-desc text-sm tabular-nums text-subtitle">{c.getValue()}</span> }),
    rowCol.accessor('refused', { header: t.refusedCount, cell: (c) => <span className="text-sm tabular-nums text-body">{c.getValue().toLocaleString()}</span> }),
    ...(actions ? [rowCol.display({ id: 'action', header: () => <span className="sr-only">{d.release}</span>, cell: (c) => {
      const r = c.row.original
      if (!r.onLift && !r.locked) return null
      const button = <Button type="button" size="sm" disabled={!r.onLift} aria-label={d.releaseFor(r.address)} onClick={(e) => { e.stopPropagation(); r.onLift?.() }}>{d.release}</Button>
      // A disabled button gets no pointer events; the span carries the reason.
      return <div className="flex justify-end">{r.onLift ? button : <Tooltip content={r.locked}><span tabIndex={0}>{button}</span></Tooltip>}</div>
    } })] : []),
  ]
  return <DataTable columns={columns} data={rows} getRowId={(r) => r.id} onRowClick={(r) => r.onOpen()}
    meta={{ reason: { className: 'max-md:hidden' }, left: { hideOnMobile: true }, refused: { hideOnMobile: true, className: 'text-right' }, action: { className: 'w-0' } }} />
}

export function EmptyList({ children }: { children: React.ReactNode }) {
  return <p className="rounded-lg border border-border-light px-4 py-8 text-center font-desc text-sm text-description">{children}</p>
}

/** A page of rows held in memory. */
export function usePage<T>(items: T[], size: number) {
  const [chosen, setPage] = React.useState(0)
  const last = Math.max(0, Math.ceil(items.length / size) - 1)
  const page = Math.min(chosen, last)
  const pager = last > 0
    ? <Pagination page={page + 1} hasPrevious={page > 0} hasNext={page < last} loading={false} onPrevious={() => setPage(page - 1)} onNext={() => setPage(page + 1)} />
    : null
  return { rows: items.slice(page * size, (page + 1) * size), pager }
}

// ---------- rows, details and lifting of manual entries ----------

export function useTimeLeft(now: number) {
  const T = useT(), t = useBlockText(), d = T.extensions.waf.detection
  return (expiresAt: string | undefined) => {
    if (!expiresAt) return t.permanent
    const total = Math.max(0, Math.ceil((Date.parse(expiresAt) - now) / 1000) || 0)
    if (total >= 48 * 3600) return t.days(Math.floor(total / 86400))
    return d.left(Math.floor(total / 3600), Math.floor((total % 3600) / 60), total % 60)
  }
}

/** Opening and lifting manual entries: the row builder, and the two dialogs to render. */
export function useManualBlocks({ owner, writable, isOwner = true, scopeName, now }: {
  owner: WAFBlockOwner; writable: boolean; isOwner?: boolean; scopeName: (b: WAFIPBlock) => string; now: number
}) {
  const T = useT(), t = useBlockText(), d = T.extensions.waf.detection, lang = useLang(), qc = useQueryClient(), nodeList = useNodeList()
  const left = useTimeLeft(now)
  const [opened, setOpened] = React.useState<WAFIPBlock | null>(null)
  const [lifting, setLifting] = React.useState<WAFIPBlock | null>(null)
  const lift = useMutation({
    mutationFn: (b: WAFIPBlock) => wafBlocksAPI.remove(owner, b.id),
    onSuccess: (b) => { toast(b.pending_nodes?.length ? d.releasePending(nodeList(b.pending_nodes)) : d.releaseDone) },
    onError: (e) => toastError(T, e),
    onSettled: () => { setLifting(null); void qc.invalidateQueries({ queryKey: ['waf-ip-blocks'] }) },
  })
  const ending = (b: WAFIPBlock) => b.removed_at ? t.removed(relTime(lang, b.removed_at, now)) : blockActive(b, now) ? left(b.expires_at) : t.expired
  const canLift = (b: WAFIPBlock) => writable && blockActive(b, now) && (b.scope !== 'organization' || isOwner)
  const row = (b: WAFIPBlock): BlockRow => ({
    id: b.id, address: b.address, meta: owner ? `${t.manual} · ${scopeName(b)}` : t.manual, reason: b.reason, left: ending(b), refused: b.blocked,
    onOpen: () => setOpened(b),
    onLift: canLift(b) ? () => setLifting(b) : undefined,
    locked: writable && blockActive(b, now) && !canLift(b) ? d.ownerOnly : undefined,
  })
  const dialogs = <>
    <Dialog open={!!opened} onOpenChange={(v) => { if (!v) setOpened(null) }}>
      {opened && <DialogContent title={<span className="break-all font-mono">{opened.address}</span>}
        footer={canLift(opened) && <Button type="button" onClick={() => { setOpened(null); setLifting(opened) }}>{d.release}</Button>}>
        <BlockFacts block={opened} scope={owner ? scopeName(opened) : t.platformScope} ending={ending(opened)} />
      </DialogContent>}
    </Dialog>
    <ConfirmDialog open={!!lifting} onOpenChange={(v) => { if (!v) setLifting(null) }} title={d.releaseTitle}
      body={lifting ? `${t.releaseBody(lifting.address)}${lifting.scope === 'organization' ? ` ${d.releaseOrg}` : ''}` : null}
      confirmLabel={d.release} loading={lift.isPending} onConfirm={() => lifting && lift.mutate(lifting)} />
  </>
  return { row, dialogs }
}

export function Facts({ facts }: { facts: [string, React.ReactNode][] }) {
  return <dl className="grid grid-cols-[auto_1fr] gap-x-6 gap-y-1.5 text-sm">
    {facts.map(([k, v]) => <React.Fragment key={k}><dt className="text-description">{k}</dt><dd className="break-words text-right tabular-nums text-body">{v}</dd></React.Fragment>)}
  </dl>
}

function BlockFacts({ block: b, scope, ending }: { block: WAFIPBlock; scope: string; ending: string }) {
  const T = useT(), t = useBlockText(), d = T.extensions.waf.detection, lang = useLang()
  const org = useOrgParam()
  const members = useQuery({ ...queries.members(org), enabled: !!org && !!b.created_by })
  const who = members.data?.items.find((m) => m.user.id === b.created_by)?.user.name ?? b.created_by ?? '—'
  return <Facts facts={[
    [t.source, t.manual],
    [d.detail.scope, scope],
    [t.reason, b.reason || '—'],
    [t.createdBy, who],
    [t.createdAt, fmtDateTime(lang, b.created_at)],
    [d.detail.expires, b.expires_at && !b.removed_at ? `${fmtDateTime(lang, b.expires_at)} · ${ending}` : ending],
    [t.refusedCount, b.blocked.toLocaleString()],
    [t.lastHit, b.last_hit_at ? fmtDateTime(lang, b.last_hit_at) : t.never],
  ]} />
}

function useOrgParam(): string {
  return useParams({ strict: false }).org ?? ''
}

/** Manual entries that were lifted or ran out, newest first. */
export function EndedBlocks({ owner, row, now, size }: { owner: WAFBlockOwner; row: (b: WAFIPBlock) => BlockRow; now: number; size: number }) {
  const t = useBlockText()
  const q = useInfiniteQuery({
    queryKey: ['waf-ip-blocks', owner?.org ?? '', owner?.project ?? '', 'ended'],
    queryFn: async ({ pageParam }) => {
      const page = await wafBlocksAPI.list(owner, { before: pageParam })
      return { ...page, next: page.next_before ?? '' }
    },
    initialPageParam: '',
    getNextPageParam: (last) => last.next || undefined,
  })
  const items = (q.data?.pages.flatMap((p) => p.items) ?? []).filter((b) => !blockActive(b, now))
  const { rows, pager } = usePage(items, size)
  // Pages of entries still in force would show as an empty history.
  const { hasNextPage, isFetchingNextPage, isFetchNextPageError, fetchNextPage } = q
  // A page that failed is asked for again by hand, not in a loop.
  React.useEffect(() => { if (hasNextPage && !isFetchingNextPage && !isFetchNextPageError) void fetchNextPage() }, [hasNextPage, isFetchingNextPage, isFetchNextPageError, fetchNextPage])
  if (q.isPending) return <Skeleton className="h-40 w-full rounded" />
  if (q.isError && !q.data) return <ErrorState error={q.error} onRetry={() => q.refetch()} />
  const failed = isFetchNextPageError && <ErrorState error={q.error} onRetry={() => void fetchNextPage()} />
  if (!items.length) return failed || <EmptyList>{t.endedEmpty}</EmptyList>
  return <div data-testid="waf-ended"><BlockTable rows={rows.map(row)} actions={false} ended />{pager}{failed}</div>
}

export function EndedToggle({ ended, onChange }: { ended: boolean; onChange: (v: boolean) => void }) {
  const t = useBlockText()
  return <Button type="button" variant="link" className="self-start text-sm" onClick={() => onChange(!ended)}>{ended ? t.back : t.ended}</Button>
}

// ---------- the platform's own list ----------

export function PlatformBlocks() {
  const t = useBlockText()
  const active = useActiveBlocks(null)
  const [adding, setAdding] = React.useState(false)
  const [ended, setEnded] = React.useState(false)
  const now = useNow(!!active.data?.items.length)
  const manual = useManualBlocks({ owner: null, writable: true, scopeName: () => t.platformScope, now })
  const items = (active.data?.items ?? []).filter((b) => blockActive(b, now))
  const { rows, pager } = usePage(items, 5)
  const nodes = active.data?.nodes ?? []
  return <section className="flex flex-col gap-3" aria-label={t.platformTitle}>
    <div className="flex flex-wrap items-start justify-between gap-2">
      <div className="min-w-0 flex-1">
        <h3 className="text-lg font-medium text-title">{t.platformTitle}</h3>
        <p className="font-desc text-sm text-description">{t.platformHint}</p>
      </div>
      <Button type="button" variant="primary" size="sm" onClick={() => setAdding(true)}><Plus />{t.add}</Button>
    </div>
    <NodeNotes nodes={nodes} />
    {ended ? <EndedBlocks owner={null} row={manual.row} now={now} size={5} />
      : active.isPending ? <Skeleton className="h-40 w-full rounded" />
        : active.isError && !active.data ? <ErrorState error={active.error} onRetry={() => active.refetch()} />
          : !items.length ? <EmptyList>{t.platformEmpty}</EmptyList>
            : <div data-testid="waf-platform-blocks"><BlockTable rows={rows.map(manual.row)} actions />{pager}</div>}
    {!ended && active.data?.next_before && <p className="font-desc text-xs text-description">{t.truncated(items.length)}</p>}
    <EndedToggle ended={ended} onChange={setEnded} />
    {manual.dialogs}
    <BlockDialog open={adding} onOpenChange={setAdding} owner={null} />
  </section>
}

export function useNow(ticking: boolean) {
  const [now, setNow] = React.useState(() => Date.now())
  React.useEffect(() => {
    setNow(Date.now())
    if (!ticking) return
    const timer = window.setInterval(() => setNow(Date.now()), 1000)
    return () => window.clearInterval(timer)
  }, [ticking])
  return now
}
