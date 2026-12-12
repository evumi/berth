import { useMemo } from 'react'
import { Plus, Trash2 } from 'lucide-react'
import { useT } from '@/i18n'
import type { StaticRedirect } from '@/lib/types'
import type { StaticSiteFormValue } from '../static-site-fields'
import { Button } from '../ui/button'
import { Field, Input, NativeSelect } from '../ui/input'
import { Switch } from '../ui/menu'

function redirectTarget(rule: StaticRedirect, path: string) {
  if (!rule.from || !rule.to) return
  const segments = path.split('/')
  const pattern = rule.from.trim().split('/')
  const vars = new Map<string, string>()
  if (pattern.at(-1) !== '*' && pattern.length !== segments.length) return
  for (const [index, part] of pattern.entries()) {
    if (part === '*') {
      vars.set('splat', segments.slice(index).join('/'))
      break
    }
    const value = segments[index]
    if (part.startsWith(':') && value) vars.set(part.slice(1), value)
    else if (part !== value) return
  }
  return rule.to.trim().replace(/:(\w+)/g, (orig, key) => vars.get(key) ?? orig)
}

// Mirror staticbundle's first-match walk. A concrete non-forced 200 catch-all
// serves the target file and does not re-enter itself on subsequent hops.
export function redirectCycle(rules: StaticRedirect[]) {
  return rules.findIndex((start) => {
    let current = start.from
      .trim()
      .split('/')
      .map((s) => (s === '*' ? '__splat__' : s.startsWith(':') ? '__param__' : s))
      .join('/')
    const seen = new Set([current])
    for (let hop = 0; hop < 10; hop++) {
      let target: string | undefined
      for (const rule of rules) {
        if (hop && rule.status === 200 && !rule.force && rule.from.endsWith('/*') && !rule.to.includes(':')) continue
        target = redirectTarget(rule, current)
        if (target !== undefined) {
          if (rule.status === 404) return false
          break
        }
      }
      if (!target?.startsWith('/')) return false
      if (target.length > 4096) return true
      current = target.split('?')[0]!.replace(/\/+$/, '') || '/'
      if (seen.has(current)) return true
      seen.add(current)
    }
    return true
  })
}

function replaceRow<T>(rows: T[], index: number, next?: T) {
  return next === undefined ? rows.filter((_, i) => i !== index) : rows.map((row, i) => (i === index ? next : row))
}

function Remove({ label, onClick }: { label: string; onClick: () => void }) {
  return (
    <Button type="button" variant="ghost" size="icon-lg" title={label} aria-label={label} onClick={onClick}>
      <Trash2 />
    </Button>
  )
}

