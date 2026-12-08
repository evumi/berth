import * as React from 'react'
import { useNavigate } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArrowRight, Braces } from 'lucide-react'
import { q, qk } from '@/lib/queries'
import { workerApi, workerKeys } from '@/lib/worker'
import type { Template } from '@/lib/types'
import { errorText, pickLangWithFallback, useLang, useT } from '@/i18n'
import { TemplateIcon, TemplateInstallDialog } from '@/components/template-install'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Checkbox } from '@/components/ui/input'
import { Callout } from '@/components/ui/feedback'
import { cn } from '@/lib/utils'

export function NewFunctionDialog({ org, project, open, onOpenChange }: { org: string; project: string; open: boolean; onOpenChange: (open: boolean) => void }) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const navigate = useNavigate()
  const templates = useQuery(q.templates())
  const gitTemplates = (templates.data ?? []).filter((tpl) => tpl.kind === 'git')
  const [choice, setChoice] = React.useState('blank')
  const [useD2, setUseD2] = React.useState(true)
  // The git template whose confirmation is showing; null while the chooser is.
  const [picked, setPicked] = React.useState<Template | null>(null)
  const functionsPath = { to: '/o/$org/projects/$project/functions' as const, params: { org, project } }

  const close = () => {
    setPicked(null)
    onOpenChange(false)
  }
  const create = useMutation({
    mutationFn: () => workerApi.create(org, project, useD2 ? 'libsql' : 'none', undefined, useD2),
    onSuccess: async (doc) => {
      qc.setQueryData(workerKeys.document(org, project), doc)
      // The functions route redirects while its cached services list has no worker.
      await qc.invalidateQueries({ queryKey: qk.services(org, project) })
      void qc.invalidateQueries({ queryKey: ['d2', org, project] })
      void qc.invalidateQueries({ queryKey: qk.capabilities(org, project) })
      void qc.invalidateQueries({ queryKey: qk.environments(org, project) })
      close()
      navigate(functionsPath)
    },
  })

  if (!open) return null
  if (picked) return (
    <TemplateInstallDialog
      key={picked.id}
      org={org}
      project={project}
      tpl={picked}
      direct
      intro={
        <ul className="flex list-disc flex-col gap-2 pl-5 font-desc text-base text-body">
          <li>{t.newFunction.willCreate}</li>
          <li>{t.newFunction.willProduction}</li>
          {picked.database && <li>{t.newFunction.willD2}</li>}
        </ul>
      }
      onClose={() => setPicked(null)}
      onDone={() => {
        close()
        navigate(functionsPath)
      }}
    />
  )

  const selected = gitTemplates.find((tpl) => tpl.id === choice)
  return (
    <Dialog open onOpenChange={(o) => !o && close()}>
      <DialogContent
        title={t.newFunction.title}
        description={t.newFunction.subtitle}
        footer={
          <>
            <Button onClick={close}>{t.common.cancel}</Button>
            {selected ? (
              <Button variant="primary" onClick={() => setPicked(selected)}>
                {t.common.next}
                <ArrowRight />
              </Button>
            ) : (
              <Button variant="primary" loading={create.isPending} onClick={() => create.mutate()}>
                {t.newFunction.createBlank}
              </Button>
            )}
          </>
        }
      >
        <div className="flex flex-col gap-5">
          <div role="radiogroup" aria-label={t.newFunction.title} className="grid gap-2">
            <FunctionOption active={choice === 'blank'} onClick={() => setChoice('blank')} icon={<Braces className="size-4" />} title={t.newFunction.blank} hint={t.newFunction.blankHint} />
            {gitTemplates.map((tpl) => (
              <FunctionOption
                key={tpl.id}
                active={choice === tpl.id}
                onClick={() => setChoice(tpl.id)}
                icon={<TemplateIcon tpl={tpl} className="size-8 border-0 bg-transparent shadow-none" />}
                title={tpl.name}
                hint={pickLangWithFallback(lang, tpl.description) || tpl.description.en}
              />
            ))}
          </div>
          {choice === 'blank' && (
            <label className="flex items-center gap-2.5 rounded-lg bg-fill-weak px-3.5 py-3">
              <Checkbox type="checkbox" checked={useD2} disabled={create.isPending} onChange={(e) => setUseD2(e.target.checked)} />
              <span className="text-base font-medium text-title">{t.newFunction.useD2}</span>
            </label>
          )}
          {create.error != null && <Callout tone="danger">{errorText(t, create.error)}</Callout>}
        </div>
      </DialogContent>
    </Dialog>
  )
}

function FunctionOption({ active, onClick, icon, title, hint }: { active: boolean; onClick: () => void; icon: React.ReactNode; title: string; hint: string }) {
  return (
    <button
      type="button"
      role="radio"
      aria-checked={active}
      onClick={onClick}
      className={cn(
        'flex items-start gap-3 rounded-lg border border-border-light bg-surface-medium p-3.5 text-left shadow-xs transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak',
        active && 'border-primary bg-fill-weak hover:border-primary',
      )}
    >
      <span className="grid size-8 shrink-0 place-items-center">{icon}</span>
      <span className="min-w-0">
        <span className="block text-base font-medium text-title">{title}</span>
        <span className="mt-0.5 block font-desc text-xs text-description">{hint}</span>
      </span>
    </button>
  )
}
