import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArrowDown, ArrowUp, ExternalLink, Globe, Megaphone, Pencil, Plus, Rss, Trash2 } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type {
  StatusIncident,
  StatusIncidentImpact,
  StatusIncidentState,
  StatusPage,
  StatusPageDetail,
  StatusPageItemInput,
} from '@/lib/types'
import { cn } from '@/lib/utils'
import { errorText, fmtDateTime, useLang, useT } from '@/i18n'
import { useStatusPageText } from '@/i18n/status-pages'
import { toastError } from '@/components/toast-error'
import { can, useOrgRole } from '@/components/shell'
import { ErrorState, Mono } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { ListSkeleton } from '@/components/loading-skeleton'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'
import { Badge, Chip } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Checkbox, Field, Input, NativeSelect, Textarea } from '@/components/ui/input'
import { Switch } from '@/components/ui/menu'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'

export function StatusPagesPanel({
  org,
  creating,
  onCreatingChange,
}: {
  org: string
  creating: boolean
  onCreatingChange: (open: boolean) => void
}) {
  const sp = useStatusPageText()
  const t = useT()
  const role = useOrgRole(org)
  const canWrite = can(role, 'member')
  const isOwner = can(role, 'owner')
  const qc = useQueryClient()

  const pages = useQuery({
    queryKey: qk.statusPages(org),
    queryFn: () => api.statusPages(org),
  })
  const monitors = useQuery(q.monitors(org))

  const [selectedId, setSelectedId] = React.useState<string>('')
  const [editing, setEditing] = React.useState<StatusPage | null>(null)
  const [deleting, setDeleting] = React.useState<StatusPage | null>(null)

  const list = pages.data?.items ?? []
  React.useEffect(() => {
    if (list.length === 0) {
      if (selectedId) setSelectedId('')
      return
    }
    if (!selectedId || !list.some((p) => p.id === selectedId)) {
      setSelectedId(list[0]!.id)
    }
  }, [list, selectedId])

  const detail = useQuery({
    queryKey: qk.statusPage(org, selectedId),
    queryFn: () => api.statusPage(org, selectedId),
    enabled: !!selectedId,
  })

  const delPage = useMutation({
    mutationFn: (pageId: string) => api.deleteStatusPage(org, pageId),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.statusPages(org) })
      toast(sp.pageDeleted)
      setDeleting(null)
    },
    onError: (e) => toastError(t, e),
  })

  if (pages.isPending) return <ListSkeleton rows={3} />
  if (pages.isError) return <ErrorState error={pages.error} onRetry={() => pages.refetch()} />

  return (
    <div className="space-y-6">
      {list.length === 0 ? (
        <EmptyState
          icon={Globe}
          title={sp.empty}
          body={sp.emptyHint}
          action={
            canWrite && (
              <Button variant="primary" onClick={() => onCreatingChange(true)}>
                <Plus />
                {sp.createPage}
              </Button>
            )
          }
        />
      ) : (
        <div className="grid gap-6 lg:grid-cols-[260px_minmax(0,1fr)]">
          {/* Page list sidebar */}
          <nav aria-label={sp.pagesList} className="flex h-fit flex-col gap-1 lg:border-r lg:border-border-light lg:pr-5">
            {list.map((p) => {
              const active = p.id === selectedId
              return (
                <button
                  key={p.id}
                  type="button"
                  aria-current={active ? 'page' : undefined}
                  onClick={() => setSelectedId(p.id)}
                  className={cn(
                    'flex w-full flex-col gap-1 rounded-lg px-3 py-2.5 text-left transition-colors',
                    active ? 'bg-fill text-title' : 'hover:bg-fill-weak',
                  )}
                >
                  <div className="flex items-center justify-between gap-2">
                    <span className="truncate font-medium text-title">{p.title}</span>
                    <Badge tone={p.enabled ? 'ok' : 'neutral'}>{p.enabled ? sp.enabled : sp.disabled}</Badge>
                  </div>
                  <Mono className="truncate text-xs text-description">/status/{p.slug}</Mono>
                  {p.custom_domain && <Chip mono className="self-start">{p.custom_domain}</Chip>}
                </button>
              )
            })}
          </nav>

          {/* Selected page workspace */}
          <div className="min-w-0 space-y-6">
            {detail.isPending ? (
              <ListSkeleton rows={3} />
            ) : detail.isError ? (
              <ErrorState error={detail.error} onRetry={() => detail.refetch()} />
            ) : detail.data ? (
              <StatusPageWorkspace
                org={org}
                page={detail.data}
                monitors={monitors.data?.items ?? []}
                canWrite={canWrite}
                isOwner={isOwner}
                onEdit={() => setEditing(detail.data)}
                onDelete={() => setDeleting(detail.data)}
              />
            ) : null}
          </div>
        </div>
      )}

      {(creating || editing) && (
        <StatusPageDialog
          org={org}
          page={editing ?? undefined}
          isOwner={isOwner}
          onClose={() => {
            onCreatingChange(false)
            setEditing(null)
          }}
          onSaved={(saved) => {
            onCreatingChange(false)
            setEditing(null)
            setSelectedId(saved.id)
            void qc.invalidateQueries({ queryKey: qk.statusPages(org) })
            void qc.invalidateQueries({ queryKey: qk.statusPage(org, saved.id) })
            toast(sp.pageSaved)
          }}
        />
      )}

      {deleting && (
        <ConfirmDialog
          open
          onOpenChange={(open) => { if (!open) setDeleting(null) }}
          title={sp.deletePage}
          body={sp.deletePageBody(deleting.title)}
          confirmLabel={t.common.delete}
          danger
          loading={delPage.isPending}
          onConfirm={() => delPage.mutate(deleting.id)}
        />
      )}
    </div>
  )
}

