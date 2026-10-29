import type { RemoteBuild } from '@/lib/types'
import { useT } from '@/i18n'

export function RemoteBuildInfo({ build }: { build: RemoteBuild }) {
  const t = useT(); const b = t.remoteBuild
  // Links are persisted run metadata. Restrict them to GitHub before making them clickable.
  const runURL = build.run_url && /^https:\/\/github\.com\/[^/]+\/[^/]+\/actions\/runs\/\d+(?:\/attempts\/\d+)?$/.test(build.run_url) ? build.run_url : undefined
  const statuses: Record<string, string> = { dispatching: b.dispatching, queued: b.queued, in_progress: b.in_progress, artifact_ready: b.artifact_ready, consumed: b.consumed, failed: b.failed, cancelled: b.cancelled, timed_out: b.timed_out, superseded: b.superseded }
  return <section className="rounded-lg bg-surface-medium p-5 shadow-xs">
    <h3 className="mb-4 text-lg font-medium text-title">{b.actions}</h3>
    <dl className="grid gap-4 sm:grid-cols-2">
      {[[b.buildStatus, statuses[build.status] || build.status], [b.workflow, build.workflow], [b.source, build.source_sha], [b.built, build.built_sha], [b.runner, build.runner_environment], [b.attempt, build.run_attempt], [b.digest, build.image_digest && `${build.image_repository}@${build.image_digest}`]].map(([label, value]) => value ? <div key={label}><dt className="text-sm text-description">{label}</dt><dd className="break-all font-mono text-sm text-title">{value}</dd></div> : null)}
      {runURL && <div><dt className="text-sm text-description">{b.run}</dt><dd><a className="text-primary underline" href={runURL} target="_blank" rel="noopener noreferrer">#{build.run_id}</a></dd></div>}
    </dl>
    {build.error && <p className="mt-4 text-sm text-danger-fg">{build.error}</p>}
  </section>
}
