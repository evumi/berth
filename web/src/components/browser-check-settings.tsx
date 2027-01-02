import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ChevronRight, Plus, X } from 'lucide-react'
import { Link } from '@tanstack/react-router'
import { useT } from '@/i18n'
import { useBrowserCheckText } from '@/i18n/browser-check'
import { BROWSER_CHECK, BROWSER_CHECK_WHO, addPath, browserCheckPatch, draftFrom, isDirty, needsDetection, toAttackMode, whoFrom, type BrowserCheckDraft, type BrowserCheckEnv, type PathError } from '@/lib/browser-check'
import { wafAPI, type WAFAttackMode, type WAFProjectView } from '@/lib/waf'
import { cn } from '@/lib/utils'
import { BrowserCheckRecordsTab } from './browser-check-records'
import { BesideTitle, Dot, ErrorState } from './common'
import { SettingsSkeleton } from './settings-skeleton'
import { toastError } from './toast-error'
import { canEditArchitecture, useEffectiveProjectRole } from './shell'
import { SEC_BODY, SEC_FOOT, SEC_HEAD, SwitchRow } from './project-settings'
import { Button } from './ui/button'
import { Card, CardBody, CardFooter, CardHeader } from './ui/card'
import { Callout, toast } from './ui/feedback'
import { Field, Input, Radio } from './ui/input'
import { NativeSelect } from './ui/select'
import { tabCls, tabListCls, useActiveTabScroll } from './ui/tabs'

export type BrowserCheckTab = 'settings' | 'records'
const TABS: readonly BrowserCheckTab[] = ['settings', 'records']

type Props = { org: string; project: string; env: BrowserCheckEnv; tab: BrowserCheckTab; onEnv: (env: BrowserCheckEnv) => void; onTab: (tab: BrowserCheckTab) => void }

export function BrowserCheckSettings(props: Props) {
  const { org, project } = props
  // Same key as the firewall page, so a save on either one is seen by the other.
  const q = useQuery({ queryKey: ['project-waf', org, project], queryFn: () => wafAPI.project(org, project) })
  if (q.isPending) return <SettingsSkeleton />
  if (q.isError) return <ErrorState error={q.error} onRetry={() => q.refetch()} />
  return <BrowserCheckForm key={`${org}:${project}`} {...props} view={q.data} />
}