function StatusPageWorkspace({
  org,
  page,
  monitors,
  canWrite,
  isOwner,
  onEdit,
  onDelete,
}: {
  org: string
  page: StatusPageDetail
  monitors: { id: string; name: string }[]
  canWrite: boolean
  isOwner: boolean
  onEdit: () => void
  onDelete: () => void
}) {
  const sp = useStatusPageText()
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()

  const [rows, setRows] = React.useState<StatusPageItemInput[]>(() =>
    page.items.map((it, idx) => ({
      id: it.id,
      group_name: it.group_name,
      display_name: it.display_name,
      monitor_id: it.monitor_id,
      sort_order: it.sort_order || idx + 1,
    })),
  )
  React.useEffect(() => {
    setRows(
      page.items.map((it, idx) => ({
        id: it.id,
        group_name: it.group_name,
        display_name: it.display_name,
        monitor_id: it.monitor_id,
        sort_order: it.sort_order || idx + 1,
      })),
    )
  }, [page.id, page.items])

  const saveItems = useMutation({
    mutationFn: () =>
      api.replaceStatusPageItems(
        org,
        page.id,
        rows.map((r, i) => ({
          id: r.id,
          group_name: r.group_name.trim(),
          display_name: r.display_name.trim(),
          monitor_id: r.monitor_id,
          sort_order: i + 1,
        })),
      ),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.statusPage(org, page.id) })
      toast(sp.itemsSaved)
    },
    onError: (e) => toastError(t, e),
  })

  const [postingIncident, setPostingIncident] = React.useState(false)
  const [updatingIncident, setUpdatingIncident] = React.useState<StatusIncident | null>(null)
  const [deletingIncident, setDeletingIncident] = React.useState<StatusIncident | null>(null)

  const delInc = useMutation({
    mutationFn: (incidentId: string) => api.deleteStatusIncident(org, page.id, incidentId),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.statusPage(org, page.id) })
      toast(sp.incidentDeleted)
      setDeletingIncident(null)
    },
    onError: (e) => toastError(t, e),
  })

  const addRow = () => {
    const used = new Set(rows.map((r) => r.monitor_id))
    const next = monitors.find((m) => !used.has(m.id)) ?? monitors[0]
    if (!next) return
    setRows((prev) => [
      ...prev,
      { group_name: '', display_name: next.name, monitor_id: next.id, sort_order: prev.length + 1 },
    ])
  }

  const moveRow = (idx: number, dir: -1 | 1) => {
    setRows((prev) => {
      const target = idx + dir
      if (target < 0 || target >= prev.length) return prev
      const next = [...prev]
      const tmp = next[idx]!
      next[idx] = next[target]!
      next[target] = tmp
      return next
    })
  }

  const publicHref = page.custom_domain ? `https://${page.custom_domain}` : `/status/${encodeURIComponent(page.slug)}`
  const atomHref = `/api/v1/public/status/${encodeURIComponent(page.slug)}/feed.atom`
  const canDelete = canWrite && (!page.custom_domain || isOwner)

  return (
    <>
      {/* Summary & quick actions */}
      <div className="flex flex-wrap items-start justify-between gap-4 border-b border-border-light pb-5">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-2">
            <h2 className="min-w-0 truncate text-xl font-medium text-title">{page.title}</h2>
            <Badge tone={page.enabled ? 'ok' : 'neutral'}>{page.enabled ? sp.enabled : sp.disabled}</Badge>
            {page.custom_domain && <Chip mono>{page.custom_domain}</Chip>}
          </div>
          <p className="mt-1 text-pretty font-desc text-sm text-description">
            {page.description || `/status/${page.slug}`}
          </p>
        </div>
        <div className="flex shrink-0 flex-wrap items-center gap-1.5">
          <Button asChild size="sm" variant="secondary">
            <a href={publicHref} target="_blank" rel="noreferrer">
              <ExternalLink />
              {sp.openPublic}
            </a>
          </Button>
          <Button asChild size="sm" variant="ghost">
            <a href={atomHref} target="_blank" rel="noreferrer">
              <Rss />
              {sp.atomFeed}
            </a>
          </Button>
          {canWrite && (
            <Button size="icon-sm" variant="ghost" aria-label={sp.editPage} title={sp.editPage} onClick={onEdit}>
              <Pencil />
            </Button>
          )}
          {canDelete && (
            <Button size="icon-sm" variant="danger-ghost" aria-label={sp.deletePage} title={sp.deletePage} onClick={onDelete}>
              <Trash2 />
            </Button>
          )}
        </div>
      </div>

      {/* Monitored components */}
      <Card>
        <CardHeader
          className={SEC_HEAD}
          title={sp.componentsTitle}
          description={sp.componentsHint}
          actions={
            canWrite && (
              <Button size="sm" variant="secondary" disabled={monitors.length === 0} onClick={addRow}>
                <Plus />
                {sp.addComponent}
              </Button>
            )
          }
        />
        <CardBody className={cn(SEC_BODY, 'space-y-3')}>
          {monitors.length === 0 ? (
            <Callout>{sp.noMonitors}</Callout>
          ) : rows.length === 0 ? (
            <p className="font-desc text-sm text-description">{sp.noComponents}</p>
          ) : (
            <div className="space-y-2.5">
              {rows.map((row, idx) => (
                <div
                  key={row.id ?? `new-${idx}`}
                  className="grid items-end gap-2.5 rounded-lg bg-fill-weak p-3.5 sm:grid-cols-[1fr_1fr_1.2fr_auto]"
                >
                  <Field label={sp.groupName}>
                    <Input
                      disabled={!canWrite}
                      placeholder={sp.groupPlaceholder}
                      value={row.group_name}
                      onChange={(e) =>
                        setRows((prev) => prev.map((r, i) => (i === idx ? { ...r, group_name: e.target.value } : r)))
                      }
                    />
                  </Field>
                  <Field label={sp.displayName}>
                    <Input
                      disabled={!canWrite}
                      placeholder={sp.displayPlaceholder}
                      value={row.display_name}
                      onChange={(e) =>
                        setRows((prev) => prev.map((r, i) => (i === idx ? { ...r, display_name: e.target.value } : r)))
                      }
                    />
                  </Field>
                  <Field label={sp.monitor}>
                    <NativeSelect
                      aria-label={sp.monitor}
                      disabled={!canWrite}
                      value={row.monitor_id}
                      onChange={(e) =>
                        setRows((prev) => prev.map((r, i) => (i === idx ? { ...r, monitor_id: e.target.value } : r)))
                      }
                    >
                      {monitors.map((m) => (
                        <option key={m.id} value={m.id}>
                          {m.name}
                        </option>
                      ))}
                    </NativeSelect>
                  </Field>
                  {canWrite && (
                    <div className="flex h-10 items-center gap-0.5">
                      <Button
                        type="button"
                        size="icon-sm"
                        variant="ghost"
                        aria-label={sp.moveUp}
                        title={sp.moveUp}
                        disabled={idx === 0}
                        onClick={() => moveRow(idx, -1)}
                      >
                        <ArrowUp />
                      </Button>
                      <Button
                        type="button"
                        size="icon-sm"
                        variant="ghost"
                        aria-label={sp.moveDown}
                        title={sp.moveDown}
                        disabled={idx === rows.length - 1}
                        onClick={() => moveRow(idx, 1)}
                      >
                        <ArrowDown />
                      </Button>
                      <Button
                        type="button"
                        size="icon-sm"
                        variant="danger-ghost"
                        aria-label={sp.removeComponent}
                        title={sp.removeComponent}
                        onClick={() => setRows((prev) => prev.filter((_, i) => i !== idx))}
                      >
                        <Trash2 />
                      </Button>
                    </div>
                  )}
                </div>
              ))}
            </div>
          )}
        </CardBody>
        {canWrite && monitors.length > 0 && (
          <CardFooter className={cn(SEC_FOOT, 'justify-end')}>
            <Button variant="primary" size="sm" loading={saveItems.isPending} onClick={() => saveItems.mutate()}>
              {sp.saveComponents}
            </Button>
          </CardFooter>
        )}
      </Card>

      {/* Public incidents */}
      <Card className="border-t border-border-light pt-6">
        <CardHeader
          className={SEC_HEAD}
          title={sp.incidentsTitle}
          description={sp.incidentsHint}
          actions={
            canWrite && (
              <Button size="sm" variant="primary" onClick={() => setPostingIncident(true)}>
                <Megaphone />
                {sp.newIncident}
              </Button>
            )
          }
        />
        <CardBody className={SEC_BODY}>
          {page.incidents.length === 0 ? (
            <p className="font-desc text-sm text-description">{sp.noIncidents}</p>
          ) : (
            <ul className="divide-y divide-border-light">
              {page.incidents.map((inc) => (
                <li key={inc.id} className="space-y-2 py-4 first:pt-0 last:pb-0">
                  <div className="flex flex-wrap items-start justify-between gap-3">
                    <div className="min-w-0 space-y-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="font-medium text-title">{inc.title}</span>
                        <Badge tone={inc.status === 'resolved' ? 'ok' : inc.impact === 'critical' || inc.impact === 'major' ? 'danger' : 'warn'}>
                          {sp.statuses[inc.status]}
                        </Badge>
                        <Badge tone="outline">{sp.impacts[inc.impact]}</Badge>
                      </div>
                      <p className="font-desc text-xs text-description">{fmtDateTime(lang, inc.updated_at)}</p>
                    </div>
                    {canWrite && (
                      <div className="flex items-center gap-1">
                        <Button size="sm" variant="secondary" onClick={() => setUpdatingIncident(inc)}>
                          {sp.postUpdate}
                        </Button>
                        <Button
                          size="icon-sm"
                          variant="danger-ghost"
                          aria-label={`${sp.deleteIncident} ${inc.title}`}
                          title={sp.deleteIncident}
                          onClick={() => setDeletingIncident(inc)}
                        >
                          <Trash2 />
                        </Button>
                      </div>
                    )}
                  </div>
                  {inc.updates.length > 0 && (
                    <div className="space-y-1.5 border-l-2 border-border-light pl-3">
                      {[...inc.updates].reverse().map((u) => (
                        <div key={u.id} className="text-sm">
                          <span className="font-medium text-subtitle">[{sp.statuses[u.status]}]</span>{' '}
                          <span className="text-body">{u.message}</span>
                        </div>
                      ))}
                    </div>
                  )}
                </li>
              ))}
            </ul>
          )}
        </CardBody>
      </Card>

      {postingIncident && (
        <CreateIncidentDialog
          org={org}
          page={page}
          onClose={() => setPostingIncident(false)}
          onCreated={() => {
            setPostingIncident(false)
            void qc.invalidateQueries({ queryKey: qk.statusPage(org, page.id) })
            toast(sp.incidentCreated)
          }}
        />
      )}

      {updatingIncident && (
        <AddIncidentUpdateDialog
          org={org}
          pageId={page.id}
          incident={updatingIncident}
          onClose={() => setUpdatingIncident(null)}
          onUpdated={() => {
            setUpdatingIncident(null)
            void qc.invalidateQueries({ queryKey: qk.statusPage(org, page.id) })
            toast(sp.incidentUpdated)
          }}
        />
      )}

      {deletingIncident && (
        <ConfirmDialog
          open
          onOpenChange={(open) => { if (!open) setDeletingIncident(null) }}
          title={sp.deleteIncidentTitle}
          body={sp.deleteIncidentBody(deletingIncident.title)}
          confirmLabel={t.common.delete}
          danger
          loading={delInc.isPending}
          onConfirm={() => delInc.mutate(deletingIncident.id)}
        />
      )}
    </>
  )
}

