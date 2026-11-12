import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { AlertTriangle, FileUp, ListChecks, Upload } from 'lucide-react'
import { qk } from '@/lib/queries'
import { errorText, useT } from '@/i18n'
import { useTransferText } from '@/i18n/transfer'
import {
  MAX_DOCUMENT_BYTES,
  detailLines,
  groupPlan,
  hasSecrets,
  itemLabel,
  planWrites,
  transferApi,
  type ConflictPolicy,
  type ImportPlan,
  type PlanItem,
} from '@/lib/transfer'
import { can, useOrgRole } from '@/components/shell'
import { Mono, PageHeader } from '@/components/common'
import { CodeEditor } from '@/components/code-editor'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader, Tile } from '@/components/ui/card'
import { Field, Input, Radio } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/import')({
  component: ImportPage,
})

const tone = { create: 'ok', update: 'warn', unchanged: 'neutral', conflict: 'danger' } as const
const policies: ConflictPolicy[] = ['skip', 'overwrite', 'rename']

function ImportPage() {
  const t = useT()
  const x = useTransferText()
  const { org } = Route.useParams()
  const qc = useQueryClient()
  const navigate = useNavigate()
  const canWrite = can(useOrgRole(org), 'member')
  const [text, setText] = React.useState('')
  const [passphrase, setPassphrase] = React.useState('')
  const [policy, setPolicy] = React.useState<ConflictPolicy>('skip')
  const [plan, setPlan] = React.useState<ImportPlan | null>(null)
  const [fileError, setFileError] = React.useState('')
  const fileRef = React.useRef<HTMLInputElement>(null)
  const sealed = hasSecrets(text)
  const body = () => ({ document_text: text, conflict: policy, ...(sealed && passphrase ? { passphrase } : {}) })

  const check = useMutation({ mutationFn: () => transferApi.importOrg(org, body(), true), onSuccess: setPlan })
  const apply = useMutation({
    mutationFn: () => transferApi.importOrg(org, body(), false),
    onSuccess: () => {
      setPassphrase('')
      void qc.invalidateQueries({ queryKey: qk.projects(org) })
      toast(x.applied)
      navigate({ to: '/o/$org', params: { org } })
    },
  })
  // Any change invalidates the plan: applying must always match what was checked.
  const reset = () => {
    setPlan(null)
    check.reset()
    apply.reset()
  }

  async function onFile(f: File | undefined) {
    setFileError('')
    if (!f) return
    if (f.size > MAX_DOCUMENT_BYTES) return setFileError(x.tooBig)
    setText(await f.text())
    reset()
  }

  return (
    <>
      <PageHeader title={x.importTitle} description={x.importSubtitle} />
      <div className="grid items-start gap-3 lg:grid-cols-2">
        <Card className="flex min-w-0 flex-col">
          <CardHeader
            title={x.file}
            actions={
              <>
                <input
                  ref={fileRef}
                  type="file"
                  accept=".json,.yml,.yaml,application/json,application/yaml"
                  className="hidden"
                  data-testid="import-file"
                  onChange={(e) => void onFile(e.target.files?.[0])}
                />
                <Button size="sm" onClick={() => fileRef.current?.click()}>
                  <FileUp />
                  {x.upload}
                </Button>
              </>
            }
          />
          <CardBody className="flex flex-1 flex-col gap-4">
            <div
              onDragOver={(e) => e.preventDefault()}
              onDrop={(e) => {
                e.preventDefault()
                void onFile(e.dataTransfer.files[0])
              }}
            >
              <CodeEditor
                aria-label={x.file}
                value={text}
                onChange={(v) => {
                  setText(v)
                  reset()
                }}
                language="json"
                placeholder={x.pastePlaceholder}
                minLines={12}
                maxLines={24}
                testId="import-editor"
              />
            </div>
            {fileError && <p className="font-desc text-xs text-danger-fg">{fileError}</p>}
            {sealed && (
              <Field label={x.importPassphrase} htmlFor="import-passphrase" hint={x.importPassphraseHint}>
                <Input
                  id="import-passphrase"
                  type="password"
                  autoComplete="off"
                  spellCheck={false}
                  value={passphrase}
                  onChange={(e) => {
                    setPassphrase(e.target.value)
                    reset()
                  }}
                />
              </Field>
            )}
            <fieldset className="flex flex-col gap-2">
              <legend className="mb-1 text-base font-medium text-title">{x.conflict}</legend>
              {policies.map((p) => (
                <label key={p} className="flex items-start gap-2.5">
                  <Radio
                    name="import-policy"
                    value={p}
                    className="mt-0.5"
                    checked={policy === p}
                    onChange={() => {
                      setPolicy(p)
                      reset()
                    }}
                  />
                  <span className="flex flex-col">
                    <span className="text-base text-title">{x.policy[p].title}</span>
                    <span className="font-desc text-sm text-description">{x.policy[p].body}</span>
                  </span>
                </label>
              ))}
            </fieldset>
          </CardBody>
          <CardFooter>
            <Button variant="primary" disabled={!text.trim() || !canWrite} loading={check.isPending} onClick={() => check.mutate()}>
              {!check.isPending && <ListChecks />}
              {x.check}
            </Button>
          </CardFooter>
        </Card>

        <Card className="flex min-w-0 flex-col">
          <CardHeader title={x.planTitle} description={plan ? x.summary(plan.summary) : x.planEmpty} />
          <CardBody className="flex flex-1 flex-col gap-4">
            {check.error ? (
              <Callout tone="danger">{errorText(t, check.error)}</Callout>
            ) : plan ? (
              <PlanView plan={plan} />
            ) : (
              <div className="grid flex-1 place-items-center rounded-lg border border-dashed border-border px-6 py-12 text-center">
                <div className="flex flex-col items-center">
                  <Tile>
                    <Upload strokeWidth={1.8} />
                  </Tile>
                  <p className="mt-3 max-w-xs font-desc text-base text-description">{x.planEmpty}</p>
                </div>
              </div>
            )}
            {apply.error != null && <Callout tone="danger">{errorText(t, apply.error)}</Callout>}
          </CardBody>
          {plan && (
            <CardFooter>
              <Button variant="primary" disabled={!planWrites(plan)} loading={apply.isPending} onClick={() => apply.mutate()}>
                {planWrites(plan) ? x.apply : x.nothing}
              </Button>
            </CardFooter>
          )}
        </Card>
      </div>
    </>
  )
}

