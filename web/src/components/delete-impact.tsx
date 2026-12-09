import { useQuery } from '@tanstack/react-query'
import { q } from '@/lib/queries'
import { ownVolumes, sharedVolumeOwnerName, type Environment, type Service, type ServiceWithStatus } from '@/lib/types'
import { useT } from '@/i18n'
import type { Messages as Dict } from '@/i18n/zh'

export type ImpactLine = { tone: 'danger' | 'info'; text: string }

/** What deleting a service does, as the API carries it out (ARCHITECTURE §17). */
export function serviceDeleteImpact(
  t: Dict,
  svc: Pick<Service, 'source' | 'volumes'> & { id?: string },
  opts: { linked?: string[]; linkVariables?: string[]; externalPort?: number; siblings?: readonly { id: string; name: string; volumes?: Service['volumes'] }[] },
): ImpactLine[] {
  const out: ImpactLine[] = [{ tone: 'info', text: t.deleteImpact.containers }]
  const vols = ownVolumes(svc).map((v) => v.name)
  if (vols.length > 0) {
    // An owner whose volumes are still mounted by sibling services cannot be deleted (409).
    const followers = svc.id
      ? (opts.siblings ?? []).filter((s) => s.id !== svc.id && (s.volumes ?? []).some((v) => v.from_service === svc.id)).map((s) => s.name)
      : []
    if (followers.length > 0) out.push({ tone: 'danger', text: t.deleteImpact.volumeFollowers(followers) })
    out.push({ tone: 'danger', text: t.deleteImpact.volumes(vols) })
  }
  // Shared entries belong to the owner and survive this delete.
  const kept = (svc.volumes ?? []).filter((v) => v.from_service).map((v) => `${v.name} (${sharedVolumeOwnerName(v, opts.siblings ?? [])})`)
  if (kept.length > 0) out.push({ tone: 'info', text: t.deleteImpact.volumesShared(kept) })
  if (svc.source.type === 'database') {
    out.push({ tone: 'info', text: t.deleteImpact.backupsKept })
    if (opts.externalPort) out.push({ tone: 'info', text: t.deleteImpact.externalPort(opts.externalPort) })
    if (opts.linked && opts.linked.length > 0) {
      out.push({ tone: 'danger', text: t.deleteImpact.linked(opts.linked, opts.linkVariables ?? []) })
    }
  }
  out.push({ tone: 'info', text: t.deleteImpact.domains })
  return out
}

/** What deleting a project does. */
export function projectDeleteImpact(t: Dict, services: Pick<Service, 'name' | 'volumes'>[], previews: number): ImpactLine[] {
  const out: ImpactLine[] = [{ tone: 'info', text: t.deleteImpact.projectContainers(services.length, previews) }]
  const withData = services.filter((s) => ownVolumes(s).length > 0).map((s) => s.name)
  if (withData.length > 0) out.push({ tone: 'danger', text: t.deleteImpact.projectVolumes(withData) })
  out.push({ tone: 'info', text: t.deleteImpact.backupsKept })
  out.push({ tone: 'info', text: t.deleteImpact.domains })
  return out
}

export function ImpactList({ lines }: { lines: ImpactLine[] }) {
  return (
    <ul className="flex flex-col gap-2 rounded-lg bg-danger-wash px-3.5 py-3" data-testid="delete-impact">
      {lines.map((l) => (
        <li key={l.text} className="flex gap-2.5 font-desc text-sm">
          <span aria-hidden className={l.tone === 'danger' ? 'mt-[7px] size-1.5 shrink-0 rounded-full bg-danger-fg' : 'mt-[7px] size-1.5 shrink-0 rounded-full bg-description'} />
          <span className={l.tone === 'danger' ? 'font-medium text-danger-fg' : 'text-subtitle'}>{l.text}</span>
        </li>
      ))}
    </ul>
  )
}

/** The impact of deleting svc; for a database it also asks which services are linked and
 * whether its port is public. */
export function ServiceDeleteImpact({ org, svc, envs }: { org: string; svc: Service; envs: Environment[] }) {
  const t = useT()
  const isDb = svc.source.type === 'database'
  const hasOwn = ownVolumes(svc).length > 0
  const hasShared = (svc.volumes ?? []).some((v) => v.from_service)
  const prod = envs.find((e) => e.kind === 'production')
  const links = useQuery({ ...q.links(org, svc.id), enabled: isDb })
  const conn = useQuery({ ...q.connection(org, svc.id, prod?.id ?? ''), enabled: isDb && !!prod })
  const services = useQuery({ ...q.services(org, svc.project_id), enabled: isDb || hasShared || hasOwn })
  const names = new Map((services.data?.items ?? []).map((s: ServiceWithStatus) => [s.id, s.name]))
  const linked = (links.data?.link_to ?? []).map((id) => names.get(id) ?? id)
  const ext = conn.data?.external
  const lines = serviceDeleteImpact(t, svc, {
    linked,
    linkVariables: links.data?.link_variables ?? (links.data?.url_variable ? [links.data.url_variable] : []),
    externalPort: ext && ext.enabled && ext.port > 0 ? ext.port : undefined,
    siblings: services.data?.items,
  })
  return <ImpactList lines={lines} />
}

export function ProjectDeleteImpact({ org, project }: { org: string; project: string }) {
  const t = useT()
  const services = useQuery(q.services(org, project))
  const envs = useQuery(q.environments(org, project))
  const previews = (envs.data?.items ?? []).filter((e) => e.kind === 'preview' && e.status !== 'deleted').length
  return <ImpactList lines={projectDeleteImpact(t, services.data?.items ?? [], previews)} />
}
