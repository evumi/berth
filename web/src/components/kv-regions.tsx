import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ChevronDown, ChevronUp, MapPin, Plus, RotateCw, Trash2 } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { ProjectCapabilities, RegionOption, ValkeyCell } from '@/lib/types'
import {
  MAX_CELL_REGIONS,
  MIN_CELL_REGIONS,
  cellsOf,
  confirmMatches,
  homeRegion,
  isRegional,
  movePick,
  needsConfirm,
  normalizePick,
  pickProblem,
  togglePick,
} from '@/lib/valkey-cells'
import { fmtBytes, fmtMem } from '@/lib/utils'
import { errorText, useT } from '@/i18n'
import { Dot, Mono } from './common'
import { SEC_BODY, SEC_FOOT } from './project-settings'
import { toastError } from './toast-error'
import { ConfirmDialog } from './confirm'
import { Button, Spinner } from './ui/button'
import { Chip } from './ui/badge'
import { Card, CardBody, CardFooter, CardHeader } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, Skeleton, toast } from './ui/feedback'
import { Checkbox, Field, Input, NativeSelect } from './ui/input'

// Like the other sections of this page (the Valkey instance, high availability): a base-size title.
const SEC_HEAD_SMALL = 'min-h-0 pt-0'

type ModeBody = Parameters<typeof api.setValkeyMode>[2]
/** A mode change and the sentence that says it went through. */
type ModeCall = { body: ModeBody; done: string }

const cellTone = { none: 'neutral', provisioning: 'progress', ready: 'ok', failed: 'danger', deleting: 'warn' } as const

/** The API's `confirm_required` is about the typed name; everything else is about the request. */
const isConfirmError = (e: unknown) => e instanceof ApiError && (e.code === 'confirm_required' || e.field === 'confirm')

/** Dialog state of the KV storage section. */
type DialogState =
  | { kind: 'switch' }
  | { kind: 'add' }
  | { kind: 'remove'; region: string }
  | { kind: 'single' }
  | { kind: 'members'; region: string; home: boolean; members: number }

/**
 * Project settings → KV storage: single or regional mode, and one row per cell. Owners switch
 * modes, add and remove regions and set members per cell; everyone else sees it read-only.
 */
