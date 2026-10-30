import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery } from '@tanstack/react-query'
import {
  Box, Building2, CircleCheck, CircleX, Clock, Database, Eye, Globe, KeyRound, Laptop, Layers, Rocket, Server, ShieldCheck,
  SquareTerminal, Table2, Terminal, Ticket, Timer, TriangleAlert, UserRound, type LucideIcon,
} from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import type { CliAuthView, CliGrant, CliHighRiskTtl, CliScope } from '@/lib/types'
import {
  approvalBody, defaultOrgs, defaultScopes, defaultTtl, groupScopes, normalizeUserCode, presetOf, readOnlyScopes,
  selectionState, userCodeComplete, visibleScopes, type ScopeGroup, type ScopePreset,
} from '@/lib/cli-auth'
import { cn } from '@/lib/utils'
import { errorText, relTime, useLang, useT } from '@/i18n'
import { useCliAuthText } from '@/i18n/cli-auth'
import { Logo, Mono, Segmented } from './common'
import { AuthLayout, AuthSkeleton, useMe } from './shell'
import { Button } from './ui/button'
import { Chip } from './ui/badge'
import { Checkbox, Field, Input, NativeSelect } from './ui/input'
import { Callout } from './ui/feedback'

const LOGIN_CMD = 'berth auth login'

type Phase =
  | { step: 'enter' }
  | { step: 'confirm'; view: CliAuthView }
  | { step: 'consent'; view: CliAuthView }
  | { step: 'done'; view: CliAuthView; grant: CliGrant; redirecting: boolean }
  | { step: 'denied'; browser: boolean }
  | { step: 'expired' }

const gone = (e: unknown) => e instanceof ApiError && e.status === 404

/** Device sign-ins are checked against the terminal first; browser sign-ins started on this machine go straight to consent. */
const viewPhase = (view: CliAuthView): Phase => (view.request.kind === 'device' ? { step: 'confirm', view } : { step: 'consent', view })

export function CliAuthorizePage({ request, code }: { request?: string; code?: string }) {
  const t = useT()
  const [phase, setPhase] = React.useState<Phase | null>(null)
  // A ?request= or ?code= link is looked up once; what follows lives in page state.
  const initial = useQuery({
    queryKey: ['cli-authorize', request ?? '', code ?? ''],
    queryFn: () => (request ? api.cliRequest(request) : api.cliDevice(code!)),
    enabled: !!(request || code),
    retry: false,
    staleTime: Infinity,
    gcTime: 0,
    refetchOnWindowFocus: false,
  })
  const deny = useMutation({
    mutationFn: (view: CliAuthView) => api.denyCli(view.request.id),
    onSuccess: (r, view) => {
      if (r.redirect) window.location.assign(r.redirect)
      else setPhase({ step: 'denied', browser: view.request.kind === 'browser' })
    },
    onError: (e) => { if (gone(e)) setPhase({ step: 'expired' }) },
  })

  let current: Phase
  if (phase) current = phase
  else if (!request && !code) current = { step: 'enter' }
  else if (initial.data) current = viewPhase(initial.data)
  else if (initial.isPending) return <AuthSkeleton />
  else if (gone(initial.error)) current = { step: 'expired' }
  else
    return (
      <AuthLayout>
        <Callout tone="danger" action={<Button size="sm" onClick={() => initial.refetch()}>{t.common.retry}</Button>}>
          {errorText(t, initial.error)}
        </Callout>
      </AuthLayout>
    )

  const denyError = deny.error && !gone(deny.error) ? errorText(t, deny.error) : null
  return (
    <AuthLayout wide={current.step === 'consent'}>
      <div key={current.step} className="animate-reveal">
        {current.step === 'enter' && <EnterCode onFound={(view) => setPhase(viewPhase(view))} />}
        {current.step === 'confirm' && (
          <ConfirmCode view={current.view} denying={deny.isPending} denyError={denyError} onDeny={() => deny.mutate(current.view)} onConfirm={() => setPhase({ step: 'consent', view: current.view })} />
        )}
        {current.step === 'consent' && (
          <Consent
            view={current.view}
            denying={deny.isPending}
            denyError={denyError}
            onDeny={() => deny.mutate(current.view)}
            onGone={() => setPhase({ step: 'expired' })}
            onApproved={(grant, redirect) => {
              if (redirect) window.location.assign(redirect)
              setPhase({ step: 'done', view: current.view, grant, redirecting: !!redirect })
            }}
          />
        )}
        {current.step === 'done' && <Done view={current.view} grant={current.grant} redirecting={current.redirecting} />}
        {current.step === 'denied' && <Denied browser={current.browser} />}
        {current.step === 'expired' && <Expired />}
      </div>
    </AuthLayout>
  )
}

