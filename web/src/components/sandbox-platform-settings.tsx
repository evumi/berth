import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { SandboxPlatformSettings } from '@/lib/types'
import { useT } from '@/i18n'
import { useSandboxText } from '@/i18n/sandboxes'
import { toastError } from '@/components/toast-error'
import { ErrorState, Mono } from '@/components/common'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { Checkbox, Input } from '@/components/ui/input'
import { Callout, Skeleton, toast } from '@/components/ui/feedback'
import { Switch } from '@/components/ui/menu'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'

const BUILTIN_TEMPLATES = [
  { key: 'python', label: 'Python 3.13', image: 'python:3.13-slim' },
  { key: 'node', label: 'Node.js 22', image: 'node:22-slim' },
  { key: 'bun', label: 'Bun', image: 'oven/bun:1-slim' },
  { key: 'go', label: 'Go 1.25', image: 'golang:1.25-alpine' },
  { key: 'rust', label: 'Rust 1.86', image: 'rust:1.86-slim' },
  { key: 'base', label: 'Base (Ubuntu 24.04)', image: 'ubuntu:24.04' },
  { key: 'alpine', label: 'Alpine 3.21', image: 'alpine:3.21' },
] as const

/** Matches org-scoped `qk.sandboxTemplates(org)` keys so `allow_standard_runtime` updates immediately. */
export function isSandboxTemplatesQueryKey(queryKey: readonly unknown[]): boolean {
  return (
    (queryKey[0] === 'org' && queryKey[2] === 'sandboxes' && queryKey[3] === 'templates') ||
    queryKey[0] === 'sandbox-templates'
  )
}