function StatusPageDialog({
  org,
  page,
  isOwner,
  onClose,
  onSaved,
}: {
  org: string
  page?: StatusPage
  isOwner: boolean
  onClose: () => void
  onSaved: (saved: StatusPageDetail) => void
}) {
  const sp = useStatusPageText()
  const t = useT()
  const [slug, setSlug] = React.useState(page?.slug ?? '')
  const [title, setTitle] = React.useState(page?.title ?? '')
  const [description, setDescription] = React.useState(page?.description ?? '')
  const [customDomain, setCustomDomain] = React.useState(page?.custom_domain ?? '')
  const [enabled, setEnabled] = React.useState(page?.enabled ?? true)
  const [showUptimePct, setShowUptimePct] = React.useState(page?.show_uptime_pct ?? true)
  const [showLatency, setShowLatency] = React.useState(page?.show_latency ?? false)

  const save = useMutation({
    mutationFn: () => {
      const body = {
        slug: slug.trim().toLowerCase(),
        title: title.trim(),
        description: description.trim(),
        ...(isOwner ? { custom_domain: customDomain.trim().toLowerCase() } : {}),
        enabled,
        show_uptime_pct: showUptimePct,
        show_latency: showLatency,
      }
      return page ? api.updateStatusPage(org, page.id, body) : api.createStatusPage(org, body)
    },
    onSuccess: (res) => onSaved(res),
  })

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !save.isPending) onClose() }}>
      <DialogContent
        title={page ? sp.editPage : sp.createPage}
        dismissible={!save.isPending}
        className="sm:max-w-lg"
        footer={
          <>
            <Button disabled={save.isPending} onClick={onClose}>
              {t.common.cancel}
            </Button>
            <Button
              type="submit"
              form="status-page-form"
              variant="primary"
              loading={save.isPending}
              disabled={!slug.trim() || !title.trim()}
            >
              {t.common.save}
            </Button>
          </>
        }
      >
        <form
          id="status-page-form"
          className="space-y-4"
          onSubmit={(e) => {
            e.preventDefault()
            save.mutate()
          }}
        >
          <Field label={sp.title} htmlFor="sp-title">
            <Input id="sp-title" required maxLength={120} value={title} onChange={(e) => setTitle(e.target.value)} />
          </Field>
          <Field label={sp.slug} htmlFor="sp-slug" hint={sp.slugHint}>
            <Input id="sp-slug" className="font-mono" required maxLength={64} placeholder="acme-status" value={slug} onChange={(e) => setSlug(e.target.value)} />
          </Field>
          <Field label={sp.description} htmlFor="sp-desc">
            <Textarea id="sp-desc" rows={2} maxLength={1000} value={description} onChange={(e) => setDescription(e.target.value)} />
          </Field>
          <Field
            label={sp.customDomain}
            htmlFor="sp-domain"
            hint={isOwner ? sp.customDomainHint : sp.customDomainOwnerOnly}
          >
            <Input
              id="sp-domain"
              className="font-mono"
              disabled={!isOwner}
              placeholder="status.example.com"
              value={customDomain}
              onChange={(e) => setCustomDomain(e.target.value)}
            />
          </Field>
          <div className="divide-y divide-border-light rounded-lg bg-fill-weak">
            <label className="flex items-center justify-between gap-4 px-3.5 py-2.5 text-sm font-medium text-title">
              <span>{sp.enabled}</span>
              <Switch
                checked={enabled}
                disabled={!isOwner && !!page?.custom_domain}
                onCheckedChange={setEnabled}
                aria-label={sp.enabled}
              />
            </label>
            <label className="flex items-center justify-between gap-4 px-3.5 py-2.5 text-sm font-medium text-title">
              <span>{sp.showUptimePct}</span>
              <Switch checked={showUptimePct} onCheckedChange={setShowUptimePct} aria-label={sp.showUptimePct} />
            </label>
            <label className="flex items-center justify-between gap-4 px-3.5 py-2.5 text-sm font-medium text-title">
              <span>{sp.showLatency}</span>
              <Switch checked={showLatency} onCheckedChange={setShowLatency} aria-label={sp.showLatency} />
            </label>
          </div>
          {save.error && <Callout tone="danger">{errorText(t, save.error)}</Callout>}
        </form>
      </DialogContent>
    </Dialog>
  )
}