function Title({ step, title, children }: { step?: string; title: React.ReactNode; children?: React.ReactNode }) {
  return (
    <>
      {step && <p className="mb-2 font-desc text-sm text-description">{step}</p>}
      <h1 className="text-3xl font-medium text-title">{title}</h1>
      {children && <p className="mt-1 font-desc text-lg text-description">{children}</p>}
    </>
  )
}

/** Mono with the command, inside a translated sentence. */
function withCmd(render: (cmd: string) => string) {
  const [before, after] = render('\0').split('\0')
  return <>{before}<Mono className="text-title">{LOGIN_CMD}</Mono>{after}</>
}

function Fine({ items }: { items: { icon: LucideIcon; text: React.ReactNode }[] }) {
  return (
    <div className="mt-7 flex flex-col gap-2 border-t border-border-light pt-4">
      {items.map(({ icon: Icon, text }, i) => (
        <p key={i} className="flex items-start gap-2 font-desc text-xs text-description">
          <Icon className="mt-px size-3.5 shrink-0" />
          <span>{text}</span>
        </p>
      ))}
    </div>
  )
}

/** Text with its middle part linked to the account page's CLI sign-ins. */
function GrantsLink({ parts }: { parts: [string, string, string] }) {
  const me = useMe()
  const org = me.orgs[0]?.org.id
  return (
    <>
      {parts[0]}
      {org ? (
        <Link to="/o/$org/account" params={{ org }} className="text-title underline decoration-border underline-offset-2 hover:decoration-current">
          {parts[1]}
        </Link>
      ) : (
        parts[1]
      )}
      {parts[2]}
    </>
  )
}

function EnterCode({ onFound }: { onFound: (view: CliAuthView) => void }) {
  const c = useCliAuthText(), t = useT()
  const [code, setCode] = React.useState('')
  const lookup = useMutation({ mutationFn: () => api.cliDevice(code), onSuccess: onFound })
  const unknown = gone(lookup.error)
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault()
        if (userCodeComplete(code)) lookup.mutate()
      }}
    >
      <Title title={c.title}>{c.enterSub}</Title>
      <Field className="mt-7" label={c.code} htmlFor="cli-code" error={unknown ? c.codeUnknown : undefined} hint={withCmd(c.codeHint)}>
        <Input
          id="cli-code"
          autoFocus
          autoComplete="off"
          spellCheck={false}
          autoCapitalize="characters"
          placeholder="XXXX-XXXX"
          maxLength={9}
          aria-invalid={unknown || undefined}
          className="h-[52px] text-center font-mono text-2xl uppercase tracking-[0.18em]"
          value={code}
          onChange={(e) => {
            setCode(normalizeUserCode(e.target.value))
            lookup.reset()
          }}
        />
      </Field>
      {lookup.error && !unknown && <Callout tone="danger" className="mt-4">{errorText(t, lookup.error)}</Callout>}
      <Button type="submit" variant="primary" size="xl" className="mt-7 w-full" disabled={!userCodeComplete(code)} loading={lookup.isPending}>
        {c.next}
      </Button>
    </form>
  )
}

function MetaList({ rows }: { rows: { icon?: LucideIcon; label: string; value: React.ReactNode; title?: string }[] }) {
  return (
    <dl className="mt-6 grid grid-cols-1 gap-x-4 gap-y-0.5 rounded-xl bg-fill-weak p-4 sm:grid-cols-[auto_minmax(0,1fr)] sm:gap-y-2.5">
      {rows.map(({ icon: Icon, label, value, title }) => (
        <React.Fragment key={label}>
          <dt className="flex items-center gap-2 font-desc text-base text-description">
            {Icon && <Icon className="size-4 shrink-0" strokeWidth={1.8} />}
            {label}
          </dt>
          <dd className="mb-2 min-w-0 truncate text-base text-title sm:mb-0 sm:text-right" title={title}>{value}</dd>
        </React.Fragment>
      ))}
    </dl>
  )
}