export function KvStorageSection({
  org,
  project,
  projectName,
  caps,
  isOwner,
  onRetryHome,
}: {
  org: string
  project: string
  projectName: string
  caps: ProjectCapabilities
  isOwner: boolean
  /** Retries a home cell that failed (turns its capabilities on again). */
  onRetryHome?: () => void
}) {
  const t = useT()
  const K = t.kvCells
  const qc = useQueryClient()
  const v = caps.valkey
  const cells = cellsOf(v)
  const regional = isRegional(v)
  const home = homeRegion(v)
  const [dialog, setDialog] = React.useState<DialogState>()
  const [error, setError] = React.useState<unknown>()
  const close = () => {
    setDialog(undefined)
    setError(undefined)
  }
  const key = qk.capabilities(org, project)
  // A change of the cells touches only the capabilities answer; the KV and queue data of a
  // dropped region are gone with it, and the pages fall back to the home region by themselves.
  const mode = useMutation({
    mutationFn: (c: ModeCall) => api.setValkeyMode(org, project, c.body),
    onSuccess: (caps, c) => {
      qc.setQueryData(key, caps)
      close()
      toast(c.done)
    },
    onError: (e) => setError(e),
    onSettled: () => void qc.invalidateQueries({ queryKey: key }),
  })
  const members = useMutation({
    mutationFn: (x: { region: string; members: number }) => api.setValkeyMembers(org, project, x.members, x.region),
    onSuccess: (c, x) => {
      qc.setQueryData(key, c)
      close()
      toast(K.membersChanged(x.region || home, x.members))
    },
    onError: (e) => setError(e),
    onSettled: () => void qc.invalidateQueries({ queryKey: key }),
  })
  // Retrying a failed region sends the same list again: nothing is created twice.
  const retry = useMutation({
    mutationFn: (_region: string) => api.setValkeyMode(org, project, { mode: 'regional', regions: cells.map((c) => c.region) }),
    onSuccess: (c, region) => {
      qc.setQueryData(key, c)
      toast(K.retried(region))
    },
    onError: (e) => toastError(t, e),
    onSettled: () => void qc.invalidateQueries({ queryKey: key }),
  })
  if (v.status === 'none' || v.status === 'deleting') return null
  const ready = v.status === 'ready'
  const canEdit = isOwner && ready && !mode.isPending && !members.isPending
  const pendingRegion = members.isPending ? members.variables?.region : undefined
  const regions = cells.map((c) => c.region)
  return (
    <Card data-testid="kv-storage">
      <CardHeader
        className={SEC_HEAD_SMALL}
        icon={<MapPin />}
        title={K.title}
        description={regional ? K.hintRegional : K.hintSingle}
        actions={
          isOwner &&
          (regional ? (
            <Button size="sm" disabled={!canEdit || cells.length >= MAX_CELL_REGIONS} title={cells.length >= MAX_CELL_REGIONS ? K.maxReached : undefined} onClick={() => setDialog({ kind: 'add' })} data-testid="kv-add-region">
              <Plus />
              {K.addRegion}
            </Button>
          ) : (
            <Button size="sm" disabled={!canEdit || !home} title={!home ? K.noHomeRegion : undefined} onClick={() => setDialog({ kind: 'switch' })} data-testid="kv-switch-regional">
              {K.switchToRegional}
            </Button>
          ))
        }
      />
      <CardBody className={SEC_BODY}>
        <dl className="divide-y divide-border-light border-y border-border-light" data-testid="kv-storage-summary">
          <div className="flex items-center justify-between gap-3 py-2.5">
            <dt className="font-desc text-sm text-description">{K.mode}</dt>
            <dd className="text-base text-title" data-testid="kv-mode">{K.modes[regional ? 'regional' : 'single']}</dd>
          </div>
          <div className="flex items-center justify-between gap-3 py-2.5">
            <dt className="font-desc text-sm text-description">{K.homeRegion}</dt>
            <dd className="text-base text-title">{home ? <Mono>{home}</Mono> : <span className="text-description">{K.noRegionLabel}</span>}</dd>
          </div>
        </dl>
        {regional && (
          <ul className="divide-y divide-border-light border-b border-border-light" aria-label={K.regionsLabel} data-testid="kv-cells">
            {cells.map((c) => (
              <CellRow
                key={c.home ? 'home' : c.region}
                cell={c}
                isOwner={isOwner}
                editable={canEdit}
                busy={pendingRegion === (c.home ? '' : c.region) || (retry.isPending && c.status === 'failed')}
                onMembers={(n) => setDialog({ kind: 'members', region: c.home ? '' : c.region, home: c.home, members: n })}
                onRemove={() => setDialog({ kind: 'remove', region: c.region })}
                onRetry={() => (c.home ? onRetryHome?.() : retry.mutate(c.region))}
                canRetry={isOwner && !retry.isPending}
                canRemove={cells.length > MIN_CELL_REGIONS}
              />
            ))}
          </ul>
        )}
      </CardBody>
      {regional && isOwner ? (
        <CardFooter className={SEC_FOOT}>
          <p className="font-desc text-sm text-description">{K.dropHint}</p>
          <Button size="sm" disabled={!canEdit || cells.length < 2} onClick={() => setDialog({ kind: 'single' })} data-testid="kv-back-single">
            {K.backToSingle}
          </Button>
        </CardFooter>
      ) : (
        !isOwner && <p className="mt-3 font-desc text-sm text-description">{K.ownersOnly}</p>
      )}

      {dialog?.kind === 'switch' && (
        <SwitchDialog
          org={org}
          home={home}
          loading={mode.isPending}
          error={error}
          onCancel={close}
          onSubmit={(list) => !mode.isPending && mode.mutate({ body: { mode: 'regional', regions: list }, done: K.switched })}
        />
      )}
      {dialog?.kind === 'add' && (
        <AddDialog
          org={org}
          existing={regions}
          loading={mode.isPending}
          error={error}
          onCancel={close}
          onSubmit={(region) => !mode.isPending && mode.mutate({ body: { mode: 'regional', regions: [...regions, region] }, done: K.added(region) })}
        />
      )}
      {dialog?.kind === 'remove' && (
        <TypedConfirmDialog
          title={K.removeTitle(dialog.region)}
          body={K.removeBody(dialog.region)}
          action={K.removeAction}
          name={projectName}
          loading={mode.isPending}
          error={error}
          onCancel={close}
          onConfirm={(confirm) => {
            const next = regions.filter((r) => r !== dialog.region)
            if (!mode.isPending) mode.mutate({ body: { mode: 'regional', regions: next, ...(needsConfirm(regions, next) ? { confirm } : {}) }, done: K.removed(dialog.region) })
          }}
        />
      )}
      {dialog?.kind === 'single' && (
        <TypedConfirmDialog
          title={K.singleTitle}
          body={K.singleBody(cells.length - 1)}
          action={K.singleAction}
          name={projectName}
          loading={mode.isPending}
          error={error}
          onCancel={close}
          onConfirm={(confirm) => !mode.isPending && mode.mutate({ body: { mode: 'single', confirm }, done: K.singled })}
        />
      )}
      {dialog?.kind === 'members' && (
        <ConfirmDialog
          open
          onOpenChange={(o) => !o && close()}
          title={K.membersTitle(dialog.home ? home : dialog.region, dialog.members)}
          body={K.membersBody}
          confirmLabel={K.membersAction(dialog.members)}
          loading={members.isPending}
          onConfirm={() => !members.isPending && members.mutate({ region: dialog.region, members: dialog.members })}
        >
          {error != null && <Callout tone="danger" className="mt-3">{errorText(t, error)}</Callout>}
        </ConfirmDialog>
      )}
    </Card>
  )
}