function CreateIncidentDialog({
  org,
  page,
  onClose,
  onCreated,
}: {
  org: string
  page: StatusPageDetail
  onClose: () => void
  onCreated: () => void
}) {
  const sp = useStatusPageText()
  const t = useT()
  const [title, setTitle] = React.useState('')
  const [status, setStatus] = React.useState<StatusIncidentState>('investigating')
  const [impact, setImpact] = React.useState<StatusIncidentImpact>('minor')
  const [affected, setAffected] = React.useState<string[]>([])
  const [message, setMessage] = React.useState('')

  const create = useMutation({
    mutationFn: () =>
      api.createStatusIncident(org, page.id, {
        title: title.trim(),
        status,
        impact,
        affected_item_ids: affected,
        message: message.trim() || undefined,
      }),
    onSuccess: () => onCreated(),
  })

  const toggleItem = (id: string) =>
    setAffected((prev) => (prev.includes(id) ? prev.filter((x) => x !== id) : [...prev, id]))

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !create.isPending) onClose() }}>
      <DialogContent
        title={sp.newIncident}
        dismissible={!create.isPending}
        className="sm:max-w-lg"
        footer={
          <>
            <Button disabled={create.isPending} onClick={onClose}>
              {t.common.cancel}
            </Button>
            <Button type="submit" form="create-incident-form" variant="primary" loading={create.isPending} disabled={!title.trim()}>
              {sp.newIncident}
            </Button>
          </>
        }
      >
        <form
          id="create-incident-form"
          className="space-y-4"
          onSubmit={(e) => {
            e.preventDefault()
            create.mutate()
          }}
        >
          <Field label={sp.incidentTitle} htmlFor="inc-title">
            <Input
              id="inc-title"
              required
              maxLength={200}
              placeholder={sp.incidentTitlePlaceholder}
              value={title}
              onChange={(e) => setTitle(e.target.value)}
            />
          </Field>
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label={sp.status} htmlFor="inc-status">
              <NativeSelect
                id="inc-status"
                value={status}
                onChange={(e) => setStatus(e.target.value as StatusIncidentState)}
              >
                {(['investigating', 'identified', 'monitoring', 'resolved'] as const).map((st) => (
                  <option key={st} value={st}>
                    {sp.statuses[st]}
                  </option>
                ))}
              </NativeSelect>
            </Field>
            <Field label={sp.impact} htmlFor="inc-impact">
              <NativeSelect
                id="inc-impact"
                value={impact}
                onChange={(e) => setImpact(e.target.value as StatusIncidentImpact)}
              >
                {(['none', 'minor', 'major', 'critical'] as const).map((imp) => (
                  <option key={imp} value={imp}>
                    {sp.impacts[imp]}
                  </option>
                ))}
              </NativeSelect>
            </Field>
          </div>
          {page.items.length > 0 && (
            <Field label={sp.affectedComponents}>
              <div className="grid grid-cols-2 gap-1.5 rounded-lg bg-fill-weak p-2.5">
                {page.items.map((it) => (
                  <label key={it.id} className="flex min-h-8 cursor-pointer items-center gap-2 rounded-md px-2 py-1 text-xs text-body hover:bg-fill">
                    <Checkbox checked={affected.includes(it.id)} onChange={() => toggleItem(it.id)} />
                    <span className="truncate">{it.display_name}</span>
                  </label>
                ))}
              </div>
            </Field>
          )}
          <Field label={sp.initialMessage} htmlFor="inc-msg">
            <Textarea
              id="inc-msg"
              rows={3}
              maxLength={4000}
              placeholder={sp.updateMessagePlaceholder}
              value={message}
              onChange={(e) => setMessage(e.target.value)}
            />
          </Field>
          {create.error && <Callout tone="danger">{errorText(t, create.error)}</Callout>}
        </form>
      </DialogContent>
    </Dialog>
  )
}

