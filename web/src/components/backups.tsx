import * as React from 'react'
import { TriangleAlert } from 'lucide-react'
import type { DatabaseKind } from '@/lib/types'
import { useT } from '@/i18n'
import { CopyButton, Segmented } from './common'

// docs/API.md "Backups": restore is manual, one command (or a few steps) per kind.
const RESTORE: Record<DatabaseKind, { cmd?: string }> = {
  postgres: { cmd: 'gunzip -c backup.sql.gz | docker exec -i -e PGPASSWORD <container> psql -U app -d app' },
  mysql: { cmd: 'gunzip -c backup.sql.gz | docker exec -i -e MYSQL_PWD <container> mysql -u root' },
  redis: {},
  mongodb: {
    cmd: 'gunzip backup.archive.gz\ndocker cp backup.archive <container>:/tmp/backup.archive\ndocker exec -it <container> mongorestore --archive=/tmp/backup.archive --drop -u root --authenticationDatabase admin',
  },
  // The dump as one Hrana "sequence" request; LIBSQL_URL / LIBSQL_AUTH_TOKEN of the target.
  libsql: {
    cmd: `gunzip -c backup.sql.gz \\\n  | jq -Rs '{requests: [{type: "sequence", sql: .}, {type: "close"}]}' \\\n  | curl -fsS -H "Authorization: Bearer $LIBSQL_AUTH_TOKEN" --data-binary @- "$LIBSQL_URL/v2/pipeline"`,
  },
}

export const DB_KINDS: DatabaseKind[] = ['postgres', 'mysql', 'redis', 'mongodb', 'libsql']

/** How to restore a dump, per database kind. `kind` fixes it (service page); else a switcher. */
export function RestoreSteps({ kind: fixed }: { kind?: DatabaseKind }) {
  const t = useT()
  const [kind, setKind] = React.useState<DatabaseKind>(fixed ?? 'postgres')
  const r = RESTORE[kind]
  return (
    <div className="flex flex-col gap-3">
      {/* Five engines do not fit a phone: the switcher scrolls instead of the page. */}
      {!fixed && (
        <div className="-mx-1 max-w-full self-start overflow-x-auto px-1 scrollbar-thin">
          <Segmented size="sm" value={kind} onChange={setKind} options={DB_KINDS.map((k) => ({ value: k, label: t.db.kinds[k] }))} />
        </div>
      )}
      <p className="font-desc text-base text-body">{t.backups.restoreSteps[kind]}</p>
      {r.cmd && (
        <div className="overflow-hidden rounded-md border border-term-border bg-term-bg">
          <div className="flex items-center justify-between border-b border-term-border py-1 pl-3 pr-1.5">
            <span className="font-mono text-[11px] text-term-muted">$</span>
            <CopyButton value={r.cmd} label={t.common.copy} className="h-6 bg-white/10 px-2.5 text-xs text-term-fg hover:bg-white/20 [&_svg]:size-3" />
          </div>
          <pre className="overflow-x-auto whitespace-pre px-3 py-3 font-mono text-xs leading-5 text-term-fg scrollbar-thin">{r.cmd}</pre>
        </div>
      )}
      <p className="flex items-start gap-1.5 font-desc text-xs text-warning-fg">
        <TriangleAlert className="mt-px size-3.5 shrink-0" />
        {kind === 'libsql' ? t.backups.restoreWarnLibsql : t.backups.restoreWarn}
      </p>
    </div>
  )
}