function PlanView({ plan }: { plan: ImportPlan }) {
  const x = useTransferText()
  return (
    <div className="flex flex-col gap-4" data-testid="import-plan">
      <Callout tone={plan.values === 'imported' || plan.values === 'none' ? 'info' : 'warn'}>{x.values[plan.values]}</Callout>
      {groupPlan(plan.items).map((g) => (
        <div key={g.project} className="overflow-hidden rounded-md border border-border-light">
          <ul className="divide-y divide-border-light">
            {g.items.map((it, i) => (
              <PlanRow key={i} it={it} />
            ))}
          </ul>
        </div>
      ))}
      {plan.warnings.length > 0 && (
        <div className="flex flex-col gap-1.5">
          <h3 className="flex items-center gap-1.5 text-base font-medium text-warning-fg">
            <AlertTriangle className="size-4" />
            {x.warnings}
          </h3>
          <ul className="flex flex-col gap-1 font-desc text-sm text-body">
            {plan.warnings.map((w, i) => (
              <li key={i}>
                {w.service && <Mono className="mr-2 text-xs text-description">{w.service}</Mono>}
                {w.message}
              </li>
            ))}
          </ul>
        </div>
      )}
    </div>
  )
}

function PlanRow({ it }: { it: PlanItem }) {
  const x = useTransferText()
  const notes = [it.target && x.renamedTo(it.target), it.changes?.length ? x.changes(it.changes.join(', ')) : '', it.reason].filter(Boolean)
  return (
    <li className="flex min-w-0 flex-col gap-1 px-3 py-2" data-testid={`plan-${it.kind}-${it.name}`}>
      <div className="flex min-w-0 items-center gap-2">
        <span className="w-16 shrink-0 font-desc text-xs text-description">{x.kind[it.kind]}</span>
        <Mono className="min-w-0 flex-1 truncate text-sm text-title">{itemLabel(it)}</Mono>
        <Badge tone={tone[it.status]}>{x.status[it.status]}</Badge>
        <span className="w-16 shrink-0 text-right font-desc text-xs text-subtitle">{x.action[it.action]}</span>
      </div>
      {notes.length > 0 && <p className="pl-18 font-desc text-xs text-description [overflow-wrap:anywhere]">{notes.join(' · ')}</p>}
      {detailLines(it.details).map((d) => (
        <Mono key={d} className="block pl-18 text-xs text-subtitle [overflow-wrap:anywhere]">
          {d}
        </Mono>
      ))}
    </li>
  )
}