const MEMBER_COUNTS = [1, 3, 5] as const

function CellRow({
  cell,
  isOwner,
  editable,
  busy,
  canRetry,
  canRemove,
  onMembers,
  onRemove,
  onRetry,
}: {
  cell: ValkeyCell
  isOwner: boolean
  editable: boolean
  busy: boolean
  canRetry: boolean
  /** Regional needs at least two regions: with two left, "Back to single" is the way out. */
  canRemove: boolean
  onMembers: (n: number) => void
  onRemove: () => void
  onRetry: () => void
}) {
  const t = useT()
  const K = t.kvCells
  const label = cell.region || K.noRegionLabel
  const ready = cell.status === 'ready'
  const members = Math.max(1, cell.members || 1)
  return (
    <li className="flex flex-wrap items-center justify-between gap-x-3 gap-y-2 py-3" data-testid={`kv-cell-${cell.region || 'home'}`} data-status={cell.status}>
      <div className="min-w-0">
        <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
          <Dot tone={cellTone[cell.status]} pulse={cell.status === 'provisioning' || cell.status === 'deleting'} />
          <Mono className="text-base text-title">{label}</Mono>
          {cell.home && <Chip>{K.home}</Chip>}
          <span className="font-desc text-sm text-description" data-testid="kv-cell-status">{t.caps.valkeyStatus[cell.status]}</span>
        </div>
        <p className="mt-0.5 font-desc text-sm text-description">
          {K.members(members)}
          {ready && ` · ${K.memory(fmtBytes(cell.used_bytes || 0), fmtMem(cell.memory_limit_mb))}`}
        </p>
        {cell.status === 'failed' && cell.error && <p className="mt-1 break-words font-mono text-xs text-danger-fg" data-testid="kv-cell-error">{cell.error}</p>}
      </div>
      {isOwner && (
        <div className="flex items-center gap-1.5">
          {busy && <Spinner className="text-description" />}
          {cell.status === 'failed' ? (
            <Button size="icon-sm" variant="ghost" aria-label={K.retry(label)} title={K.retry(label)} disabled={!canRetry || busy} onClick={onRetry}>
              <RotateCw />
            </Button>
          ) : (
            <NativeSelect
              inputSize="sm"
              className="w-32"
              aria-label={K.membersOf(label)}
              value={String(members)}
              disabled={!editable || !ready || busy}
              onChange={(e) => Number(e.target.value) !== members && onMembers(Number(e.target.value))}
            >
              {MEMBER_COUNTS.map((n) => (
                <option key={n} value={n} disabled={n === 1 && members > 1}>
                  {K.members(n)}
                </option>
              ))}
            </NativeSelect>
          )}
          {cell.home ? (
            // Keeps the member pickers of all rows in one column.
            <span className="size-8 shrink-0" aria-hidden />
          ) : (
            <Button size="icon-sm" variant="danger-ghost" aria-label={K.removeRegion(label)} title={canRemove ? K.removeRegion(label) : K.removeMin} disabled={!editable || !canRemove || busy || cell.status === 'deleting'} onClick={onRemove}>
              <Trash2 />
            </Button>
          )}
        </div>
      )}
    </li>
  )
}

/** The org's regions; loaded when a dialog that picks from them opens. */
function useRegionOptions(org: string) {
  return useQuery({ queryKey: qk.regions(org), queryFn: () => api.regions(org), staleTime: 15_000 })
}

