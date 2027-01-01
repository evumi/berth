import { useLang, fmtDateTime } from '@/i18n'
import { useSandboxText } from '@/i18n/sandboxes'
import type { SandboxStartup, SandboxStartupStatus } from '@/lib/types'
import { Meta, Mono } from '@/components/common'
import { Chip, StatusPill, type StatusTone } from '@/components/ui/badge'

function stateTone(status: SandboxStartupStatus): StatusTone {
  if (status.state === 'running') return 'live'
  if (status.state === 'backoff') return 'pending'
  if (status.state === 'killed' || (status.state === 'exited' && status.exit_code)) return 'failed'
  return 'idle'
}

/** The saved startup process and, on a single sandbox, its live state. */
export function SandboxStartupSection({ startup }: { startup: SandboxStartup }) {
  const st = useSandboxText()
  const lang = useLang()
  const { status } = startup
  // Quote arguments with spaces so the argv boundaries stay readable.
  const command = startup.argv.map((a) => (/[\s"]/.test(a) || !a ? JSON.stringify(a) : a)).join(' ')

  return (
    <section className="space-y-2.5">
      <h2 className="text-sm font-semibold text-title">{st.startup.title}</h2>
      <dl className="grid gap-4 rounded-xl border border-border-light bg-surface/60 p-4 sm:grid-cols-2 lg:grid-cols-4">
        <div className="flex min-w-0 flex-col gap-0.5 sm:col-span-2">
          <dt className="font-desc text-sm text-description">{st.startup.command}</dt>
          <dd className="min-w-0 break-all text-title">
            <Mono>{command}</Mono>
          </dd>
        </div>
        {startup.cwd && (
          <Meta label={st.startup.cwd}>
            <Mono>{startup.cwd}</Mono>
          </Meta>
        )}
        <Meta label={st.startup.restart}>{st.startup.policies[startup.restart]}</Meta>
        {status && (
          <>
            <Meta label={st.startup.state}>
              <StatusPill tone={stateTone(status)}>{st.startup.states[status.state]}</StatusPill>
            </Meta>
            <Meta label={st.startup.restartCount}>
              <span className="tabular-nums">{status.restart_count}</span>
            </Meta>
            {status.exit_code !== undefined && (
              <Meta label={st.startup.exitCode}>
                <Mono>{status.exit_code}</Mono>
              </Meta>
            )}
            {status.next_restart_at && (
              <Meta label={st.startup.nextRestart}>{fmtDateTime(lang, status.next_restart_at)}</Meta>
            )}
          </>
        )}
        {(startup.env?.length ?? 0) > 0 && (
          <div className="flex min-w-0 flex-col gap-1 sm:col-span-2 lg:col-span-4">
            <dt className="font-desc text-sm text-description">{st.startup.env}</dt>
            <dd className="flex flex-wrap gap-1.5">
              {startup.env!.map((v) => (
                <Chip key={v.key} mono>
                  {v.key}={v.last4 ? `••••${v.last4}` : '••••'}
                </Chip>
              ))}
            </dd>
          </div>
        )}
      </dl>
    </section>
  )
}
