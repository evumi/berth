import type { ReactNode } from 'react'
import type { CreateServiceInput, Service, ServiceKind } from '@/lib/types'
import { cn } from '@/lib/utils'
import { cleanArgs } from '@/lib/command'
import { useT } from '@/i18n'
import { CommandEditor } from './command-editor'
import { Field, Input } from './ui/input'

export const SERVICE_KINDS: ServiceKind[] = ['http', 'grpc', 'background', 'static']

/** The kind of a service as read from the API: an older panel sends none (http). */
export function serviceKind(svc: Pick<Service, 'kind'>): ServiceKind {
  return svc.kind ?? 'http'
}

/** The kind-specific settings of a service, edited as one form value. */
export interface KindFields {
  kind: ServiceKind
  grpcService: string
  healthCommand: string[]
}

export function kindFields(s: Service): KindFields {
  return { kind: serviceKind(s), grpcService: s.health.grpc_service ?? '', healthCommand: [...(s.health.command ?? [])] }
}

/**
 * The PATCH fields the kind decides. Only the chosen kind's health fields are set; the others
 * are cleared ("" and []). The argv goes out as typed (never trimmed: spaces may be meant).
 */
export function kindPatch(
  svc: Service,
  k: KindFields,
  base: { port: number; public: boolean; healthPath: string },
): Pick<CreateServiceInput, 'kind' | 'port' | 'public' | 'instance_addressing' | 'health'> {
  const fixed = svc.source.type === 'database' || svc.source.type === 'worker'
  const background = !fixed && k.kind === 'background'
  const isStatic = !fixed && k.kind === 'static'
  const kind = fixed ? serviceKind(svc) : k.kind
  return {
    ...(fixed ? {} : { kind }),
    port: background || isStatic ? 0 : base.port,
    public: !background && base.public,
    // A background or static service has no container port to address; the API refuses the flag.
    ...((background || isStatic) && svc.instance_addressing ? { instance_addressing: false } : {}),
    health: {
      path: kind === 'http' ? base.healthPath : '',
      grpc_service: kind === 'grpc' ? k.grpcService.trim() : '',
      command: kind === 'background' ? cleanArgs(k.healthCommand) : [],
    },
  }
}

/** Radio group for the service kind (new-service wizard, service settings). */
export function ServiceKindPicker({ value, onChange, disabled }: { value: ServiceKind; onChange: (k: ServiceKind) => void; disabled?: boolean }) {
  const t = useT()
  return (
    <div>
      <div className="mb-2 text-base font-medium text-title">{t.serviceKind.label}</div>
      <div role="radiogroup" aria-label={t.serviceKind.label} className="grid gap-2 sm:grid-cols-2 lg:grid-cols-4">
        {SERVICE_KINDS.map((k) => {
          const active = value === k
          return (
            <button
              key={k}
              type="button"
              role="radio"
              aria-checked={active}
              disabled={disabled}
              onClick={() => onChange(k)}
              className={cn(
                'flex items-start gap-2.5 rounded-md border border-border-light px-3 py-2.5 text-left transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak disabled:cursor-not-allowed disabled:opacity-50',
                active && 'border-primary bg-fill-weak hover:border-primary',
              )}
            >
              <span className={cn('mt-0.5 grid size-4 shrink-0 place-items-center rounded-full border border-border', active && 'border-primary')}>
                {active && <span className="size-2 rounded-full bg-primary" />}
              </span>
              <span>
                <span className="block text-base font-medium text-title">{t.serviceKind.kinds[k].name}</span>
                <span className="block font-desc text-xs text-description">{t.serviceKind.kinds[k].hint}</span>
              </span>
            </button>
          )
        })}
      </div>
    </div>
  )
}

/** The gRPC health service name field. */
export function GrpcServiceField({ id, value, onChange, disabled }: { id: string; value: string; onChange: (v: string) => void; disabled?: boolean }) {
  const t = useT()
  return (
    <Field label={t.serviceKind.grpcService} hint={t.serviceKind.grpcServiceHint} htmlFor={id}>
      <Input id={id} disabled={disabled} value={value} placeholder="pkg.v1.Users" onChange={(e) => onChange(e.target.value)} className="font-mono" />
    </Field>
  )
}

/** The background liveness argv (Docker exec form). */
export function HealthCommandField({ id, value, onChange, disabled }: { id: string; value: string[]; onChange: (v: string[]) => void; disabled?: boolean }) {
  const t = useT()
  return (
    <Field label={t.serviceKind.healthCommand} hint={t.serviceKind.healthCommandHint}>
      <CommandEditor id={id} label={t.serviceKind.healthCommand} value={value} onChange={onChange} disabled={disabled} />
    </Field>
  )
}

/** Service settings: the kind picker and the health field of the chosen kind. */
export function ServiceKindSettings({ value, saved, onChange, disabled, healthPath }: { value: KindFields; saved: ServiceKind; onChange: (v: KindFields) => void; disabled?: boolean; healthPath: ReactNode }) {
  const t = useT()
  return (
    <>
      <div>
        <ServiceKindPicker value={value.kind} onChange={(kind) => onChange({ ...value, kind })} disabled={disabled} />
        {value.kind !== saved && <p className="mt-2 font-desc text-xs text-description">{t.serviceKind.kindChangeNote}</p>}
      </div>
      {value.kind === 'http' && healthPath}
      {value.kind === 'grpc' && <GrpcServiceField id="s-grpc-service" value={value.grpcService} onChange={(grpcService) => onChange({ ...value, grpcService })} disabled={disabled} />}
      {value.kind === 'background' && <HealthCommandField id="s-health-command" value={value.healthCommand} onChange={(healthCommand) => onChange({ ...value, healthCommand })} disabled={disabled} />}
    </>
  )
}