export function StaticRules({
  value,
  onChange,
  disabled,
}: {
  value: StaticSiteFormValue
  onChange: (next: StaticSiteFormValue) => void
  disabled?: boolean
}) {
  const w = useT().staticSite.workbench
  const { redirects, headers } = value
  const cycle = useMemo(() => redirectCycle(redirects), [redirects])
  function updateRedirect(index: number, patch?: Partial<StaticRedirect>) {
    onChange({ ...value, redirects: replaceRow(redirects, index, patch && { ...redirects[index]!, ...patch }) })
  }
  function updateHeader(index: number, next?: (typeof headers)[number]) {
    onChange({ ...value, headers: replaceRow(headers, index, next) })
  }
  const blank = { name: '', value: '' }
  const isolation = [
    { name: 'Cross-Origin-Opener-Policy', value: 'same-origin' },
    { name: 'Cross-Origin-Embedder-Policy', value: 'require-corp' },
  ]
  return (
    <fieldset disabled={disabled} className="@container/rules flex min-w-0 flex-col gap-6">
      <section className="grid min-w-0 grid-cols-1 gap-3 border-t border-border-light pt-4">
        <p className="font-desc text-sm text-subtitle">{w.ruleHint}</p>
        <h3 className="text-base font-medium text-title">
          {w.redirects} <code className="font-mono text-xs text-description">_redirects</code>
        </h3>
        {redirects.map((r, i) => (
          <div
            key={i}
            className="grid min-w-0 grid-cols-1 items-end gap-3 border-b border-border-light pb-3 @[42rem]/rules:grid-cols-[1fr_1fr_auto]"
          >
            <Field label={w.from}>
              <Input
                aria-label={w.from}
                required
                maxLength={512}
                placeholder="/old/*"
                value={r.from}
                onChange={(e) => updateRedirect(i, { from: e.target.value })}
              />
            </Field>
            <Field label={w.to} error={cycle === i ? w.cycle : undefined}>
              <Input
                aria-label={w.to}
                required
                maxLength={2048}
                placeholder="/new/:splat"
                value={r.to}
                onChange={(e) => updateRedirect(i, { to: e.target.value })}
                ref={(el) => {
                  el?.setCustomValidity(cycle === i ? w.cycle : '')
                }}
                aria-invalid={cycle === i}
              />
            </Field>
            <div className="flex flex-wrap items-end gap-3">
              <Field label={w.code}>
                <NativeSelect
                  aria-label={w.code}
                  value={r.status || 302}
                  onChange={(e) => updateRedirect(i, { status: Number(e.target.value) })}
                >
                  {[200, 301, 302, 307, 308, 404].map((status) => (
                    <option key={status} value={status}>
                      {status}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
              <label className="flex h-10 items-center gap-2 text-sm text-title">
                <Switch
                  aria-label={w.force}
                  disabled={disabled}
                  checked={!!r.force}
                  onCheckedChange={(force) => updateRedirect(i, { force })}
                />
                {w.force}
              </label>
              <Remove label={w.remove} onClick={() => updateRedirect(i)} />
            </div>
          </div>
        ))}
        <Button
          className="justify-self-start"
          type="button"
          variant="outline"
          onClick={() => onChange({ ...value, redirects: [...redirects, { from: '', to: '', status: 301 }] })}
        >
          <Plus />
          {w.addRedirect}
        </Button>
      </section>
      <section className="grid min-w-0 grid-cols-1 gap-4 border-t border-border-light pt-4">
        <h3 className="text-base font-medium text-title">
          {w.headers} <code className="font-mono text-xs text-description">_headers</code>
        </h3>
        {headers.map((row, i) => {
          const updatePair = (j: number, next?: typeof blank) =>
            updateHeader(i, { ...row, pairs: replaceRow(row.pairs, j, next) })
          return (
            <div key={i} className="grid min-w-0 grid-cols-1 gap-3 border-b border-border-light pb-4">
              <div className="flex items-end gap-3">
                <Field label={w.pattern} className="min-w-0 flex-1">
                  <Input
                    required
                    aria-label={w.pattern}
                    maxLength={512}
                    placeholder="/assets/*"
                    value={row.path}
                    onChange={(e) => updateHeader(i, { ...row, path: e.target.value })}
                  />
                </Field>
                <Remove label={w.remove} onClick={() => updateHeader(i)} />
              </div>
              {row.pairs.map((pair, j) => {
                const duplicate =
                  !!pair.name && row.pairs.slice(0, j).some((p) => p.name.trim().toLowerCase() === pair.name.trim().toLowerCase())
                return (
                  <div key={j} className="grid grid-cols-[1fr_auto] items-end gap-3 @[32rem]/rules:grid-cols-[1fr_1fr_auto]">
                    <Field
                      className="col-span-2 @[32rem]/rules:col-span-1"
                      label={w.key}
                      error={duplicate ? w.duplicate : undefined}
                    >
                      <Input
                        required
                        aria-label={w.key}
                        value={pair.name}
                        placeholder="Cache-Control"
                        onChange={(e) => updatePair(j, { ...pair, name: e.target.value })}
                        ref={(el) => {
                          el?.setCustomValidity(duplicate ? w.duplicate : '')
                        }}
                        aria-invalid={duplicate}
                      />
                    </Field>
                    <Field label={w.value}>
                      <Input
                        required
                        aria-label={w.value}
                        value={pair.value}
                        placeholder="max-age=3600"
                        onChange={(e) => updatePair(j, { ...pair, value: e.target.value })}
                      />
                    </Field>
                    {row.pairs.length > 1 && <Remove label={w.removePair} onClick={() => updatePair(j)} />}
                  </div>
                )
              })}
              <Button
                type="button"
                className="justify-self-start"
                variant="ghost"
                onClick={() => updateHeader(i, { ...row, pairs: [...row.pairs, blank] })}
              >
                <Plus />
                {w.addHeader}
              </Button>
            </div>
          )
        })}
        <div className="flex flex-wrap gap-2">
          <Button
            type="button"
            variant="outline"
            onClick={() => onChange({ ...value, headers: [...headers, { path: '/*', pairs: [blank] }] })}
          >
            <Plus />
            {w.addPath}
          </Button>
          <Button
            type="button"
            variant="outline"
            onClick={() => onChange({ ...value, headers: [...headers, { path: '/*', pairs: isolation }] })}
          >
            <Plus />
            {w.isolation}
          </Button>
        </div>
      </section>
    </fieldset>
  )
}