function AddIncidentUpdateDialog({
  org,
  pageId,
  incident,
  onClose,
  onUpdated,
}: {
  org: string
  pageId: string
  incident: StatusIncident
  onClose: () => void
  onUpdated: () => void
}) {
  const sp = useStatusPageText()
  const t = useT()
  const [status, setStatus] = React.useState<StatusIncidentState>(incident.status)
  const [message, setMessage] = React.useState('')

  const add = useMutation({
    mutationFn: () => api.addStatusIncidentUpdate(org, pageId, incident.id, { status, message: message.trim() }),
    onSuccess: () => onUpdated(),
  })

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !add.isPending) onClose() }}>
      <DialogContent
        title={sp.postUpdate}
        description={incident.title}
        dismissible={!add.isPending}
        footer={
          <>
            <Button disabled={add.isPending} onClick={onClose}>
              {t.common.cancel}
            </Button>
            <Button type="submit" form="incident-update-form" variant="primary" loading={add.isPending} disabled={!message.trim()}>
              {sp.postUpdate}
            </Button>
          </>
        }
      >
        <form
          id="incident-update-form"
          className="space-y-4"
          onSubmit={(e) => {
            e.preventDefault()
            add.mutate()
          }}
        >
          <Field label={sp.status} htmlFor="inc-upd-status">
            <NativeSelect
              id="inc-upd-status"
              value={status}
              onChange={(e) => setStatus(e.target.value as StatusIncidentState)}
            >
              {(['investigating', 'identified', 'monitoring', 'resolved'] as const).map((st) => (
                <option key={st} value={st}>
                  {sp.statuses[st]}
                </option>
              ))}
            </NativeSelect>
          </Field>
          <Field label={sp.updateMessage} htmlFor="inc-upd-msg">
            <Textarea
              id="inc-upd-msg"
              required
              rows={4}
              maxLength={4000}
              placeholder={sp.updateMessagePlaceholder}
              value={message}
              onChange={(e) => setMessage(e.target.value)}
            />
          </Field>
          {add.error && <Callout tone="danger">{errorText(t, add.error)}</Callout>}
        </form>
      </DialogContent>
    </Dialog>
  )
}
