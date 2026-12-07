import { Checkbox } from '@/components/ui/input'
import * as React from 'react'
import { useBlocker } from '@tanstack/react-router'
import { useQueryClient } from '@tanstack/react-query'
import { FileDiff, Undo2 } from 'lucide-react'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { Environment, Variable, VariableInput } from '@/lib/types'
import { secretInputProps } from '@/lib/form'
import { envDocument, hasChanges, maskedCopy, planEnv, type DocError, type EnvPlan, type StoredVar } from '@/lib/env-doc'
import { errorText, useT } from '@/i18n'
import type { Messages } from '@/i18n/zh'
import { CodeEditor } from '@/components/code-editor'
import { CopyButton, Segmented } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { envLabel } from '@/components/preview'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Switch } from '@/components/ui/menu'
import { Callout, toast } from '@/components/ui/feedback'

// Developer mode of the variables page: the environment's variables of one scope as a .env
// document. Stored values never reach the browser (AGENTS.md rule 3); each key shows a masked
// placeholder from its last4 hint, and leaving it untouched keeps the stored value.

type Scope = 'service' | 'shared'
const PUT_BATCH = 500 // the API's per-request limit

export function docErrorText(t: Messages, e: DocError): string {
  const k = e.key ?? ''
  const r = t.variables.rawErr
  switch (e.code) {
    case 'syntax':
      return r.syntax
    case 'duplicate':
      return r.duplicate(k, e.other ?? 0)
    default:
      return r[e.code](k)
  }
}

