import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { FileUp, ListChecks, Upload, XCircle } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { ImportResult } from '@/lib/types'
import { errorText, useT } from '@/i18n'
import { can, useOrgRole } from '@/components/shell'
import { PageHeader } from '@/components/common'
import { PlannedList, WarningList } from '@/components/import-plan'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader, Tile } from '@/components/ui/card'
import { Field, Input } from '@/components/ui/input'
import { CodeEditor } from '@/components/code-editor'
import { Callout, toast } from '@/components/ui/feedback'
import { RE } from '@/lib/form'

export const Route = createFileRoute('/o/$org/projects/$project/compose')({
  component: ComposeImport,
})

const MAX_BYTES = 256 * 1024
const SAMPLE = `services:
  web:
    image: ghcr.io/acme/web:1.4
    ports: ["8080:3000"]
    environment:
      DATABASE_URL: postgres://app:secret@db:5432/app
    depends_on: [db]
  db:
    image: postgres:17-alpine
    volumes:
      - db-data:/var/lib/postgresql/data
volumes:
  db-data: {}
`

function ComposeImport() {
  const t = useT()
  const { org, project } = Route.useParams()
  const qc = useQueryClient()
  const navigate = useNavigate()
  const canWrite = can(useOrgRole(org), 'member')
  const [yaml, setYaml] = React.useState('')
  const [repoUrl, setRepoUrl] = React.useState('')
  const [branch, setBranch] = React.useState('')
  const [plan, setPlan] = React.useState<ImportResult | null>(null)
  const [fileError, setFileError] = React.useState('')
  const fileRef = React.useRef<HTMLInputElement>(null)
  const body = () => ({ compose_yaml: yaml, repo_url: repoUrl.trim() || undefined, branch: branch.trim() || undefined })
  const needsRepo = /^\s+build\s*:/m.test(yaml)
  const repoOk = !repoUrl.trim() || RE.repoUrl.test(repoUrl.trim())

  const check = useMutation({ mutationFn: () => api.importCompose(org, project, body(), true), onSuccess: setPlan })
  const apply = useMutation({
    mutationFn: () => api.importCompose(org, project, body(), false),
    onSuccess: (r) => {
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      toast(t.compose.imported(r.services.length))
      navigate({ to: '/o/$org/projects/$project', params: { org, project } })
    },
  })
  // A file edit invalidates the plan: importing must always match what was checked.
  const edit = (v: string) => {
    setYaml(v)
    setPlan(null)
    check.reset()
  }

  async function onFile(f: File | undefined) {
    setFileError('')
    if (!f) return
    if (f.size > MAX_BYTES) return setFileError(t.compose.tooBig)
    edit(await f.text())
  }

  const problems =
    check.error instanceof ApiError && check.error.code === 'invalid' && !check.error.field
      ? check.error.message.split('; ').filter(Boolean)
      : null

  return (
    <>
      <PageHeader
        title={t.compose.title}
        description={t.compose.subtitle}
      />
      <div className="grid items-start gap-6 lg:grid-cols-2 lg:gap-8">
        <Card className="flex min-w-0 flex-col">
          <CardHeader
            className={SEC_HEAD}
            title={t.compose.file}
            actions={
              <>
                <input ref={fileRef} type="file" accept=".yml,.yaml,text/yaml,application/yaml" className="hidden" onChange={(e) => void onFile(e.target.files?.[0])} />
                <Button size="sm" onClick={() => fileRef.current?.click()}>
                  <FileUp />
                  {t.compose.upload}
                </Button>
              </>
            }
          />
          <CardBody className={`${SEC_BODY} flex flex-1 flex-col gap-4`}>
            <div
              className="relative flex-1"
              onDragOver={(e) => e.preventDefault()}
              onDrop={(e) => {
                e.preventDefault()
                void onFile(e.dataTransfer.files[0])
              }}
            >
              <CodeEditor
                aria-label={t.compose.file}
                value={yaml}
                onChange={edit}
                language="yaml"
                placeholder={SAMPLE}
                minLines={16}
                maxLines={30}
                testId="compose-editor"
              />
            </div>
            {fileError && <p className="font-desc text-xs text-danger-fg">{fileError}</p>}
            <p className="font-desc text-xs text-description">{t.compose.never}</p>
            {needsRepo && (
              <div className="grid gap-3 rounded-lg bg-fill-weak p-3.5 sm:grid-cols-[1fr_8rem]">
                <Field label={t.compose.repoUrl} htmlFor="c-repo" hint={t.compose.repoHint} error={!repoOk ? t.wizard.repoUrlInvalid : undefined}>
                  <Input id="c-repo" inputMode="url" value={repoUrl} onChange={(e) => (setRepoUrl(e.target.value), setPlan(null))} placeholder="https://github.com/you/app" className="font-mono" />
                </Field>
                <Field label={t.wizard.branch} htmlFor="c-branch">
                  <Input id="c-branch" value={branch} onChange={(e) => (setBranch(e.target.value), setPlan(null))} placeholder="main" className="font-mono" />
                </Field>
              </div>
            )}
          </CardBody>
          <CardFooter className={`${SEC_FOOT} justify-end`}>
            <Button variant="primary" disabled={!yaml.trim() || !repoOk || !canWrite} loading={check.isPending} onClick={() => check.mutate()}>
              {!check.isPending && <ListChecks />}
              {t.compose.check}
            </Button>
          </CardFooter>
        </Card>

        <Card className="flex min-w-0 flex-col">
          <CardHeader className={SEC_HEAD} title={t.compose.planTitle} description={plan ? undefined : t.compose.planEmpty} />
          <CardBody className={`${SEC_BODY} flex flex-1 flex-col gap-5`}>
            {problems ? (
              <div className="flex flex-col gap-2" role="alert">
                <h3 className="flex items-center gap-1.5 text-base font-medium text-danger-fg">
                  <XCircle className="size-4" />
                  {t.compose.rejected}
                </h3>
                <ul className="flex list-disc flex-col gap-1.5 rounded-md border border-danger-border bg-danger-bg py-2.5 pl-7 pr-3 font-desc text-base text-body marker:text-danger-fg">
                  {problems.map((p) => (
                    <li key={p} className="[overflow-wrap:anywhere]">
                      {p}
                    </li>
                  ))}
                </ul>
                <p className="font-desc text-xs text-description">{t.compose.rejectedHint}</p>
              </div>
            ) : check.error ? (
              <Callout tone="danger">{errorText(t, check.error)}</Callout>
            ) : plan ? (
              <>
                <PlannedList planned={plan.planned ?? []} />
                <WarningList warnings={plan.warnings} />
                {plan.warnings.length === 0 && <Callout tone="ok">{t.compose.clean}</Callout>}
              </>
            ) : (
              <div className="grid flex-1 place-items-center rounded-lg border border-dashed border-border px-6 py-12 text-center">
                <div className="flex flex-col items-center">
                  <Tile>
                    <Upload strokeWidth={1.8} />
                  </Tile>
                  <p className="mt-3 max-w-xs font-desc text-base text-description">{t.compose.planHow}</p>
                </div>
              </div>
            )}
            {apply.error != null && <Callout tone="danger">{errorText(t, apply.error)}</Callout>}
          </CardBody>
          {plan && (
            <CardFooter className={`${SEC_FOOT} justify-end`}>
              <Button variant="primary" loading={apply.isPending} onClick={() => apply.mutate()}>
                {t.compose.import(plan.planned?.length ?? 0)}
              </Button>
            </CardFooter>
          )}
        </Card>
      </div>
    </>
  )
}
