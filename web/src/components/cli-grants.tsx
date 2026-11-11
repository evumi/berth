import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Bot, KeyRound, Laptop } from 'lucide-react'
import { api } from '@/lib/api'
import { HIGH_RISK_SCOPES, highRiskState, isMcpGrant } from '@/lib/cli-auth'
import type { CliGrant } from '@/lib/types'
import { cn } from '@/lib/utils'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { useCliAuthText } from '@/i18n/cli-auth'
import { ErrorState, Mono } from './common'
import { ConfirmDialog } from './confirm'
import { toastError, useMe } from './shell'
import { Badge, Chip } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody } from './ui/card'
import { EmptyState, Skeleton, toast } from './ui/feedback'
import { SEC_BODY } from './project-settings'

const GRANTS_KEY = ['cli-grants'] as const

/** The user's authorized clients (OAuth grants): Berth CLIs and MCP clients, each revocable. */
export function CliGrantsSection() {
  const c = useCliAuthText(), t = useT(), qc = useQueryClient()
  const grants = useQuery({ queryKey: GRANTS_KEY, queryFn: api.cliGrants })
  const [revoking, setRevoking] = React.useState<CliGrant>()
  const revoke = useMutation({
    mutationFn: (id: string) => api.revokeCliGrant(id),
    onSuccess: () => {
      setRevoking(undefined)
      toast(c.revoked)
      void qc.invalidateQueries({ queryKey: GRANTS_KEY })
    },
    onError: (e) => toastError(t, e),
  })
  const items = grants.data?.items ?? []
  return (
    <Card data-testid="cli-grants">
      <CardBody className={`${SEC_BODY} flex flex-col gap-3 pt-5 max-sm:pt-4`}>
        <div className="min-w-0">
          <h3 className="flex items-center gap-1.5 text-base font-medium text-title">
            <KeyRound className="size-4 text-description" aria-hidden />
            {c.grants}
          </h3>
          <p className="mt-0.5 font-desc text-xs text-description">{c.grantsHint}</p>
        </div>
        {grants.isPending ? (
          <div className="flex flex-col gap-2 rounded-lg border border-border-light p-3">
            <Skeleton className="h-4 w-48" />
            <Skeleton className="h-4 w-72 max-w-full" />
          </div>
        ) : grants.isError ? (
          <ErrorState error={grants.error} onRetry={() => grants.refetch()} />
        ) : items.length === 0 ? (
          <EmptyState
            icon={KeyRound}
            title={c.noGrants}
            body={(() => {
              const [pre, post] = c.noGrantsHint('\0').split('\0')
              return <>{pre}<Mono className="text-title">berth auth login</Mono>{post}</>
            })()}
            className="rounded-lg border border-dashed border-border py-8"
          />
        ) : (
          <ul aria-label={c.grants} className="divide-y divide-border-light">
            {items.map((g) => <GrantRow key={g.id} grant={g} onRevoke={() => setRevoking(g)} />)}
          </ul>
        )}
      </CardBody>
      <ConfirmDialog
        open={!!revoking}
        onOpenChange={(v) => !v && setRevoking(undefined)}
        title={revoking && isMcpGrant(revoking) ? c.revokeTitleApp(revoking.client_name) : c.revokeTitle(revoking?.device_name || c.unnamed)}
        body={revoking && isMcpGrant(revoking) ? c.revokeBodyApp : c.revokeBody}
        confirmLabel={c.revoke}
        danger
        loading={revoke.isPending}
        onConfirm={() => revoking && revoke.mutate(revoking.id)}
      />
    </Card>
  )
}

function GrantRow({ grant: g, onRevoke }: { grant: CliGrant; onRevoke: () => void }) {
  const c = useCliAuthText(), lang = useLang(), me = useMe()
  const risk = highRiskState(g)
  const app = isMcpGrant(g)
  // An MCP grant is named after its client; a CLI grant after the device it signed in on.
  const name = app ? g.client_name : g.device_name || c.unnamed
  const Icon = app ? Bot : Laptop
  const orgs = g.org_ids.map((id) => me.orgs.find((m) => m.org.id === id)?.org.name ?? id)
  return (
    <li className="flex flex-wrap items-start gap-x-3 gap-y-2 px-3.5 py-3" data-testid="cli-grant-row">
      <Icon className="mt-0.5 size-4 shrink-0 text-description" aria-hidden />
      <div className="min-w-0 flex-1 max-sm:basis-[calc(100%-28px)]">
        <div className="flex min-w-0 flex-wrap items-center gap-1.5">
          <span className="truncate text-base font-medium text-title">{name}</span>
          <Badge tone="outline">{app ? c.kindMcp : c.kindCli}</Badge>
          {app && !g.client_verified && <Badge tone="outline" title={c.unverifiedHint}>{c.unverified}</Badge>}
          {risk === 'active' && g.high_risk_expires_at && (
            <Badge tone="danger" title={fmtDateTime(lang, g.high_risk_expires_at)}>{c.riskExpires(relTime(lang, g.high_risk_expires_at))}</Badge>
          )}
          {risk === 'expired' && <Badge tone="outline">{c.riskExpired}</Badge>}
        </div>
        <div className="mt-0.5 font-desc text-sm text-subtitle [overflow-wrap:anywhere]">
          {orgs.join(c.sep)}
          <span className="text-description">{' · '}{c.worksOn} {g.resource === 'mcp' ? <>{c.resourceMcp} <Mono>/mcp</Mono></> : c.resourceApi}</span>
        </div>
        <div className="mt-2 flex flex-wrap gap-1">
          {g.scopes.map((s) => {
            const high = HIGH_RISK_SCOPES.has(s)
            return (
              <Chip
                key={s}
                mono
                title={c.scopeText[s]?.label ?? s}
                className={cn(high && (risk === 'active' ? 'border-danger-border bg-danger-bg text-danger-fg' : 'line-through opacity-60'))}
              >
                {s}
              </Chip>
            )
          })}
        </div>
        <div className="mt-2 font-desc text-xs text-description">
          <span title={fmtDateTime(lang, g.created_at)}>{c.created} {relTime(lang, g.created_at)}</span>
          {' · '}
          {g.last_used_at ? <span title={fmtDateTime(lang, g.last_used_at)}>{c.lastUsed} {relTime(lang, g.last_used_at)}</span> : c.neverUsed}
        </div>
      </div>
      <Button size="sm" variant="outline" className="max-sm:ml-7" onClick={onRevoke} aria-label={`${c.revoke} ${name}`}>
        {c.revoke}
      </Button>
    </li>
  )
}
