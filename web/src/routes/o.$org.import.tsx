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
  type SourceFormat,
} from '@/lib/transfer'
import { can, useOrgRole } from '@/components/shell'
import { Mono, PageHeader } from '@/components/common'
import { CodeEditor } from '@/components/code-editor'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader, Tile } from '@/components/ui/card'
import { Field, Input, NativeSelect, Radio } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/import')({
  component: ImportPage,
})

const tone = { create: 'ok', update: 'warn', unchanged: 'neutral', conflict: 'danger' } as const
const policies: ConflictPolicy[] = ['skip', 'overwrite', 'rename']
const sourceFormats: SourceFormat[] = ['berth', 'auto', 'coolify', 'dokploy', 'caprover', 'vercel', 'railway', 'render', 'fly', 'heroku', 'compose']

function ImportPage() {
  const t = useT()
  const x = useTransferText()
  const { org } = Route.useParams()
  const qc = useQueryClient()
  const navigate = useNavigate()
  const canWrite = can(useOrgRole(org), 'member')
  const [text, setText] = React.useState('')
  const [sourceFormat, setSourceFormat] = React.useState<SourceFormat>('berth')
  const [projectName, setProjectName] = React.useState('')
  const [passphrase, setPassphrase] = React.useState('')
  const [policy, setPolicy] = React.useState<ConflictPolicy>('skip')
  const [plan, setPlan] = React.useState<ImportPlan | null>(null)
  const [fileError, setFileError] = React.useState('')
  const fileRef = React.useRef<HTMLInputElement>(null)
  const sealed = (sourceFormat === 'berth' || sourceFormat === 'auto') && hasSecrets(text)
  const body = () => ({
    document_text: text,
    conflict: policy,
    ...(sourceFormat !== 'berth' ? { source_format: sourceFormat } : {}),
    ...(sourceFormat !== 'berth' && projectName.trim() ? { project_name: projectName.trim() } : {}),
    ...(sealed && passphrase ? { passphrase } : {}),
  })

  const check = useMutation({ mutationFn: () => transferApi.importOrg(org, body(), true), onSuccess: setPlan })
  const apply = useMutation({
    mutationFn: () => transferApi.importOrg(org, body(), false),
    onSuccess: () => {
      setPassphrase('')
      void qc.invalidateQueries({ queryKey: qk.projects(org) })
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
      toast(x.applied)
      navigate({ to: '/o/$org', params: { org } })
    },
  })
  // Reset import draft and checked plan when switching organizations so a plan from org A can never be applied to org B.
  React.useEffect(() => {
    setText('')
    setPassphrase('')
    setProjectName('')
    setFileError('')
    setPlan(null)
    check.reset()
    apply.reset()
    if (fileRef.current) fileRef.current.value = ''
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [org])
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
      <div className="grid items-start gap-6 lg:grid-cols-2 lg:gap-8">
        <Card className="flex min-w-0 flex-col">
          <CardHeader
            className={SEC_HEAD}
            title={x.file}
            actions={
              <>
                <input
                  ref={fileRef}
                  type="file"
                  accept=".json,.yml,.yaml,.toml,application/json,application/yaml,text/plain"
                  className="hidden"
                  data-testid="import-file"
                  onChange={(e) => {
                    const f = e.target.files?.[0]
                    e.target.value = ''
                    void onFile(f)
                  }}
                />
                <Button size="sm" onClick={() => fileRef.current?.click()}>
                  <FileUp />
                  {x.upload}
                </Button>
              </>
            }
          />
          <CardBody className={`${SEC_BODY} flex flex-1 flex-col gap-4`}>
            <div className="grid gap-4 sm:grid-cols-2">
              <Field label={x.sourceFormat} htmlFor="import-source-format" hint={x.sourceFormatHint}>
                <NativeSelect
                  id="import-source-format"
                  value={sourceFormat}
                  onChange={(e) => {
                    setSourceFormat(e.target.value as SourceFormat)
                    reset()
                  }}
                >
                  {sourceFormats.map((fmt) => (
                    <option key={fmt} value={fmt}>
                      {x.formats[fmt]}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
              {sourceFormat !== 'berth' && (
                <Field label={x.projectName} htmlFor="import-project-name" hint={x.projectNameHint}>
                  <Input
                    id="import-project-name"
                    value={projectName}
                    placeholder={x.projectNamePlaceholder}
                    onChange={(e) => {
                      setProjectName(e.target.value)
                      reset()
                    }}
                  />
                </Field>
              )}
            </div>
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
                language={sourceFormat === 'compose' || sourceFormat === 'render' ? 'yaml' : 'json'}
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
                <label key={p} className="flex cursor-pointer items-start gap-2.5">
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
          <CardFooter className={`${SEC_FOOT} justify-end`}>
            <Button variant="primary" disabled={!text.trim() || !canWrite} loading={check.isPending} onClick={() => check.mutate()}>
              {!check.isPending && <ListChecks />}
              {x.check}
            </Button>
          </CardFooter>
        </Card>

        <Card className="flex min-w-0 flex-col">
          <CardHeader className={SEC_HEAD} title={x.planTitle} description={plan ? x.summary(plan.summary) : undefined} />
          <CardBody className={`${SEC_BODY} flex flex-1 flex-col gap-4`}>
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
            <CardFooter className={`${SEC_FOOT} justify-end`}>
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
      {plan.source_format && plan.source_format !== 'berth' && (
        <div className="flex items-center gap-2">
          <Badge tone="neutral">{x.detectedFormat(plan.source_format)}</Badge>
        </div>
      )}
      <Callout tone={plan.values === 'imported' || plan.values === 'none' ? 'info' : 'warn'}>{x.values[plan.values]}</Callout>
      {groupPlan(plan.items).map((g) => (
        <ul key={g.project} className="divide-y divide-border-light border-y border-border-light">
          {g.items.map((it, i) => (
            <PlanRow key={i} it={it} />
          ))}
        </ul>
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
    <li className="flex min-w-0 flex-col gap-1 py-2.5" data-testid={`plan-${it.kind}-${it.name}`}>
      <div className="flex min-w-0 items-center gap-2">
        <span className="w-24 shrink-0 font-desc text-xs text-description">{x.kind[it.kind]}</span>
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