function ErrorLine({ error }: { error: unknown }) {
  const t = useT()
  if (error == null) return null
  return (
    <Callout tone="danger" className="mt-3">
      <span data-testid="kv-dialog-error">{errorText(t, error)}</span>
    </Callout>
  )
}

/** Pick 2–4 regions in fallback order; the home region is required and first. */
function SwitchDialog({
  org,
  home,
  loading,
  error,
  onCancel,
  onSubmit,
}: {
  org: string
  home: string
  loading: boolean
  error: unknown
  onCancel: () => void
  onSubmit: (regions: string[]) => void
}) {
  const t = useT()
  const K = t.kvCells
  const options = useRegionOptions(org)
  const [picked, setPicked] = React.useState<string[]>(() => normalizePick(home, []))
  const form = React.useRef<HTMLFormElement>(null)
  const problem = pickProblem(picked, home)
  const byRegion = new Map((options.data?.items ?? []).map((o) => [o.region, o]))
  // Selected regions first, in their order; then the rest.
  const rest = (options.data?.items ?? []).filter((o) => !picked.includes(o.region))
  const rows: RegionOption[] = [...picked.map((r) => byRegion.get(r) ?? { region: r, workers: 0, available: false }), ...rest]
  const submit = () => {
    if (!problem && !loading) onSubmit(picked)
  }
  return (
    <Dialog open onOpenChange={(o) => !o && !loading && onCancel()}>
      <DialogContent
        title={K.switchTitle}
        description={K.switchBody}
        className="sm:max-w-md"
        dismissible={!loading}
        onOpenAutoFocus={(e) => {
          e.preventDefault()
          form.current?.querySelector<HTMLElement>('input:not(:disabled)')?.focus()
        }}
        footer={
          <>
            <Button disabled={loading} onClick={onCancel}>{t.common.cancel}</Button>
            <Button variant="primary" disabled={!!problem} loading={loading} onClick={submit} data-testid="kv-switch-submit">
              {K.switchAction}
            </Button>
          </>
        }
      >
        <form
          ref={form}
          onSubmit={(e) => {
            e.preventDefault()
            submit()
          }}
        >
          {options.isError ? (
            <Callout tone="danger">{K.regionsError}</Callout>
          ) : !options.data ? (
            <Skeleton className="h-24 w-full rounded-lg" />
          ) : rows.length === 0 ? (
            <Callout>{K.noRegions}</Callout>
          ) : (
            <fieldset aria-label={K.pick}>
              <ul className="divide-y divide-border-light border-y border-border-light" data-testid="kv-switch-options">
                {rows.map((o) => {
                  const at = picked.indexOf(o.region)
                  const on = at >= 0
                  const isHome = o.region === home
                  return (
                    <li key={o.region} className="flex items-center gap-3 py-2.5" data-testid={`kv-pick-${o.region}`}>
                      <label className="flex min-w-0 flex-1 cursor-pointer items-center gap-2.5 text-base text-title">
                        <Checkbox
                          checked={on}
                          disabled={isHome || (!on && (!o.available || picked.length >= MAX_CELL_REGIONS))}
                          onChange={() => setPicked((cur) => togglePick(cur, o.region, home))}
                        />
                        <Mono>{o.region}</Mono>
                        {isHome && <Chip>{K.homeLocked}</Chip>}
                        {!o.available && !on && <span className="font-desc text-xs text-description">{K.noWorker}</span>}
                      </label>
                      {on && (
                        <span className="flex items-center gap-1">
                          <span className="w-5 text-right font-desc text-sm tabular-nums text-description" aria-label={K.position(at + 1)}>{at + 1}</span>
                          {!isHome && (
                            <>
                              <Button type="button" size="icon-sm" variant="ghost" aria-label={K.moveUp(o.region)} title={K.moveUp(o.region)} disabled={at <= 1} onClick={() => setPicked((cur) => movePick(cur, o.region, -1, home))}>
                                <ChevronUp />
                              </Button>
                              <Button type="button" size="icon-sm" variant="ghost" aria-label={K.moveDown(o.region)} title={K.moveDown(o.region)} disabled={at >= picked.length - 1} onClick={() => setPicked((cur) => movePick(cur, o.region, 1, home))}>
                                <ChevronDown />
                              </Button>
                            </>
                          )}
                        </span>
                      )}
                    </li>
                  )
                })}
              </ul>
            </fieldset>
          )}
          <p className={`mt-2 font-desc text-xs ${problem ? 'text-danger-fg' : 'text-description'}`} role={problem ? 'alert' : undefined} data-testid="kv-switch-hint">
            {problem ? K.problems[problem] : K.pickHint}
          </p>
          <ErrorLine error={error} />
        </form>
      </DialogContent>
    </Dialog>
  )
}