function ConfirmCode({ view, denying, denyError, onDeny, onConfirm }: { view: CliAuthView; denying: boolean; denyError: string | null; onDeny: () => void; onConfirm: () => void }) {
  const c = useCliAuthText(), lang = useLang()
  const r = view.request
  const code = normalizeUserCode(r.user_code ?? '')
  return (
    <>
      <Title step={c.step(1, 2)} title={c.confirmTitle}>{withCmd(c.confirmSub)}</Title>
      <div className="mt-6 flex items-center justify-center gap-1.5" role="img" aria-label={c.codeLabel(code)}>
        {[...code].map((ch, i) =>
          ch === '-' ? (
            <i key={i} className="mx-0.5 h-0.5 w-2.5 rounded-full bg-helper" />
          ) : (
            <span key={i} className="grid h-11 w-8 place-items-center rounded-md border border-border-light bg-fill-weak font-mono text-xl font-medium text-title sm:h-[52px] sm:w-10 sm:text-2xl">
              {ch}
            </span>
          ),
        )}
      </div>
      <MetaList
        rows={[
          { icon: Terminal, label: c.client, value: view.client_name },
          { icon: Laptop, label: c.device, value: r.origin.device_name || '—' },
          { icon: Globe, label: c.ip, value: <Mono>{r.origin.ip || '—'}</Mono> },
          { icon: UserRound, label: c.userAgent, value: <Mono className="text-description">{r.origin.user_agent || '—'}</Mono>, title: r.origin.user_agent },
          { icon: Clock, label: c.started, value: c.startedValue(relTime(lang, r.created_at), relTime(lang, r.expires_at)) },
        ]}
      />
      {denyError && <Callout tone="danger" className="mt-4">{denyError}</Callout>}
      <div className="mt-7 flex flex-col-reverse gap-3 sm:flex-row">
        <Button size="xl" loading={denying} onClick={onDeny}>{c.notMe}</Button>
        <Button variant="primary" size="xl" className="sm:flex-1" disabled={denying} onClick={onConfirm}>{c.codeMatches}</Button>
      </div>
      <Fine items={[{ icon: ShieldCheck, text: c.phishing }]} />
    </>
  )
}

const GROUP_ICON: Record<ScopeGroup, LucideIcon> = {
  account: UserRound, projects: Box, deploy: Rocket, variables: KeyRound, capabilities: Layers, tokens: Ticket, other: ShieldCheck,
}
const RISK_ICON: Record<string, LucideIcon> = {
  'secrets:reveal': Eye, 'databases:read': Table2, 'databases:query': Database, terminal: SquareTerminal, 'platform:admin': Server,
}

const rowCls = 'grid cursor-pointer grid-cols-[16px_minmax(0,1fr)_auto] items-start gap-3 px-3.5 py-3 transition-colors'

/** One checkbox row: title, description, the scope's code name, and chips on the right. */
function Row({ checked, onChange, title, desc, code, icon: Icon, tail, danger }: {
  checked: boolean; onChange: (v: boolean) => void; title: React.ReactNode; desc?: React.ReactNode; code?: string
  icon?: LucideIcon; tail?: React.ReactNode; danger?: boolean
}) {
  return (
    <label className={cn(rowCls, Icon && 'grid-cols-[16px_16px_minmax(0,1fr)_auto]', danger ? 'hover:bg-danger-bg/45' : 'hover:bg-fill-weak')}>
      <Checkbox
        className={cn('mt-0.5', danger && 'checked:border-danger checked:bg-danger checked:enabled:hover:bg-danger-hover')}
        checked={checked}
        onChange={(e) => onChange(e.target.checked)}
      />
      {Icon && <Icon className="mt-0.5 size-4 text-description" strokeWidth={1.8} />}
      <span className="min-w-0">
        <span className={cn('block font-medium text-title transition-opacity', !checked && 'opacity-55')}>{title}</span>
        {desc && <span className={cn('mt-0.5 block font-desc text-description transition-opacity', !checked && 'opacity-55')}>{desc}</span>}
        {code && <span className="mt-1 block font-mono text-xs text-helper">{code}</span>}
      </span>
      <span className="mt-px flex flex-wrap justify-end gap-1.5">{tail}</span>
    </label>
  )
}

