import { AlertTriangle, ArrowRight, Box, Database, GitBranch, Globe, HardDrive, Lock } from 'lucide-react'
import type { ImportWarning, PlannedService, Service } from '@/lib/types'
import { fmtCpu, fmtMem } from '@/lib/utils'
import { useT } from '@/i18n'
import type { Messages } from '@/i18n/zh'
import { Mono } from './common'
import { Badge } from './ui/badge'

/** Warning keys grouped into categories a person recognises ("ports", "security", …). */
export function warningCategory(key: string): string {
  if (key.startsWith('${')) return 'interpolation'
  const k = key.split('.')[0]!
  if (['ports', 'expose'].includes(k)) return 'ports'
  if (['volumes', 'tmpfs', 'volumes_from'].includes(k)) return 'volumes'
  if (['environment', 'env_file'].includes(k)) return 'environment'
  if (['healthcheck'].includes(k)) return 'healthcheck'
  if (k === 'name') return 'naming'
  if (['build', 'image', 'entrypoint'].includes(k)) return 'build'
  if (['deploy', 'scale', 'depends_on', 'restart'].includes(k)) return 'deploy'
  if (
    [
      'privileged', 'cap_add', 'cap_drop', 'devices', 'device_cgroup_rules', 'network_mode', 'networks', 'pid', 'ipc', 'uts',
      'userns_mode', 'extra_hosts', 'dns', 'dns_search', 'dns_opt', 'secrets', 'configs', 'security_opt', 'sysctls', 'ulimits',
      'cgroup_parent', 'cgroup', 'runtime', 'gpus', 'user',
    ].includes(k)
  )
    return 'security'
  return 'other'
}

export function WarningList({ warnings }: { warnings: ImportWarning[] }) {
  const t = useT()
  if (!warnings.length) return null
  const groups = new Map<string, ImportWarning[]>()
  for (const w of warnings) {
    const c = warningCategory(w.key)
    groups.set(c, [...(groups.get(c) ?? []), w])
  }
  const cats = t.importPlan.categories as Record<string, { title: string; body: string }>
  return (
    <div className="flex flex-col gap-2" data-testid="import-warnings">
      <h3 className="flex items-center gap-1.5 text-base font-medium text-warning-fg">
        <AlertTriangle className="size-4" />
        {t.importPlan.warningsTitle(warnings.length)}
      </h3>
      <div className="divide-y divide-warning-border overflow-hidden rounded-md border border-warning-border bg-warning-bg">
        {[...groups.entries()].map(([c, ws]) => (
          <div key={c} className="px-3.5 py-3">
            <div className="text-base font-medium text-title">{cats[c]?.title ?? c}</div>
            <p className="mt-0.5 font-desc text-sm text-subtitle">{cats[c]?.body}</p>
            <ul className="mt-2 flex flex-col gap-1">
              {ws.map((w, i) => (
                <li key={i} className="flex min-w-0 gap-2 font-desc text-sm">
                  <Mono className="shrink-0 text-xs leading-5 text-description">{w.service ? `${w.service} · ${w.key}` : w.key}</Mono>
                  <span className="min-w-0 text-body [overflow-wrap:anywhere]">{w.message}</span>
                </li>
              ))}
            </ul>
          </div>
        ))}
      </div>
    </div>
  )
}

function sourceText(s: Service) {
  if (s.source.type === 'database') return `${s.source.database_kind} ${s.source.database_version ?? ''}`.trim()
  if ((s.source.type === 'git' || s.source.type === 'worker' && !!s.source.repo_url)) return `${(s.source.repo_url ?? '').replace(/^https:\/\//, '')}${s.source.subdir ? `/${s.source.subdir}` : ''}`
  return s.source.image ?? ''
}

export function PlannedServiceRow({ p, t }: { p: { service: Service; variables?: string[]; depends_on?: string[]; compose_name?: string }; t: Messages }) {
  const s = p.service
  const Icon = s.source.type === 'database' ? Database : (s.source.type === 'git' || s.source.type === 'worker' && !!s.source.repo_url) ? GitBranch : Box
  return (
    <li className="flex flex-col gap-2 px-4 py-3.5">
      <div className="flex min-w-0 items-start gap-3">
        <span className="grid size-8 shrink-0 place-items-center rounded-[10px] border border-border-light bg-fill-weak">
          <Icon className="size-4 text-subtitle" />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
            <span className="font-mono text-sm font-medium text-title">{s.name}</span>
            {p.compose_name && p.compose_name !== s.name && (
              <span className="font-desc text-xs text-description">{t.importPlan.renamedFrom(p.compose_name)}</span>
            )}
            {s.slug && s.slug !== s.name && <span className="font-desc text-xs text-description">{t.importPlan.reachableAs(s.slug)}</span>}
          </div>
          <Mono className="block truncate text-xs text-description">{sourceText(s)}</Mono>
        </div>
      </div>
      <div className="flex flex-wrap gap-1.5 pl-11">
        {s.public && s.port ? (
          <Badge tone="accent">
            <Globe />
            {t.importPlan.publicPort(s.port)}
          </Badge>
        ) : (
          <Badge tone="outline">
            <Lock />
            {s.port ? t.importPlan.internalPort(s.port) : t.importPlan.noPort}
          </Badge>
        )}
        {s.stateful && (
          <Badge tone="warn">
            <HardDrive />
            {t.importPlan.stateful}
          </Badge>
        )}
        <Badge tone="neutral">
          {t.project.replicas(s.replicas || 1)} · {fmtCpu(s.resources.cpu_milli)} CPU · {fmtMem(s.resources.memory_mb)}
        </Badge>
        {!!p.variables?.length && <Badge tone="neutral">{t.importPlan.variables(p.variables.length)}</Badge>}
        {!!p.depends_on?.length && (
          <Badge tone="outline">
            <ArrowRight />
            {p.depends_on.join(', ')}
          </Badge>
        )}
      </div>
      {!!p.variables?.length && (
        <div className="flex flex-wrap gap-1 pl-11">
          {p.variables.map((k) => (
            <Mono key={k} className="rounded-xs bg-fill-weak px-1.5 py-0.5 text-xs font-medium text-subtitle">
              {k}
            </Mono>
          ))}
        </div>
      )}
    </li>
  )
}

export function PlannedList({ planned, database }: { planned: PlannedService[]; database?: Service }) {
  const t = useT()
  return (
    <div className="flex flex-col gap-2">
      <h3 className="text-base font-medium text-title">{t.importPlan.willCreate(planned.length + (database ? 1 : 0))}</h3>
      <ul className="divide-y divide-border-light overflow-hidden rounded-lg border border-border-light bg-surface-medium" data-testid="import-plan">
        {database && <PlannedServiceRow p={{ service: database }} t={t} />}
        {planned.map((p) => (
          <PlannedServiceRow key={p.service.name} p={p} t={t} />
        ))}
      </ul>
    </div>
  )
}