function BrowserCheckForm({ org, project, env, tab, onEnv, onTab, view }: Props & { view: WAFProjectView }) {
  const T = useT(), t = useBrowserCheckText(), qc = useQueryClient()
  const writable = canEditArchitecture(useEffectiveProjectRole(org, project))
  // Only edited environments hold a draft; the others follow the server.
  const [drafts, setDrafts] = React.useState<Partial<Record<BrowserCheckEnv, BrowserCheckDraft>>>({})
  const [pathErr, setPathErr] = React.useState<PathError | null>(null)
  const [more, setMore] = React.useState(false)
  const saved = view.settings[env].attack_mode
  const detectionOff = view.settings[env].detection?.mode === 'off'
  const tabRef = useActiveTabScroll(tab)
  const draft = drafts[env] ?? draftFrom(saved)
  const edit = (p: Partial<BrowserCheckDraft>) => setDrafts((d) => ({ ...d, [env]: { ...(d[env] ?? draftFrom(saved)), ...p } }))
  const drop = (which: BrowserCheckEnv) => {
    setDrafts((d) => ({ ...d, [which]: undefined }))
    setPathErr(null)
  }
  const { errors } = toAttackMode(draft, saved)
  const dirty = isDirty(draft, saved)
  const save = useMutation({
    mutationFn: (v: { env: BrowserCheckEnv; value: WAFAttackMode }) => wafAPI.putProject(org, project, browserCheckPatch(v.env, v.value)),
    onSuccess: (next, v) => {
      qc.setQueryData(['project-waf', org, project], next)
      drop(v.env)
      toast(next.routes_warning || t.saved)
    },
    onError: (e) => toastError(T, e),
  })
  const locked = !writable || save.isPending
  const shownPathErr = pathErr ?? errors.path ?? null
  const add = () => {
    const out = addPath(draft.paths, draft.pending ?? '')
    setPathErr(out.error)
    if (!out.error) edit({ paths: out.paths, pending: null })
  }
  const closeAdd = () => {
    setPathErr(null)
    edit({ pending: null })
  }
  const switchEnv = (next: BrowserCheckEnv) => {
    setPathErr(null)
    onEnv(next)
  }
  const submit = (e: React.FormEvent) => {
    e.preventDefault()
    const out = toAttackMode(draft, saved)
    if (out.value) return save.mutate({ env, value: out.value })
    if (out.errors.difficulty || out.errors.ttl) setMore(true)
    setPathErr(out.errors.path ?? null)
    toast(t.fixErrors, 'info')
  }
  // "Advanced" stays open while it holds an error, so the message is never hidden.
  const advancedOpen = more || !!errors.difficulty || !!errors.ttl
  const range = ({ min, max }: { min: number; max: number }) => t.range(min, max)

  return <>
    <BesideTitle>
      <NativeSelect aria-label={t.environment} appearance="chip" leading={<Dot tone={env === 'production' ? 'ok' : 'neutral'} />} value={env} onChange={(e) => switchEnv(e.target.value as BrowserCheckEnv)}>
        <option value="production">{t.production}</option>
        <option value="previews">{t.previews}</option>
      </NativeSelect>
    </BesideTitle>
    {!writable && <Callout>{T.common.readonlyHint}</Callout>}
    {view.pow_warning && <Callout tone="warn">{view.pow_warning}</Callout>}
    {view.routes_warning && <Callout tone="warn">{view.routes_warning}</Callout>}
    <nav ref={tabRef} aria-label={t.tabs.label} className={tabListCls}>
      {TABS.map((item) => <Link key={item} from="/o/$org/projects/$project/settings/browser-check" to="." search={{ ...(env === 'previews' && { env }), ...(item === 'records' && { tab: item }) }} aria-current={tab === item ? 'page' : undefined} className={tabCls(tab === item)}>{t.tabs[item]}</Link>)}
    </nav>
    {tab === 'records' ? <BrowserCheckRecordsTab key={env} org={org} project={project} env={env} spikes={(saved?.auto_trigger_rps ?? 0) > 0}
      canSwitch={writable && !detectionOff} onSwitch={() => { edit({ who: 'auto' }); onTab('settings') }} /> :
    <form noValidate onSubmit={submit} className="flex flex-col gap-8">
      <Card>
        <CardHeader className={SEC_HEAD} title={t.who} />
        <CardBody className={SEC_BODY}>
          <div role="radiogroup" aria-label={t.who} className="divide-y divide-border-light">
            {BROWSER_CHECK_WHO.map((who) => {
              const unavailable = detectionOff && needsDetection(who)
              return (
                <label key={who} className={cn('flex items-start gap-3 py-3 first:pt-0', unavailable ? 'opacity-55' : 'cursor-pointer')}>
                  <Radio name="browser-check-who" className="mt-0.5" checked={draft.who === who} disabled={locked || unavailable} aria-describedby={unavailable ? 'bc-detection-off' : undefined} onChange={() => edit({ who })} />
                  <span className="min-w-0">
                    <span className="block text-base font-medium text-title">{t.modes[who].label}{who === 'auto' && <span className="ml-2 font-desc text-xs font-normal text-description">{t.recommended}</span>}</span>
                    <span className="mt-0.5 block font-desc text-sm text-description">{t.modes[who].hint}</span>
                  </span>
                </label>
              )
            })}
          </div>
          {detectionOff && <p id="bc-detection-off" className="mt-3 font-desc text-sm text-description">
            {whoFrom(saved) === 'auto' ? t.detectionOffAuto : t.detectionOff}{' '}
            <Link to="/o/$org/projects/$project/settings/previews" params={{ org, project }} search={{ section: 'waf', waf: 'detection' }} className="rounded-xs font-medium text-title underline-offset-4 hover:underline">{t.openDetection}</Link>
          </p>}
        </CardBody>
      </Card>

      <Card>
        <CardBody className="py-0">
          <SwitchRow id="bc-burst" label={t.burst} hint={draft.who === 'always' ? t.burstIgnored : t.burstHint} checked={draft.burst} disabled={locked || draft.who === 'always'} onChange={(burst) => edit({ burst })} />
          {draft.burst && <div className="mt-4">
            <div className="flex items-center gap-2">
              <Input id="bc-rps" type="number" inputMode="numeric" min={BROWSER_CHECK.rps.min} max={BROWSER_CHECK.rps.max} aria-label={t.rps} aria-invalid={errors.rps || undefined} aria-describedby={errors.rps ? 'bc-rps-error' : undefined} className="w-28" value={draft.rps} disabled={locked || draft.who === 'always'} onChange={(e) => edit({ rps: e.target.value })} />
              <span className="font-desc text-sm text-description">{t.perSecond}</span>
            </div>
            {errors.rps && <p id="bc-rps-error" role="alert" className="mt-1.5 font-desc text-xs text-danger-fg">{range(BROWSER_CHECK.rps)}</p>}
          </div>}
        </CardBody>
      </Card>

      <Card>
        <CardHeader className={cn(SEC_HEAD, 'sm:flex-nowrap')} title={t.paths} description={t.pathsHint}
          actions={writable && draft.pending === null ? <Button type="button" size="sm" disabled={locked} onClick={() => edit({ pending: '' })}><Plus />{t.addPath}</Button> : undefined} />
        <CardBody className={SEC_BODY}>
          <p className="mb-3 font-desc text-sm text-description">{t.healthHint}</p>
          {draft.paths.length === 0
            ? <p className="border-y border-border-light py-4 font-desc text-sm text-description">{t.noPaths}</p>
            : <ul className="divide-y divide-border-light border-y border-border-light">{draft.paths.map((path) => (
              <li key={path} className="flex min-h-12 items-center justify-between gap-4 py-2">
                <span className="min-w-0 break-all font-mono text-sm text-title">{path}</span>
                {writable && <Button type="button" size="sm" variant="ghost" className="shrink-0" aria-label={t.removePath(path)} disabled={locked} onClick={() => { setPathErr(null); edit({ paths: draft.paths.filter((p) => p !== path) }) }}><X />{t.remove}</Button>}
              </li>
            ))}</ul>}
          {draft.pending !== null && <div className="mt-3">
            <div className="flex flex-wrap items-center gap-2">
              <Input autoFocus aria-label={t.newPath} aria-invalid={shownPathErr ? true : undefined} aria-describedby={shownPathErr ? 'bc-path-error' : undefined} className="max-w-sm flex-1 font-mono" placeholder="/api/webhooks/" value={draft.pending} disabled={locked}
                onChange={(e) => { setPathErr(null); edit({ pending: e.target.value }) }}
                onKeyDown={(e) => {
                  if (e.nativeEvent.isComposing) return
                  if (e.key === 'Enter') { e.preventDefault(); add() }
                  if (e.key === 'Escape') closeAdd()
                }} />
              <Button type="button" size="sm" disabled={locked || !draft.pending.trim()} onClick={add}>{t.add}</Button>
              <Button type="button" size="sm" variant="ghost" disabled={locked} onClick={closeAdd}>{T.common.cancel}</Button>
            </div>
            {shownPathErr && <p id="bc-path-error" role="alert" className="mt-1.5 font-desc text-xs text-danger-fg">{t.errors[shownPathErr]}</p>}
          </div>}
        </CardBody>
      </Card>

      <div>
        <button type="button" aria-expanded={advancedOpen} onClick={() => setMore(!advancedOpen)} className="inline-flex items-center gap-1.5 rounded-sm text-base font-medium text-title">
          <ChevronRight className={cn('size-4 text-description transition-transform', advancedOpen && 'rotate-90')} />{t.advanced}
        </button>
        {advancedOpen && <div className="mt-4 grid gap-4 sm:grid-cols-2">
          <Field label={t.difficulty} htmlFor="bc-difficulty" hint={t.difficultyHint} error={errors.difficulty ? range(BROWSER_CHECK.difficulty) : undefined}>
            <Input id="bc-difficulty" type="number" inputMode="numeric" min={BROWSER_CHECK.difficulty.min} max={BROWSER_CHECK.difficulty.max} aria-invalid={errors.difficulty || undefined} value={draft.difficulty} disabled={locked} onChange={(e) => edit({ difficulty: e.target.value })} />
          </Field>
          <Field label={t.ttl} htmlFor="bc-ttl" hint={t.ttlHint} error={errors.ttl ? range(BROWSER_CHECK.ttl) : undefined}>
            <Input id="bc-ttl" type="number" inputMode="numeric" min={BROWSER_CHECK.ttl.min} max={BROWSER_CHECK.ttl.max} aria-invalid={errors.ttl || undefined} value={draft.ttl} disabled={locked} onChange={(e) => edit({ ttl: e.target.value })} />
          </Field>
        </div>}
        {writable && <CardFooter className={cn(SEC_FOOT, 'flex-wrap gap-3')}>
          <span className="min-w-0 font-desc text-sm text-description">{env === 'production' ? t.footProduction : t.footPreviews}</span>
          <div className="flex shrink-0 gap-2">
            <Button type="button" size="sm" variant="ghost" disabled={!dirty || save.isPending} onClick={() => drop(env)}>{T.common.cancel}</Button>
            <Button type="submit" size="sm" variant="primary" disabled={!dirty} loading={save.isPending}>{T.common.save}</Button>
          </div>
        </CardFooter>}
      </div>
    </form>}
  </>
}