function SectionHead({ title, children }: { title: React.ReactNode; children?: React.ReactNode }) {
  return (
    <div className="mb-1 flex items-center justify-between gap-3">
      <h2 className="text-md font-medium text-title">{title}</h2>
      {children}
    </div>
  )
}

function Consent({ view, denying, denyError, onDeny, onGone, onApproved }: {
  view: CliAuthView; denying: boolean; denyError: string | null; onDeny: () => void; onGone: () => void
  onApproved: (grant: CliGrant, redirect: string) => void
}) {
  const c = useCliAuthText(), t = useT(), me = useMe()
  const [orgs, setOrgs] = React.useState<ReadonlySet<string>>(() => new Set(defaultOrgs(view)))
  const [scopes, setScopes] = React.useState<ReadonlySet<string>>(() => new Set(defaultScopes(view)))
  const [ttl, setTtl] = React.useState<CliHighRiskTtl>(() => defaultTtl(view.high_risk_ttls))
  const [password, setPassword] = React.useState('')
  const sel = { orgs, scopes, ttl, password }
  const state = selectionState(view, sel)
  const preset = presetOf(view, scopes)
  const visible = visibleScopes(view)
  const risky = visible.filter((s) => s.high_risk)
  const asked = new Set(view.request.scopes)
  const text = (s: CliScope) => c.scopeText[s.name] ?? { label: s.name, desc: '' }

  const approve = useMutation({
    mutationFn: () => api.approveCli(view.request.id, approvalBody(view, sel)),
    onSuccess: (r) => {
      setPassword('')
      onApproved(r.grant, r.redirect)
    },
    onError: (e) => { if (gone(e)) onGone() },
  })
  const err = approve.error
  const pwError = err instanceof ApiError && err.field === 'password'
  const errMsg = err && !gone(err) && !pwError ? errorText(t, err) : null

  const toggle = (set: ReadonlySet<string>, name: string, on: boolean) => {
    const next = new Set(set)
    if (on) next.add(name)
    else next.delete(name)
    return next
  }
  const applyPreset = (p: ScopePreset) => setScopes(new Set(p === 'default' ? defaultScopes(view) : readOnlyScopes(view)))
  const chosenOrgs = view.orgs.filter((o) => orgs.has(o.id)).map((o) => o.name)
  const summary = c.summary(state.count, chosenOrgs.join(c.sep))
  const device = view.request.origin.device_name || c.unnamed

  return (
    <>
      <div className="mb-5 flex items-center gap-3" aria-hidden>
        <span className="grid size-10 place-items-center rounded-[10px] bg-fill text-title"><Terminal className="size-5" strokeWidth={1.8} /></span>
        <span className="flex gap-[3px] text-helper">{[0, 1, 2].map((i) => <span key={i} className="size-[3px] rounded-full bg-current" />)}</span>
        <Logo className="size-10" />
      </div>
      <Title step={view.request.kind === 'device' ? c.step(2, 2) : undefined} title={c.consentTitle(view.client_name)}>
        {(() => {
          const [a, b, d] = c.consentSub(view.client_name, '\0', me.user.email)
          const [pre, post] = a.split('\0')
          return <>{pre}<b className="font-sans font-medium text-title">{device}</b>{post}<b className="font-sans font-medium text-title">{b}</b>{d}</>
        })()}
      </Title>

      <section className="mt-7">
        <SectionHead title={c.orgs}>
          <span className="font-desc text-description tabular-nums">{orgs.size} / {view.orgs.length}</span>
        </SectionHead>
        <p className="mb-3 font-desc text-description">{c.orgsHint}</p>
        {view.orgs.length ? (
          <div className="divide-y divide-border-light overflow-hidden rounded-xl border border-border-light">
            {view.orgs.map((o) => (
              <Row
                key={o.id}
                icon={Building2}
                checked={orgs.has(o.id)}
                onChange={(on) => setOrgs(toggle(orgs, o.id, on))}
                title={o.name}
                desc={<Mono>{o.slug}</Mono>}
                tail={<Chip>{t.roles[o.role]}</Chip>}
              />
            ))}
          </div>
        ) : (
          <Callout>{c.noOrgs}</Callout>
        )}
      </section>

      <section className="mt-7">
        <SectionHead title={c.scopes}>
          <Segmented<ScopePreset | ''>
            size="sm"
            aria-label={c.presets}
            value={preset ?? ''}
            onChange={(v) => v && applyPreset(v)}
            options={[{ value: 'default', label: c.presetDefault }, { value: 'read', label: c.presetRead }]}
          />
        </SectionHead>
        <p className="mb-3 font-desc text-description">{c.scopesHint}</p>
        <div className="overflow-hidden rounded-xl border border-border-light">
          {groupScopes(visible).map(({ group, scopes: list }, gi) => {
            const Icon = GROUP_ICON[group]
            return (
              <div key={group} className={cn(gi > 0 && 'border-t border-border-light')}>
                <div className="flex items-center gap-2 bg-fill-weak px-3.5 py-2 text-sm font-medium text-subtitle">
                  <Icon className="size-4 text-description" strokeWidth={1.8} />
                  {c.groups[group]}
                </div>
                <div className="divide-y divide-border-light border-t border-border-light">
                  {list.map((s) => (
                    <Row
                      key={s.name}
                      checked={scopes.has(s.name)}
                      onChange={(on) => setScopes(toggle(scopes, s.name, on))}
                      title={text(s).label}
                      desc={text(s).desc}
                      code={s.name}
                      tail={<>
                        {asked.has(s.name) && !s.default && <Chip dashed>{c.requested}</Chip>}
                        <Chip>{s.read_only ? c.read : c.write}</Chip>
                      </>}
                    />
                  ))}
                </div>
              </div>
            )
          })}
        </div>

        {risky.length > 0 && (
          <div className="mt-3 overflow-hidden rounded-xl border border-danger-line bg-danger-wash">
            <div className="flex gap-2.5 p-3.5">
              <TriangleAlert className="mt-0.5 size-4 shrink-0 text-danger-fg" strokeWidth={1.8} />
              <div>
                <div className="font-medium text-title">{c.highRisk}</div>
                <div className="mt-0.5 font-desc text-description">{c.highRiskHint}</div>
              </div>
            </div>
            <div className="divide-y divide-danger-line border-t border-danger-line">
              {risky.map((s) => (
                <Row
                  key={s.name}
                  danger
                  icon={RISK_ICON[s.name] ?? TriangleAlert}
                  checked={scopes.has(s.name)}
                  onChange={(on) => setScopes(toggle(scopes, s.name, on))}
                  title={text(s).label}
                  desc={text(s).desc}
                  code={s.name}
                  tail={<>
                    {asked.has(s.name) && <Chip dashed>{c.requested}</Chip>}
                    {s.step_up && <Chip className="border-danger-border bg-danger-bg text-danger-fg">{c.needsPassword}</Chip>}
                  </>}
                />
              ))}
            </div>
            {state.highRisk.length > 0 && (
              <div className="grid gap-3 border-t border-danger-line p-3.5">
                <div className="grid gap-3 sm:grid-cols-2">
                  <Field label={c.ttl} htmlFor="cli-ttl">
                    <NativeSelect id="cli-ttl" value={ttl} onChange={(e) => setTtl(e.target.value as CliHighRiskTtl)}>
                      {view.high_risk_ttls.map((v) => <option key={v} value={v}>{c.ttls[v] ?? v}</option>)}
                    </NativeSelect>
                  </Field>
                  {state.stepUp && (
                    <Field label={c.password} htmlFor="cli-password" error={pwError ? c.wrongPassword : undefined}>
                      <Input
                        id="cli-password"
                        type="password"
                        autoComplete="current-password"
                        maxLength={1024}
                        aria-invalid={pwError || undefined}
                        value={password}
                        onChange={(e) => {
                          setPassword(e.target.value)
                          if (pwError) approve.reset()
                        }}
                      />
                    </Field>
                  )}
                </div>
                <p className="font-desc text-xs text-helper">{c.ttlHint}</p>
              </div>
            )}
          </div>
        )}
      </section>

      <p className="mt-3 font-desc text-description">
        {!orgs.size ? c.pickOrg : !state.count ? c.pickScope : <>
          {summary[0]}<b className="font-sans font-medium text-title">{summary[1]}</b>{summary[2]}<b className="font-sans font-medium text-title">{summary[3]}</b>
          {state.highRisk.length ? <span className="text-danger-fg">{c.summaryRisk(state.highRisk.length, c.ttlAfter[ttl] ?? ttl)}</span> : c.summaryNoRisk}
        </>}
      </p>
      {(errMsg || denyError) && <Callout tone="danger" className="mt-4">{errMsg ?? denyError}</Callout>}
      <div className="mt-7 flex flex-col-reverse gap-3 sm:flex-row">
        <Button size="xl" loading={denying} disabled={approve.isPending} onClick={onDeny}>{c.deny}</Button>
        <Button variant="primary" size="xl" className="sm:flex-1" disabled={!state.canApprove || denying} loading={approve.isPending} onClick={() => approve.mutate()}>
          {state.highRisk.length ? c.approveRisk(state.highRisk.length) : c.approve}
        </Button>
      </div>
      <Fine items={[{ icon: Timer, text: c.fineToken }, { icon: ShieldCheck, text: <GrantsLink parts={c.fineRevoke} /> }]} />
    </>
  )
}

