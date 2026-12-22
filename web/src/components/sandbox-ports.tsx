import * as React from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { ExternalLink, Globe, Lock, Plus, Trash2, Unlock } from 'lucide-react'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { Sandbox } from '@/lib/types'
import { safeHttpUrl } from '@/lib/utils'
import { errorText, useT } from '@/i18n'
import { useSandboxText } from '@/i18n/sandboxes'
import { toastError } from '@/components/toast-error'
import { CopyButton, Mono } from '@/components/common'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardHeader } from '@/components/ui/card'
import { Callout, toast } from '@/components/ui/feedback'
import { Field, Input } from '@/components/ui/input'
import { Switch } from '@/components/ui/menu'

const MAX_PORTS = 2

/** Builds a safe one-time preview URL carrying `_berth_sandbox_token` in the query string. */
export function protectedPreviewUrl(rawUrl: string, token: string): string | undefined {
  const base = safeHttpUrl(rawUrl)
  if (!base || !token) return undefined
  const u = new URL(base)
  const path = u.pathname || '/'
  const sep = u.search ? '&' : '?'
  return `${u.origin}${path}${u.search}${sep}_berth_sandbox_token=${encodeURIComponent(token)}${u.hash}`
}

export function SandboxPortsPanel({
  org,
  sandbox,
  canOperate,
}: {
  org: string
  sandbox: Sandbox
  canOperate: boolean
}) {
  const t = useT()
  const st = useSandboxText()
  const qc = useQueryClient()
  const isRunning = sandbox.status === 'running'
  const ports = sandbox.preview_ports ?? []

  const [portInput, setPortInput] = React.useState('3000')
  const [isProtected, setIsProtected] = React.useState(true)
  // Hard Rule 3: Expose requests bypass TanStack MutationCache so one-time access tokens live ONLY
  // in ephemeral component state, never browser storage or query/mutation caches.
  const [exposing, setExposing] = React.useState(false)
  const [togglingPort, setTogglingPort] = React.useState<number | null>(null)
  const [exposeError, setExposeError] = React.useState<unknown>(null)
  const [createdToken, setCreatedToken] = React.useState<{ port: number; url: string; token: string } | null>(null)
  const exposeAbortRef = React.useRef<AbortController | null>(null)
  const exposeBusyRef = React.useRef(false)

  React.useEffect(() => {
    setCreatedToken(null)
    setExposeError(null)
    return () => {
      exposeAbortRef.current?.abort()
      exposeAbortRef.current = null
      exposeBusyRef.current = false
      setCreatedToken(null)
    }
  }, [org, sandbox.id])

  const handleExposePort = async (containerPort: number, nextProtected: boolean, isToggle: boolean) => {
    if (exposeBusyRef.current) return
    exposeAbortRef.current?.abort()
    const ctl = new AbortController()
    exposeAbortRef.current = ctl
    exposeBusyRef.current = true
    setExposeError(null)
    if (isToggle) setTogglingPort(containerPort)
    else setExposing(true)
    try {
      const res = await api.exposeSandboxPort(
        org,
        sandbox.id,
        { container_port: containerPort, protected: nextProtected },
        ctl.signal,
      )
      if (ctl.signal.aborted) return
      if (res.access_token) {
        setCreatedToken({
          port: res.port.container_port,
          url: res.url,
          token: res.access_token,
        })
      } else if (!nextProtected) {
        setCreatedToken((prev) => (prev?.port === containerPort ? null : prev))
      }
      if (!isToggle) setPortInput('')
      void qc.invalidateQueries({ queryKey: qk.sandbox(org, sandbox.id) })
      toast(isToggle ? st.ports.protectionUpdated : st.ports.exposed)
    } catch (e) {
      if (ctl.signal.aborted) return
      if (e instanceof DOMException && e.name === 'AbortError') return
      setExposeError(e)
      toastError(t, e)
    } finally {
      if (exposeAbortRef.current === ctl) {
        exposeAbortRef.current = null
        exposeBusyRef.current = false
        setExposing(false)
        setTogglingPort(null)
      }
    }
  }

  const unexpose = useMutation({
    mutationFn: (port: number) => api.unexposeSandboxPort(org, sandbox.id, port),
    onSuccess: (_res, port) => {
      setCreatedToken((prev) => (prev?.port === port ? null : prev))
      void qc.invalidateQueries({ queryKey: qk.sandbox(org, sandbox.id) })
      toast(st.ports.unexposed)
    },
    onError: (e) => toastError(t, e),
  })

  const portNum = Number(portInput)
  const validPort = Number.isInteger(portNum) && portNum >= 1 && portNum <= 65535
  const atLimit = ports.length >= MAX_PORTS
  const tokenPlainUrl = createdToken ? safeHttpUrl(createdToken.url) : undefined
  const tokenOpenUrl = createdToken ? protectedPreviewUrl(createdToken.url, createdToken.token) : undefined

  return (
    <Card className="border-t border-border-light pt-2">
      <CardHeader icon={<Globe />} title={st.ports.title} description={st.ports.description} />
      <CardBody className="flex flex-col gap-4">
        {createdToken && (
          <Callout tone="warn" title={st.ports.tokenTitle}>
            <p className="text-sm">
              {st.ports.tokenBodyBefore}
              <code className="rounded bg-surface px-1 py-0.5 font-mono text-xs text-title">
                X-Berth-Sandbox-Token
              </code>
              {st.ports.tokenBodyAfter}
            </p>
            <div className="mt-2 flex flex-col gap-2">
              {tokenPlainUrl && (
                <div className="flex min-w-0 items-center gap-1.5 text-xs">
                  <span className="shrink-0 font-medium text-subtitle">{st.ports.plainUrl}:</span>
                  <a
                    href={tokenPlainUrl}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="inline-flex min-w-0 items-center gap-1 truncate font-mono text-title underline decoration-border underline-offset-4 hover:text-primary"
                  >
                    <span className="truncate">{tokenPlainUrl}</span>
                    <ExternalLink className="size-3 shrink-0" />
                  </a>
                  <CopyButton value={tokenPlainUrl} className="-my-1 shrink-0" />
                </div>
              )}
              <div className="flex flex-wrap items-center gap-2">
                <div className="flex min-w-0 max-w-full items-center gap-1 rounded-md border border-border-light bg-surface py-1 pl-3 pr-1">
                  <Mono className="truncate text-xs text-title">{createdToken.token}</Mono>
                  <CopyButton value={createdToken.token} ariaLabel={st.ports.copyToken} className="shrink-0" />
                </div>
                {tokenOpenUrl && (
                  <Button asChild size="xs" variant="primary">
                    <a href={tokenOpenUrl} target="_blank" rel="noopener noreferrer">
                      <ExternalLink className="size-3" />
                      {st.ports.openWithToken}
                    </a>
                  </Button>
                )}
                <Button type="button" size="xs" variant="secondary" onClick={() => setCreatedToken(null)}>
                  {st.ports.tokenDismiss}
                </Button>
              </div>
            </div>
          </Callout>
        )}

        {exposeError !== null && (
          <Callout tone="danger">{errorText(t, exposeError)}</Callout>
        )}

        {canOperate && isRunning && (
          <form
            onSubmit={(e) => {
              e.preventDefault()
              if (validPort && !atLimit) void handleExposePort(portNum, isProtected, false)
            }}
            className="flex flex-col gap-3 rounded-lg border border-border-light bg-fill-weak p-3.5 sm:flex-row sm:items-end"
          >
            <Field label={st.ports.portLabel} htmlFor="sbx-preview-port" className="sm:w-44">
              <Input
                id="sbx-preview-port"
                inputSize="md"
                type="number"
                min={1}
                max={65535}
                disabled={atLimit || exposing || togglingPort !== null}
                placeholder={st.ports.portPlaceholder}
                value={portInput}
                onChange={(e) => setPortInput(e.target.value)}
              />
            </Field>
            <label className="flex flex-1 items-start gap-3 py-1">
              <Switch
                aria-label={st.ports.protectedLabel}
                checked={isProtected}
                disabled={atLimit || exposing || togglingPort !== null}
                onCheckedChange={setIsProtected}
                className="mt-0.5 shrink-0"
              />
              <span className="min-w-0">
                <span className="block text-sm font-medium text-title">{st.ports.protectedLabel}</span>
                <span className="block font-desc text-xs text-description">{st.ports.protectedHint}</span>
              </span>
            </label>
            <Button
              type="submit"
              size="md"
              variant="primary"
              disabled={!validPort || atLimit || togglingPort !== null}
              loading={exposing}
              className="shrink-0"
            >
              <Plus className="size-4" />
              {st.ports.expose}
            </Button>
          </form>
        )}

        {atLimit && isRunning && (
          <p className="font-desc text-xs text-description">{st.ports.limitReached}</p>
        )}

        {ports.length === 0 ? (
          <p className="font-desc text-sm text-description">{st.ports.empty}</p>
        ) : (
          <ul className="divide-y divide-border-light rounded-lg border border-border-light bg-fill-weak/50">
            {ports.map((p) => {
              const href = safeHttpUrl(`https://${p.hostname}`)
              return (
                <li
                  key={p.container_port}
                  className="flex flex-wrap items-center justify-between gap-3 px-4 py-3"
                >
                  <div className="min-w-0 flex-1 space-y-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <Mono className="text-sm font-medium text-title">:{p.container_port}</Mono>
                      <Badge tone={p.protected ? 'ok' : 'warn'}>
                        {p.protected ? <Lock className="size-3" /> : <Unlock className="size-3" />}
                        {p.protected ? st.ports.protectedBadge : st.ports.publicBadge}
                      </Badge>
                    </div>
                    {href && (
                      <div className="flex min-w-0 items-center gap-1">
                        <a
                          href={href}
                          target="_blank"
                          rel="noopener noreferrer"
                          className="inline-flex min-w-0 items-center gap-1 truncate font-mono text-xs text-subtitle underline decoration-border underline-offset-4 hover:text-title"
                        >
                          <span className="truncate">{href}</span>
                          <ExternalLink className="size-3 shrink-0" />
                        </a>
                        <CopyButton value={href} className="-my-1 shrink-0" />
                      </div>
                    )}
                  </div>
                  {canOperate && (
                    <div className="flex shrink-0 flex-wrap items-center gap-1.5">
                      {isRunning && (
                        <Button
                          type="button"
                          size="sm"
                          variant="secondary"
                          disabled={exposing || (togglingPort !== null && togglingPort !== p.container_port)}
                          loading={togglingPort === p.container_port}
                          onClick={() => void handleExposePort(p.container_port, !p.protected, true)}
                        >
                          {p.protected ? <Unlock className="size-3.5" /> : <Lock className="size-3.5" />}
                          {p.protected ? st.ports.makePublic : st.ports.makeProtected}
                        </Button>
                      )}
                      <Button
                        type="button"
                        size="sm"
                        variant="danger-ghost"
                        loading={unexpose.isPending && unexpose.variables === p.container_port}
                        onClick={() => unexpose.mutate(p.container_port)}
                      >
                        <Trash2 className="size-3.5" />
                        {st.ports.unexpose}
                      </Button>
                    </div>
                  )}
                </li>
              )
            })}
          </ul>
        )}
      </CardBody>
    </Card>
  )
}