export function PlatformSandboxSettingsSection() {
  const t = useT()
  const st = useSandboxText()
  const qc = useQueryClient()
  const query = useQuery(q.platformSandboxSettings())

  const [allowStandard, setAllowStandard] = React.useState(false)
  const [prepull, setPrepull] = React.useState<string[]>([])
  const [warmPool, setWarmPool] = React.useState<Record<string, string>>({})
  const [dirty, setDirty] = React.useState(false)

  const syncFrom = React.useCallback((s: SandboxPlatformSettings) => {
    setAllowStandard(!!s.allow_standard_runtime)
    setPrepull(s.prepull_templates ? [...s.prepull_templates] : [])
    const wp: Record<string, string> = {}
    for (const tpl of BUILTIN_TEMPLATES) {
      wp[tpl.key] = String(s.warm_pool?.[tpl.key] ?? 0)
    }
    setWarmPool(wp)
    setDirty(false)
  }, [])

  React.useEffect(() => {
    if (query.data && !dirty) syncFrom(query.data)
  }, [query.data, dirty, syncFrom])

  const save = useMutation({
    mutationFn: () => {
      const nextWarmPool: Record<string, number> = {}
      for (const tpl of BUILTIN_TEMPLATES) {
        const count = Math.max(0, Math.min(32, Math.floor(Number(warmPool[tpl.key]) || 0)))
        if (count > 0) nextWarmPool[tpl.key] = count
      }
      return api.putPlatformSandboxSettings({
        allow_standard_runtime: allowStandard,
        prepull_templates: prepull,
        warm_pool: nextWarmPool,
      })
    },
    onSuccess: (res) => {
      qc.setQueryData(qk.platformSandboxSettings, res)
      void qc.invalidateQueries({
        predicate: (entry) => isSandboxTemplatesQueryKey(entry.queryKey),
      })
      syncFrom(res)
      toast(st.platform.saved)
    },
    onError: (e) => toastError(t, e),
  })

  if (query.isPending) {
    return (
      <Card>
        <CardHeader className={SEC_HEAD} title={st.platform.title} description={st.platform.description} />
        <CardBody className={`${SEC_BODY} space-y-3`}>
          <Skeleton className="h-9 w-full" />
          <Skeleton className="h-24 w-full" />
        </CardBody>
      </Card>
    )
  }

  if (query.isError) {
    return <ErrorState error={query.error} onRetry={() => query.refetch()} />
  }

  const togglePrepull = (key: string, checked: boolean) => {
    setPrepull((prev) => (checked ? Array.from(new Set([...prev, key])) : prev.filter((k) => k !== key)))
    setDirty(true)
  }

  return (
    <Card>
      <CardHeader className={SEC_HEAD} title={st.platform.title} description={st.platform.description} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-6`}>
        <div className="flex flex-col gap-3">
          <label className="flex items-start justify-between gap-4">
            <span className="min-w-0">
              <span className="block text-base font-medium text-title">{st.platform.allowStandard}</span>
              <span className="mt-0.5 block font-desc text-sm text-description">{st.platform.allowStandardHint}</span>
            </span>
            <Switch
              aria-label={st.platform.allowStandard}
              checked={allowStandard}
              onCheckedChange={(v) => {
                setAllowStandard(v)
                setDirty(true)
              }}
              className="mt-0.5 shrink-0"
            />
          </label>
          {allowStandard && <Callout tone="warn">{st.platform.allowStandardWarning}</Callout>}
        </div>

        <div className="flex flex-col gap-3 border-t border-border-light pt-5">
          <div>
            <h4 className="text-base font-medium text-title">{st.platform.prepullTitle}</h4>
            <p className="mt-0.5 font-desc text-sm text-description">{st.platform.prepullHint}</p>
          </div>
          <div className="grid gap-2.5 sm:grid-cols-2">
            {BUILTIN_TEMPLATES.map((tpl) => {
              const checked = prepull.includes(tpl.key)
              return (
                <label
                  key={tpl.key}
                  className="flex cursor-pointer items-center gap-3 rounded-lg border border-border-light bg-fill-weak px-3.5 py-2.5 transition-colors hover:border-border"
                >
                  <Checkbox
                    checked={checked}
                    onChange={(e) => togglePrepull(tpl.key, e.target.checked)}
                  />
                  <span className="min-w-0 flex-1">
                    <span className="block text-sm font-medium text-title">{tpl.label}</span>
                    <Mono className="block truncate text-xs text-description">{tpl.image}</Mono>
                  </span>
                </label>
              )
            })}
          </div>
        </div>

        <div className="flex flex-col gap-3 border-t border-border-light pt-5">
          <div>
            <h4 className="text-base font-medium text-title">{st.platform.warmPoolTitle}</h4>
            <p className="mt-0.5 font-desc text-sm text-description">{st.platform.warmPoolHint}</p>
          </div>
          <Callout tone="info">{st.platform.warmPoolMemoryNote}</Callout>
          <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
            {BUILTIN_TEMPLATES.map((tpl) => (
              <div
                key={tpl.key}
                className="flex items-center justify-between gap-3 rounded-lg border border-border-light bg-fill-weak px-3.5 py-2.5"
              >
                <div className="min-w-0">
                  <label htmlFor={`wp-${tpl.key}`} className="block truncate text-sm font-medium text-title">
                    {tpl.label}
                  </label>
                  <Mono className="block truncate text-xs text-description">{tpl.key}</Mono>
                </div>
                <Input
                  id={`wp-${tpl.key}`}
                  inputSize="sm"
                  type="number"
                  min={0}
                  max={32}
                  aria-label={`${tpl.label} ${st.platform.warmPoolCount}`}
                  value={warmPool[tpl.key] ?? '0'}
                  onChange={(e) => {
                    setWarmPool((prev) => ({ ...prev, [tpl.key]: e.target.value }))
                    setDirty(true)
                  }}
                  className="w-20 text-right tabular-nums"
                />
              </div>
            ))}
          </div>
        </div>
      </CardBody>
      <CardFooter className={SEC_FOOT}>
        <span />
        <div className="flex shrink-0 gap-2">
          <Button
            type="button"
            size="sm"
            variant="ghost"
            disabled={!dirty}
            onClick={() => query.data && syncFrom(query.data)}
          >
            {t.common.cancel}
          </Button>
          <Button
            type="button"
            size="sm"
            variant="primary"
            disabled={!dirty}
            loading={save.isPending}
            onClick={() => save.mutate()}
          >
            {t.common.save}
          </Button>
        </div>
      </CardFooter>
    </Card>
  )
}