function ResultIcon({ ok }: { ok?: boolean }) {
  const Icon = ok ? CircleCheck : CircleX
  return (
    <span className={cn('mb-5 grid size-12 place-items-center rounded-full', ok ? 'bg-success-bg text-success-fg' : 'bg-fill text-subtitle')}>
      <Icon className="size-6" strokeWidth={1.8} />
    </span>
  )
}

function Done({ view, grant, redirecting }: { view: CliAuthView; grant: CliGrant; redirecting: boolean }) {
  const c = useCliAuthText(), lang = useLang()
  const names = (ids: string[]) => ids.map((id) => view.orgs.find((o) => o.id === id)?.name ?? id).join(c.sep)
  const risky = view.scopes.filter((s) => s.high_risk && grant.scopes.includes(s.name)).map((s) => c.scopeText[s.name]?.label ?? s.name)
  const after = grant.high_risk_expires_at ? relTime(lang, grant.high_risk_expires_at) : ''
  return (
    <>
      <ResultIcon ok />
      <Title title={c.doneTitle(view.client_name)}>{redirecting ? c.returning : c.doneSub}</Title>
      <MetaList
        rows={[
          { label: c.device, value: grant.device_name || view.request.origin.device_name || c.unnamed },
          { label: c.orgs, value: names(grant.org_ids) || '—' },
          { label: c.scopes, value: c.scopesCount(grant.scopes.length) },
          { label: c.highRisk, value: risky.length ? c.riskUntil(risky.join(c.sep), after) : c.none },
        ]}
      />
      <Fine items={[{ icon: ShieldCheck, text: <GrantsLink parts={c.notYou} /> }]} />
    </>
  )
}

function Denied({ browser }: { browser: boolean }) {
  const c = useCliAuthText()
  return (
    <>
      <ResultIcon />
      <Title title={c.deniedTitle}>{browser ? c.deniedSubBrowser : c.deniedSub}</Title>
      <Fine items={[{ icon: ShieldCheck, text: c.deniedFine }]} />
    </>
  )
}

function Expired() {
  const c = useCliAuthText()
  return (
    <>
      <span className="mb-5 grid size-12 place-items-center rounded-full bg-fill text-subtitle"><Timer className="size-6" strokeWidth={1.8} /></span>
      <Title title={c.expiredTitle}>{c.expiredSub}</Title>
      <pre className="mt-5 rounded-md border border-border-light bg-fill-weak px-3.5 py-3 font-mono text-sm text-title">
        <span className="select-none text-helper">$ </span>{LOGIN_CMD}
      </pre>
    </>
  )
}