export function RawVariables({
  org,
  serviceId,
  env,
  envs,
  items,
  canWrite,
  onDirtyChange,
}: {
  org: string
  serviceId: string
  env: Environment
  envs: Environment[]
  items: Variable[]
  canWrite: boolean
  onDirtyChange: (dirty: boolean) => void
}) {
  const t = useT()
  const qc = useQueryClient()
  const [scope, setScope] = React.useState<Scope>('service')
  const [pendingScope, setPendingScope] = React.useState<Scope | null>(null)
  const stored: StoredVar[] = React.useMemo(
    () =>
      items
        .filter((v) => (scope === 'service' ? v.service_id === serviceId : !v.service_id))
        .map((v) => ({ id: v.id, key: v.key, last4: v.last4, build_time: v.build_time })),
    [items, scope, serviceId],
  )
  const doc = React.useMemo(() => envDocument(stored), [stored])
  // `base` is the document the text started from; it follows the server while nothing is edited.
  const [base, setBase] = React.useState(doc)
  const [text, setText] = React.useState(doc)
  const dirty = text !== base
  React.useEffect(() => {
    if (!dirty && doc !== base) {
      setBase(doc)
      setText(doc)
    }
  }, [doc, base, dirty])
  React.useEffect(() => onDirtyChange(dirty), [dirty, onDirtyChange])
  React.useEffect(() => () => onDirtyChange(false), [onDirtyChange])

  const plan = React.useMemo(() => planEnv(text, stored), [text, stored])
  const markers = React.useMemo(() => plan.errors.map((e) => ({ line: e.line, message: docErrorText(t, e) })), [plan, t])
  const [reviewing, setReviewing] = React.useState(false)
  const [failures, setFailures] = React.useState<string[]>([])

  const prodId = envs.find((e) => e.kind === 'production')?.id
  const envOf = (search: unknown) => {
    const id = (search as { env?: unknown } | undefined)?.env
    return typeof id === 'string' && envs.some((e) => e.id === id) ? id : prodId
  }
  const blocker = useBlocker({
    shouldBlockFn: ({ current, next }) => dirty && current.pathname === next.pathname && envOf(current.search) !== envOf(next.search),
    disabled: !dirty,
    withResolver: true,
  })

  const scopeLabel = scope === 'service' ? t.variables.scopeService : t.variables.scopeShared
  const envName = envLabel(t, env)
  const changes = plan.added.length + plan.changed.length + plan.removed.length

  const reset = (to: string) => {
    setBase(to)
    setText(to)
  }

  const switchScope = (s: Scope) => {
    if (s === scope) return
    if (dirty) setPendingScope(s)
    else setScope(s)
  }

  return (
    <div className="flex flex-col gap-3 pb-4 pt-3" data-testid="variables-raw-mode">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <Segmented<Scope>
          size="sm"
          value={scope}
          onChange={switchScope}
          options={[
            { value: 'service', label: t.variables.scopeService },
            { value: 'shared', label: t.variables.scopeShared },
          ]}
        />
        <CopyButton value={() => Promise.resolve(maskedCopy(text, stored))} label={t.variables.rawCopy} />
      </div>
      <p className="font-desc text-sm text-description">{t.variables.rawHint}</p>
      {failures.length > 0 && (
        <Callout tone="danger" title={t.variables.applyPartialTitle} action={<Button size="sm" onClick={() => setFailures([])}>{t.common.close}</Button>}>
          <ul className="flex flex-col gap-0.5">
            {failures.map((f, i) => (
              <li key={i}>{f}</li>
            ))}
          </ul>
        </Callout>
      )}
      <CodeEditor
        value={text}
        onChange={setText}
        language="dotenv"
        readOnly={!canWrite}
        aria-label={t.variables.rawLabel(envName, scopeLabel)}
        placeholder={'DATABASE_URL=postgres://…\nREDIS_URL=redis://…'}
        markers={markers}
        minLines={8}
        maxLines={22}
        testId="variables-raw"
        inputProps={secretInputProps}
      />
      <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
        <p role="status" className="font-desc text-sm" data-testid="variables-raw-status">
          {plan.errors.length > 0 ? (
            <span className="text-danger-fg">{t.variables.rawErrors(plan.errors.length)}</span>
          ) : (
            <span className="text-description">{t.variables.rawSummary(plan.added.length, plan.changed.length, plan.removed.length)}</span>
          )}
        </p>
        {canWrite && (
          <div className="flex flex-wrap gap-2 max-sm:[&>*]:flex-1">
            <Button variant="outline" disabled={!dirty} onClick={() => reset(doc)}>
              <Undo2 />
              {t.variables.rawDiscard}
            </Button>
            <Button variant="primary" disabled={plan.errors.length > 0 || !hasChanges(plan)} onClick={() => setReviewing(true)}>
              <FileDiff />
              {changes > 0 ? t.variables.rawReview : t.variables.rawNoChanges}
            </Button>
          </div>
        )}
      </div>

      {reviewing && (
        <ReviewDialog
          plan={plan}
          envName={envName}
          scopeLabel={scopeLabel}
          onClose={() => setReviewing(false)}
          apply={async (buildTime, progress) => {
            const failed = await applyPlan(org, env.id, scope === 'service' ? serviceId : undefined, plan, buildTime, progress, t)
            await qc.invalidateQueries({ queryKey: qk.variables(org, env.id) })
            void qc.invalidateQueries({ predicate: (x) => x.queryKey[0] === 'org' && x.queryKey[1] === org && x.queryKey[4] === 'dependencies' })
            setReviewing(false)
            setFailures(failed)
            if (failed.length === 0) toast(t.variables.applyOk(changes))
            // Back to the server's state: what was typed (values included) leaves memory.
            const fresh = qc.getQueryData<{ items: Variable[] }>(qk.variables(org, env.id))?.items
            if (fresh)
              reset(
                envDocument(
                  fresh
                    .filter((v) => (scope === 'service' ? v.service_id === serviceId : !v.service_id))
                    .map((v) => ({ id: v.id, key: v.key, last4: v.last4, build_time: v.build_time })),
                ),
              )
          }}
        />
      )}
      <ConfirmDialog
        open={blocker.status === 'blocked' || pendingScope !== null}
        onOpenChange={(o) => {
          if (o) return
          blocker.reset?.()
          setPendingScope(null)
        }}
        title={t.variables.discardTitle}
        body={t.variables.rawDiscardBody}
        danger
        confirmLabel={t.variables.discardConfirm}
        onConfirm={() => {
          reset(doc)
          if (pendingScope) {
            setScope(pendingScope)
            setPendingScope(null)
          }
          blocker.proceed?.()
        }}
      />
    </div>
  )
}

/** Upserts in one request per 500 (each is all-or-nothing on the server), then deletes one by one. */
async function applyPlan(
  org: string,
  envId: string,
  serviceId: string | undefined,
  plan: EnvPlan,
  buildTime: boolean,
  progress: (done: number) => void,
  t: Messages,
): Promise<string[]> {
  const upserts: VariableInput[] = [
    ...plan.added.map((a) => ({ key: a.key, value: a.value, service_id: serviceId, build_time: buildTime })),
    ...plan.changed.map((c) => ({ key: c.key, value: c.value, service_id: serviceId, build_time: c.prev.build_time })),
  ]
  const failed: string[] = []
  let done = 0
  for (let i = 0; i < upserts.length; i += PUT_BATCH) {
    const batch = upserts.slice(i, i + PUT_BATCH)
    try {
      await api.putVariables(org, envId, batch)
      done += batch.length
      progress(done)
    } catch (e) {
      // Deleting after a failed write could leave the service with neither the old nor the new key.
      failed.push(t.variables.applyUpsertFailed(errorText(t, e)))
      return failed
    }
  }
  for (const v of plan.removed) {
    try {
      await api.deleteVariable(org, v.id)
    } catch (e) {
      failed.push(t.variables.applyDeleteFailed(v.key, errorText(t, e)))
    }
    progress(++done)
  }
  return failed
}