/** Add one more region to the list (after the ones it has). */
function AddDialog({
  org,
  existing,
  loading,
  error,
  onCancel,
  onSubmit,
}: {
  org: string
  existing: string[]
  loading: boolean
  error: unknown
  onCancel: () => void
  onSubmit: (region: string) => void
}) {
  const t = useT()
  const K = t.kvCells
  const options = useRegionOptions(org)
  const [region, setRegion] = React.useState('')
  const free = (options.data?.items ?? []).filter((o) => !existing.includes(o.region))
  const choice = free.find((o) => o.region === region)
  const submit = () => {
    if (choice && !loading) onSubmit(choice.region)
  }
  return (
    <Dialog open onOpenChange={(o) => !o && !loading && onCancel()}>
      <DialogContent
        title={K.addTitle}
        description={K.addBody}
        className="sm:max-w-md"
        dismissible={!loading}
        onOpenAutoFocus={(e) => {
          e.preventDefault()
          document.getElementById('kv-add-region-select')?.focus()
        }}
        footer={
          <>
            <Button disabled={loading} onClick={onCancel}>{t.common.cancel}</Button>
            <Button variant="primary" disabled={!choice} loading={loading} onClick={submit} data-testid="kv-add-submit">
              {K.addAction}
            </Button>
          </>
        }
      >
        <form
          onSubmit={(e) => {
            e.preventDefault()
            submit()
          }}
        >
          {options.isError ? (
            <Callout tone="danger">{K.regionsError}</Callout>
          ) : !options.data ? (
            <Skeleton className="h-10 w-full rounded-sm" />
          ) : free.length === 0 ? (
            <Callout>{K.noneToAdd}</Callout>
          ) : (
            <Field label={K.addPick} htmlFor="kv-add-region-select">
              <NativeSelect id="kv-add-region-select" value={region} onChange={(e) => setRegion(e.target.value)}>
                <option value="">{K.addPlaceholder}</option>
                {free.map((o) => (
                  <option key={o.region} value={o.region} disabled={!o.available}>
                    {o.region}
                    {o.available ? '' : ` · ${K.noWorker}`}
                  </option>
                ))}
              </NativeSelect>
            </Field>
          )}
          <ErrorLine error={error} />
        </form>
      </DialogContent>
    </Dialog>
  )
}

/** Type the project name to go ahead; the API's `confirm_required` shows next to the field. */
function TypedConfirmDialog({
  title,
  body,
  action,
  name,
  loading,
  error,
  onCancel,
  onConfirm,
}: {
  title: string
  body: string
  action: string
  name: string
  loading: boolean
  error: unknown
  onCancel: () => void
  onConfirm: (confirm: string) => void
}) {
  const t = useT()
  const [typed, setTyped] = React.useState('')
  const input = React.useRef<HTMLInputElement>(null)
  const ok = confirmMatches(typed, name)
  const submit = () => {
    if (ok && !loading) onConfirm(typed)
  }
  const fieldError = isConfirmError(error) ? t.errors.confirm_required : undefined
  return (
    <Dialog open onOpenChange={(o) => !o && !loading && onCancel()}>
      <DialogContent
        title={title}
        description={body}
        className="sm:max-w-md"
        dismissible={!loading}
        onOpenAutoFocus={(e) => {
          e.preventDefault()
          input.current?.focus()
        }}
        footer={
          <>
            <Button disabled={loading} onClick={onCancel}>{t.common.cancel}</Button>
            <Button variant="danger" disabled={!ok} loading={loading} onClick={submit} data-testid="kv-confirm-submit">
              {action}
            </Button>
          </>
        }
      >
        <form
          onSubmit={(e) => {
            e.preventDefault()
            submit()
          }}
        >
          <Field label={t.common.typeToConfirm(name)} htmlFor="kv-region-confirm" error={fieldError}>
            <Input ref={input} id="kv-region-confirm" autoComplete="off" spellCheck={false} value={typed} onChange={(e) => setTyped(e.target.value)} placeholder={name} aria-invalid={fieldError ? true : undefined} />
          </Field>
          {error != null && !fieldError && <ErrorLine error={error} />}
        </form>
      </DialogContent>
    </Dialog>
  )
}
