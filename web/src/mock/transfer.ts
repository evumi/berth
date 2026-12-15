import type { ImportPlan, PlanItem } from '@/lib/transfer'
import { projects, services } from './fixtures'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>

// A small stand-in for the panel's export and import (docs/API.md "Export and import"): an
// export of a fixture project, and a plan computed from the document's names only.
export function installTransferMock(on: (method: string, path: string, h: Handler) => void) {
  const json = (status: number, body: unknown, headers: Record<string, string> = {}) =>
    new Response(JSON.stringify(body, null, 2), { status, headers: { 'Content-Type': 'application/json', 'Cache-Control': 'no-store', ...headers } })
  const invalid = (message: string, field = '') => json(422, { error: { code: 'invalid', message, field } })

  on('POST', '/orgs/:org/export', (_m, body) => {
    const ids: string[] = body?.project_ids ?? []
    const chosen = projects.filter((p) => ids.length === 0 || ids.includes(p.id))
    if (body?.include_values && String(body?.passphrase ?? '').length < 12) {
      return invalid('a passphrase of 12 to 1024 characters is required to export values', 'passphrase')
    }
    const values = !!body?.include_values
    return json(200, {
      apiVersion: 'berth.dev/v1',
      kind: 'BerthExport',
      metadata: { exported_at: new Date().toISOString(), scope: ids.length ? 'project' : 'org', values: values ? 'encrypted' : 'excluded' },
      projects: chosen.map((p) => ({
        name: p.name,
        slug: p.slug,
        previews: { enabled: p.previews_enabled, idle_hours: p.preview_idle_hours, copy_keys: p.preview_copy_keys ?? [] },
        protection: { previews: true, production: false, forward_user: false },
        toolbar: { previews: true, production: false },
        services: services
          .filter((s) => s.project_id === p.id && s.source.type !== 'database')
          .map((s) => ({ name: s.name, slug: s.slug, source: { type: s.source.type, repo_url: s.source.repo_url, branch: s.source.branch }, port: s.port, replicas: s.replicas })),
        environments: [{ name: 'production', variables: [{ key: 'LOG_LEVEL', value: null, encrypted: values || undefined }], domains: [] }],
      })),
      ...(values ? { secrets: { alg: 'scrypt+aes-256-gcm', kdf: { name: 'scrypt', n: 32768, r: 8, p: 1, salt: 'c2FsdHNhbHRzYWx0c2FsdA==' }, nonce: 'bm9uY2Vub25jZW5v', ciphertext: 'c2VhbGVk' } } : {}),
    })
  })

  on('POST', '/orgs/:org/import', (_m, body, url) => {
    const rawText = String(body?.document_text ?? '').trim()
    const requestedFormat = String(body?.source_format ?? 'berth').trim().toLowerCase() || 'berth'
    const policy = body?.conflict ?? 'skip'
    const dry = url.searchParams.get('dry_run') === '1'

    const tryParseJSON = (): any | null => {
      if (body?.document) return body.document
      try {
        return JSON.parse(rawText)
      } catch {
        return null
      }
    }

    const parsedJSON = tryParseJSON()
    const isBerthDoc = parsedJSON?.apiVersion === 'berth.dev/v1' && parsedJSON?.kind === 'BerthExport' && Array.isArray(parsedJSON?.projects)

    // External platform importer mock: supports auto, coolify, dokploy, caprover, vercel, railway, render, fly, heroku, compose.
    if (requestedFormat !== 'berth' && (!isBerthDoc || requestedFormat !== 'auto')) {
      if (!rawText && !parsedJSON) return invalid('the document is empty')
      let detected = requestedFormat
      if (detected === 'auto') {
        if (parsedJSON?.schemaVersion !== undefined || parsedJSON?.captainVersion !== undefined) detected = 'caprover'
        else if (parsedJSON?.rewrites || parsedJSON?.builds || parsedJSON?.framework) detected = 'vercel'
        else if (parsedJSON?.deploy?.sleepApplication !== undefined || parsedJSON?.build?.builder) detected = 'railway'
        else if (parsedJSON?.addons || parsedJSON?.formation) detected = 'heroku'
        else if (/^\s*app\s*=\s*["']/m.test(rawText) || /\[http_service\]/m.test(rawText)) detected = 'fly'
        else if (/^\s*services:/m.test(rawText) && /^\s*-\s*type:/m.test(rawText)) detected = 'render'
        else if (/^\s*web\s*:/m.test(rawText) && !rawText.includes('services:')) detected = 'heroku'
        else if (/^\s*services:/m.test(rawText)) detected = 'compose'
        else detected = 'coolify'
      }
      const slug =
        String(body?.project_name || '')
          .trim()
          .toLowerCase()
          .replace(/[^a-z0-9-]+/g, '-')
          .replace(/^-|-$/g, '') || `${detected}-app`
      const items: PlanItem[] = [
        { kind: 'project', project: slug, name: slug, status: 'create', action: 'create' },
        {
          kind: 'service',
          project: slug,
          name: 'web',
          status: 'create',
          action: 'create',
          details: { source: { type: 'git', branch: 'main' }, port: 3000, replicas: 1 },
        },
        {
          kind: 'variable',
          project: slug,
          environment: 'production',
          service: 'web',
          name: 'DATABASE_URL',
          status: 'create',
          action: 'skip',
          reason: 'secret value was stripped during migration; set it in Berth after import',
        },
      ]
      const warnings: { project?: string; service?: string; message: string }[] = [
        {
          project: slug,
          message: `Converted ${detected} configuration to Berth portable format; plaintext secret values were stripped.`,
        },
      ]
      if (/postgres|mysql|redis|mongo|mariadb|databases:/i.test(rawText)) {
        warnings.push({
          project: slug,
          service: 'db',
          message: 'Detected database service; consider provisioning a Berth Managed Database instead of an unmanaged container.',
        })
      }
      const count = (f: (i: PlanItem) => boolean) => items.filter(f).length
      const plan: ImportPlan = {
        dry_run: dry,
        source_format: detected,
        conflict: policy,
        values: 'excluded',
        items,
        summary: {
          create: count((i) => i.status === 'create'),
          update: count((i) => i.status === 'update'),
          unchanged: count((i) => i.status === 'unchanged'),
          conflict: count((i) => i.status === 'conflict'),
          skipped: count((i) => i.action === 'skip'),
        },
        warnings,
      }
      return json(200, plan)
    }

    const doc = parsedJSON
    if (!doc) {
      return invalid('the document is neither JSON nor YAML')
    }
    if (doc?.apiVersion !== 'berth.dev/v1' || doc?.kind !== 'BerthExport' || !Array.isArray(doc?.projects)) {
      return invalid('apiVersion must be berth.dev/v1; kind must be BerthExport')
    }
    if (doc.secrets && body?.passphrase && body.passphrase !== 'correct horse battery staple') {
      return invalid('the passphrase is wrong or the file was changed', 'passphrase')
    }
    const opened = !!(doc.secrets && body?.passphrase)
    const items: PlanItem[] = []
    for (const p of doc.projects) {
      const cur = projects.find((x) => x.slug === p.slug)
      items.push(cur
        ? { kind: 'project', project: p.slug, name: p.slug, status: 'unchanged', action: 'none', id: cur.id }
        : { kind: 'project', project: p.slug, name: p.slug, status: 'create', action: 'create' })
      for (const s of p.services ?? []) {
        const existing = cur && services.find((x) => x.project_id === cur.id && x.slug === s.slug)
        if (!existing) items.push({ kind: 'service', project: p.slug, name: s.slug, status: 'create', action: 'create', details: { source: s.source, command: s.command ?? [] } })
        else if (existing.replicas !== s.replicas)
          items.push({ kind: 'service', project: p.slug, name: s.slug, status: 'update', changes: ['replicas'], id: existing.id,
            action: policy === 'overwrite' ? 'update' : policy === 'rename' ? 'rename' : 'skip', target: policy === 'rename' ? `${s.slug}-2` : undefined })
        else items.push({ kind: 'service', project: p.slug, name: s.slug, status: 'unchanged', action: 'none', id: existing.id })
      }
      for (const e of p.environments ?? []) {
        for (const v of e.variables ?? []) {
          items.push({ kind: 'variable', project: p.slug, environment: e.name, service: v.service, name: v.key, status: 'create',
            action: opened ? 'create' : 'skip', reason: opened ? undefined : 'the file has no value for it (exported without values, or no passphrase given); set it after the import' })
        }
        for (const d of e.domains ?? []) {
          items.push({ kind: 'domain', project: p.slug, environment: e.name, service: d.service, name: d.hostname, status: 'conflict', action: 'skip', reason: 'the hostname is already in use on this panel' })
        }
      }
    }
    const count = (f: (i: PlanItem) => boolean) => items.filter(f).length
    const plan: ImportPlan = {
      dry_run: dry,
      source_format: 'berth',
      conflict: policy,
      values: doc.secrets ? (opened ? 'imported' : 'encrypted') : items.some((i) => i.kind === 'variable') ? 'excluded' : 'none',
      items: dry ? items.map((i) => (i.action === 'create' || i.action === 'rename' ? { ...i, id: undefined } : i)) : items,
      summary: {
        create: count((i) => i.status === 'create'),
        update: count((i) => i.status === 'update'),
        unchanged: count((i) => i.status === 'unchanged'),
        conflict: count((i) => i.status === 'conflict'),
        skipped: count((i) => i.action === 'skip'),
      },
      // Server findings only; the file's metadata.warnings are never echoed.
      warnings: [],
    }
    return json(200, plan)
  })
}