function KeyList({ label, keys, tone }: { label: string; keys: { key: string; build?: boolean }[]; tone: 'ok' | 'warn' | 'danger' }) {
  const t = useT()
  if (keys.length === 0) return null
  return (
    <div className="flex min-w-0 flex-wrap items-center gap-1.5">
      <Badge tone={tone}>
        {label} {keys.length}
      </Badge>
      {keys.map((k) => (
        <code key={k.key} className="inline-flex max-w-full items-center gap-1 truncate rounded-xs bg-fill-weak px-1.5 py-px font-mono text-xs text-title">
          {k.key}
          {k.build && <span className="font-sans text-[10px] text-info-fg">{t.variables.buildTime}</span>}
        </code>
      ))}
    </div>
  )
}

function ReviewDialog({
  plan,
  envName,
  scopeLabel,
  onClose,
  apply,
}: {
  plan: EnvPlan
  envName: string
  scopeLabel: string
  onClose: () => void
  apply: (buildTime: boolean, progress: (done: number) => void) => Promise<void>
}) {
  const t = useT()
  const [buildTime, setBuildTime] = React.useState(false)
  const [confirmRemove, setConfirmRemove] = React.useState(false)
  const [busy, setBusy] = React.useState(false)
  const [done, setDone] = React.useState(0)
  const total = plan.added.length + plan.changed.length + plan.removed.length
  const blocked = plan.removed.length > 0 && !confirmRemove
  return (
    <Dialog open onOpenChange={(o) => !o && !busy && onClose()}>
      <DialogContent
        title={t.variables.reviewTitle}
        description={t.variables.reviewBody(envName, scopeLabel)}
        className="sm:max-w-xl"
        footer={
          <>
            <Button onClick={onClose} disabled={busy}>
              {t.common.cancel}
            </Button>
            <Button
              variant={plan.removed.length > 0 ? 'danger' : 'primary'}
              disabled={blocked}
              loading={busy}
              onClick={async () => {
                setBusy(true)
                try {
                  await apply(buildTime, setDone)
                } finally {
                  setBusy(false)
                }
              }}
            >
              {t.variables.apply(total)}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-3" data-testid="variables-raw-review">
          <KeyList label={t.variables.reviewAdded} keys={plan.added.map((a) => ({ key: a.key, build: buildTime }))} tone="ok" />
          <KeyList label={t.variables.reviewChanged} keys={plan.changed.map((c) => ({ key: c.key, build: c.prev.build_time }))} tone="warn" />
          <KeyList label={t.variables.reviewRemoved} keys={plan.removed.map((r) => ({ key: r.key }))} tone="danger" />
          {plan.added.length > 0 && (
            <label className="inline-flex items-center gap-2 text-sm text-subtitle">
              <Switch checked={buildTime} onCheckedChange={setBuildTime} disabled={busy} />
              {t.variables.reviewBuildTime}
            </label>
          )}
          {plan.changed.length > 0 && <p className="font-desc text-sm text-description">{t.variables.reviewKeepBuildTime}</p>}
          {plan.removed.length > 0 && (
            <label className="flex items-start gap-2 rounded-md border border-danger-border bg-danger-bg px-3 py-2 text-sm text-danger-fg">
              <Checkbox
                type="checkbox"
                className="mt-0.5 size-4 accent-[var(--danger)]"
                checked={confirmRemove}
                disabled={busy}
                onChange={(e) => setConfirmRemove(e.target.checked)}
              />
              {t.variables.reviewConfirmRemove(plan.removed.length)}
            </label>
          )}
          {busy && (
            <div className="flex flex-col gap-1" role="status">
              <span className="font-desc text-sm text-description">{t.variables.applying(done, total)}</span>
              <span className="h-1.5 overflow-hidden rounded-full bg-fill">
                <span className="block h-full rounded-full bg-primary transition-[width]" style={{ width: `${(done / Math.max(total, 1)) * 100}%` }} />
              </span>
            </div>
          )}
        </div>
      </DialogContent>
    </Dialog>
  )
}
