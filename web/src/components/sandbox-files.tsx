import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ChevronRight,
  FileCode2,
  FilePlus2,
  Folder,
  FolderOpen,
  Lock,
  RefreshCw,
  RotateCcw,
  Save,
  Trash2,
  X,
} from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { Sandbox, SandboxFileEntry } from '@/lib/types'
import { cn, fmtBytes } from '@/lib/utils'
import { useT } from '@/i18n'
import { useSandboxText } from '@/i18n/sandboxes'
import { toastError } from '@/components/toast-error'
import { CopyButton, ErrorState, Mono } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { Badge } from '@/components/ui/badge'
import { Button, Spinner } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'
import { Field, Input, Textarea } from '@/components/ui/input'

const PROTECTED_PATHS = new Set(['/', '/home', '/home/user', '/tmp'])

export interface DecodedSandboxFile {
  text: string
  binary: boolean
}

export interface OpenSandboxFile {
  path: string
  original: string
  draft: string
  size: number
  truncated: boolean
  binary: boolean
}

/** Validates a new file path: must be absolute, non-root, and not end with a trailing slash. */
export function isValidNewSandboxFilePath(raw: string): boolean {
  const trimmed = raw.trim()
  return trimmed.length > 1 && trimmed.startsWith('/') && !trimmed.endsWith('/')
}

/** Tracks the latest in-flight file read so stale responses are aborted and ignored. */
export function createLatestRequestGate() {
  let seq = 0
  let activeAbort: AbortController | null = null
  return {
    begin(): { id: number; signal: AbortSignal } {
      activeAbort?.abort()
      const ctl = new AbortController()
      activeAbort = ctl
      return { id: ++seq, signal: ctl.signal }
    },
    isCurrent(id: number, signal?: AbortSignal): boolean {
      return id === seq && !signal?.aborted
    },
    finish(id: number, signal?: AbortSignal): boolean {
      if (id !== seq) return false
      if (activeAbort?.signal === signal) activeAbort = null
      return true
    },
    cancel(): void {
      seq += 1
      activeAbort?.abort()
      activeAbort = null
    },
  }
}

/** Checks whether `tail` is strictly the incomplete prefix of a multi-byte UTF-8 sequence. */
function isIncompleteUtf8Tail(tail: Uint8Array): boolean {
  if (tail.length === 0 || tail.length > 3) return false
  const lead = tail[0]!
  if (lead < 0xc2 || lead > 0xf4) return false
  const expectedLen = lead < 0xe0 ? 2 : lead < 0xf0 ? 3 : 4
  if (tail.length >= expectedLen) return false
  for (let i = 1; i < tail.length; i++) {
    if ((tail[i]! & 0xc0) !== 0x80) return false
  }
  return true
}

/**
 * Decodes a base64 (or utf8 fallback) sandbox file payload and flags binary or invalid UTF-8
 * content so the editor stays strictly read-only instead of corrupting non-text files.
 */
export function decodeSandboxFileContent(
  content: string,
  encoding: 'utf8' | 'base64',
  truncated = false,
): DecodedSandboxFile {
  if (encoding !== 'base64') {
    const hasNul = content.includes('\u0000')
    return { text: hasNul ? '' : content, binary: hasNul }
  }
  let bytes: Uint8Array
  try {
    const bin = atob(content.replace(/\s+/g, ''))
    bytes = new Uint8Array(bin.length)
    for (let i = 0; i < bin.length; i++) {
      const code = bin.charCodeAt(i)
      if (code === 0) return { text: '', binary: true }
      bytes[i] = code
    }
  } catch {
    return { text: '', binary: true }
  }
  const decoder = new TextDecoder('utf-8', { fatal: true })
  try {
    return { text: decoder.decode(bytes), binary: false }
  } catch {
    // A valid UTF-8 text file truncated at an arbitrary byte limit may end mid-codepoint (1–3 bytes).
    if (truncated && bytes.length > 1) {
      const maxTrim = Math.min(3, bytes.length - 1)
      for (let trim = 1; trim <= maxTrim; trim++) {
        const tail = bytes.subarray(bytes.length - trim)
        if (!isIncompleteUtf8Tail(tail)) continue
        try {
          return { text: decoder.decode(bytes.subarray(0, bytes.length - trim)), binary: false }
        } catch {
          // continue checking
        }
      }
    }
    return { text: '', binary: true }
  }
}

/**
 * Applies a completed save response to editor state without clobbering keystrokes typed while the
 * save was in flight or overwriting a different file if the user switched files.
 */
export function applySavedFileState(
  prev: OpenSandboxFile | null,
  submittedPath: string,
  submittedContent: string,
  savedSize: number,
): OpenSandboxFile | null {
  if (!prev || prev.path !== submittedPath) return prev
  return {
    ...prev,
    original: submittedContent,
    size: savedSize,
    truncated: false,
    binary: false,
  }
}

function splitBreadcrumbs(dirPath: string): { label: string; path: string }[] {
  const clean = dirPath === '/' ? '/' : dirPath.replace(/\/+$/, '')
  const parts = clean.split('/').filter(Boolean)
  const out: { label: string; path: string }[] = [{ label: '/', path: '/' }]
  let acc = ''
  for (const part of parts) {
    acc += `/${part}`
    out.push({ label: part, path: acc })
  }
  return out
}

export function SandboxFilesPanel({
  org,
  sandbox,
  canOperate,
  navigateToDir,
  onDirChange,
  onActivity,
}: {
  org: string
  sandbox: Sandbox
  canOperate: boolean
  navigateToDir?: { path: string; seq: number } | null
  onDirChange?: (dir: string) => void
  onActivity?: () => void
}) {
  const t = useT()
  const st = useSandboxText()
  const qc = useQueryClient()
  const isRunning = sandbox.status === 'running'
  const enabled = isRunning && canOperate

  const [dirPath, setDirPath] = React.useState('/home/user')
  const [openFile, setOpenFile] = React.useState<OpenSandboxFile | null>(null)
  const [loadingFile, setLoadingFile] = React.useState<string | null>(null)
  const [creating, setCreating] = React.useState(false)
  const [newPath, setNewPath] = React.useState('/home/user/')
  const [newContent, setNewContent] = React.useState('')
  const [deleteTarget, setDeleteTarget] = React.useState<SandboxFileEntry | null>(null)

  const [openGate] = React.useState(createLatestRequestGate)

  const cancelPendingOpen = React.useCallback(() => {
    openGate.cancel()
    setLoadingFile(null)
  }, [openGate])

  React.useEffect(() => () => openGate.cancel(), [openGate])

  const listQ = useQuery({
    ...q.sandboxFiles(org, sandbox.id, dirPath),
    enabled,
  })

  const navigateDir = React.useCallback(
    (next: string) => {
      cancelPendingOpen()
      const clean = next === '/' ? '/' : next.replace(/\/+$/, '')
      setDirPath(clean)
      setOpenFile(null)
      onDirChange?.(clean)
    },
    [cancelPendingOpen, onDirChange],
  )

  React.useEffect(() => {
    if (navigateToDir?.path) {
      navigateDir(navigateToDir.path)
    }
  }, [navigateToDir?.path, navigateToDir?.seq, navigateDir])

  const openEntry = async (entry: SandboxFileEntry) => {
    if (entry.is_dir) {
      navigateDir(entry.path)
      return
    }
    const req = openGate.begin()
    setLoadingFile(entry.path)
    try {
      const res = await api.readSandboxFile(org, sandbox.id, entry.path, 'base64', req.signal)
      if (!openGate.isCurrent(req.id, req.signal)) return
      const truncated = !!res.truncated
      const decoded = decodeSandboxFileContent(res.content, res.encoding, truncated)
      setOpenFile({
        path: res.path,
        original: decoded.text,
        draft: decoded.text,
        size: res.size,
        truncated,
        binary: decoded.binary,
      })
      onActivity?.()
    } catch (e) {
      if (!openGate.isCurrent(req.id, req.signal)) return
      if (e instanceof DOMException && e.name === 'AbortError') return
      toastError(t, e)
    } finally {
      if (openGate.finish(req.id, req.signal)) {
        setLoadingFile(null)
      }
    }
  }

  const saveFile = useMutation({
    mutationFn: (vars: { path: string; content: string; dir: string }) =>
      api.writeSandboxFile(org, sandbox.id, {
        path: vars.path,
        content: vars.content,
        encoding: 'utf8',
      }),
    onSuccess: (res, vars) => {
      setOpenFile((prev) => applySavedFileState(prev, vars.path, vars.content, res.size))
      void qc.invalidateQueries({ queryKey: qk.sandboxFiles(org, sandbox.id, vars.dir) })
      onActivity?.()
      toast(st.files.saved)
    },
    onError: (e) => toastError(t, e),
  })

  const createFile = useMutation({
    mutationFn: (vars: { path: string; content: string; dir: string }) =>
      api.writeSandboxFile(org, sandbox.id, {
        path: vars.path,
        content: vars.content,
        encoding: 'utf8',
      }),
    onSuccess: (res, vars) => {
      cancelPendingOpen()
      const savedPath = res.path || vars.path
      setCreating(false)
      setNewContent('')
      void qc.invalidateQueries({ queryKey: qk.sandboxFiles(org, sandbox.id, vars.dir) })
      setOpenFile({
        path: savedPath,
        original: vars.content,
        draft: vars.content,
        size: res.size,
        truncated: false,
        binary: false,
      })
      onActivity?.()
      toast(st.files.created)
    },
    onError: (e) => toastError(t, e),
  })

  const delFile = useMutation({
    mutationFn: (entry: SandboxFileEntry) => api.deleteSandboxFile(org, sandbox.id, entry.path),
    onSuccess: (_res, entry) => {
      setDeleteTarget(null)
      if (openFile?.path === entry.path) {
        cancelPendingOpen()
        setOpenFile(null)
      }
      void qc.invalidateQueries({ queryKey: qk.sandboxFiles(org, sandbox.id, dirPath) })
      onActivity?.()
      toast(st.files.deleted)
    },
    onError: (e) => {
      setDeleteTarget(null)
      toastError(t, e)
    },
  })

  const openCreateDialog = () => {
    const base = dirPath === '/' ? '/' : `${dirPath}/`
    setNewPath(base)
    setNewContent('')
    setCreating(true)
  }

  const handleSave = () => {
    if (!openFile || openFile.truncated || openFile.binary || openFile.draft === openFile.original) return
    const submittedPath = openFile.path
    const submittedContent = openFile.draft
    saveFile.mutate({ path: submittedPath, content: submittedContent, dir: dirPath })
  }

  const handleCreateSubmit = (e: React.FormEvent) => {
    e.preventDefault()
    if (!isValidNewSandboxFilePath(newPath)) return
    createFile.mutate({ path: newPath.trim(), content: newContent, dir: dirPath })
  }

  const readOnly = openFile !== null && (openFile.truncated || openFile.binary)
  const dirty = openFile !== null && !readOnly && openFile.draft !== openFile.original
  const validNewPath = isValidNewSandboxFilePath(newPath)
  const crumbs = splitBreadcrumbs(dirPath)
  const entries = listQ.data?.entries ?? []

  return (
    <div className="flex h-[min(66vh,620px)] min-h-[420px] flex-col overflow-hidden rounded-xl border border-border-light bg-surface">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border-light bg-fill-weak/60 px-3.5 py-2.5">
        <div className="flex min-w-0 items-center gap-2">
          <FolderOpen className="size-4 shrink-0 text-description" />
          <h2 className="text-sm font-medium text-title">{st.files.title}</h2>
          <div className="flex items-center gap-1">
            {['/home/user', '/tmp'].map((p) => (
              <button
                key={p}
                type="button"
                disabled={!enabled}
                onClick={() => navigateDir(p)}
                className={cn(
                  'rounded-full px-2 py-0.5 font-mono text-[11px] transition-colors disabled:opacity-50',
                  dirPath === p && !openFile
                    ? 'bg-surface text-title shadow-xs ring-1 ring-border-light'
                    : 'text-description hover:bg-fill-weak hover:text-title',
                )}
              >
                {p}
              </button>
            ))}
          </div>
        </div>
        <div className="flex items-center gap-1">
          {enabled && (
            <>
              <Button
                type="button"
                size="xs"
                variant="secondary"
                onClick={openCreateDialog}
              >
                <FilePlus2 className="size-3.5" />
                {st.files.newFile}
              </Button>
              <Button
                type="button"
                size="icon-xs"
                variant="ghost"
                aria-label={st.refresh}
                onClick={() => void listQ.refetch()}
              >
                <RefreshCw className={cn('size-3.5', listQ.isFetching && 'animate-spin')} />
              </Button>
            </>
          )}
        </div>
      </div>

      {!canOperate ? (
        <div className="flex flex-1 items-center justify-center p-6">
          <EmptyState icon={Lock} title={st.files.title} body={st.files.viewerBlocked} className="py-4" />
        </div>
      ) : !isRunning ? (
        <div className="flex flex-1 items-center justify-center p-6">
          <EmptyState icon={Folder} title={st.files.title} body={st.files.stoppedHint} className="py-4" />
        </div>
      ) : (
        <>
          <nav
            aria-label={st.files.title}
            className="flex items-center gap-0.5 overflow-x-auto border-b border-border-light px-3 py-1.5 font-mono text-xs scrollbar-none"
          >
            {crumbs.map((c, idx) => (
              <React.Fragment key={c.path}>
                {idx > 0 && <ChevronRight className="size-3 shrink-0 text-helper" />}
                <button
                  type="button"
                  onClick={() => navigateDir(c.path)}
                  className={cn(
                    'shrink-0 rounded px-1.5 py-0.5 transition-colors hover:bg-fill-weak hover:text-title',
                    idx === crumbs.length - 1 && !openFile ? 'font-medium text-title' : 'text-description',
                  )}
                >
                  {c.label}
                </button>
              </React.Fragment>
            ))}
          </nav>

          {openFile ? (
            <div className="flex min-h-0 flex-1 flex-col">
              <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border-light bg-fill-weak/40 px-3 py-2">
                <div className="flex min-w-0 items-center gap-1.5">
                  <FileCode2 className="size-3.5 shrink-0 text-description" />
                  <Mono className="truncate text-xs text-title">{openFile.path}</Mono>
                  <CopyButton value={openFile.path} className="-my-1 shrink-0" />
                  {readOnly && <Badge tone="warn">{st.files.readOnlyBadge}</Badge>}
                  {dirty && <Badge tone="warn">{st.files.unsaved}</Badge>}
                </div>
                <div className="flex shrink-0 items-center gap-1">
                  {dirty && (
                    <Button
                      type="button"
                      size="xs"
                      variant="ghost"
                      onClick={() => setOpenFile((prev) => (prev ? { ...prev, draft: prev.original } : null))}
                    >
                      <RotateCcw className="size-3" />
                      {st.files.revert}
                    </Button>
                  )}
                  <Button
                    type="button"
                    size="xs"
                    variant="primary"
                    disabled={!dirty || readOnly}
                    loading={saveFile.isPending}
                    onClick={handleSave}
                  >
                    <Save className="size-3" />
                    {st.files.save}
                  </Button>
                  <Button
                    type="button"
                    size="icon-xs"
                    variant="ghost"
                    aria-label={st.files.close}
                    onClick={() => {
                      cancelPendingOpen()
                      setOpenFile(null)
                    }}
                  >
                    <X className="size-3.5" />
                  </Button>
                </div>
              </div>
              {openFile.binary ? (
                <div className="px-3 pt-2">
                  <Callout tone="warn">{st.files.binaryFile}</Callout>
                </div>
              ) : openFile.truncated ? (
                <div className="px-3 pt-2">
                  <Callout tone="warn">{st.files.truncatedFile}</Callout>
                </div>
              ) : null}
              {openFile.binary ? (
                <div className="flex min-h-0 flex-1 items-center justify-center p-6">
                  <EmptyState
                    icon={Lock}
                    title={st.files.readOnlyBadge}
                    body={st.files.binaryPreviewHint}
                    className="py-4"
                  />
                </div>
              ) : (
                <textarea
                  aria-label={openFile.path}
                  spellCheck={false}
                  readOnly={readOnly}
                  aria-readonly={readOnly || undefined}
                  value={openFile.draft}
                  onChange={(e) =>
                    setOpenFile((prev) =>
                      prev && !prev.truncated && !prev.binary ? { ...prev, draft: e.target.value } : prev,
                    )
                  }
                  className={cn(
                    'min-h-0 flex-1 resize-none bg-surface p-3 font-mono text-xs leading-relaxed text-title outline-none scrollbar-thin',
                    readOnly && 'bg-fill-weak/30 text-subtitle',
                  )}
                />
              )}
              <div className="flex items-center justify-between border-t border-border-light px-3 py-1.5 font-mono text-[11px] text-description">
                <span>{fmtBytes(openFile.size)}</span>
                <span>{openFile.binary ? st.files.binaryEncoding : 'UTF-8'}</span>
              </div>
            </div>
          ) : (
            <div className="min-h-0 flex-1 overflow-y-auto scrollbar-thin">
              {listQ.isPending ? (
                <div className="space-y-2 p-3">
                  {[0, 1, 2, 3].map((i) => (
                    <Skeleton key={i} className="h-7 w-full" />
                  ))}
                </div>
              ) : listQ.isError ? (
                <div className="p-3">
                  <ErrorState error={listQ.error} onRetry={() => void listQ.refetch()} className="py-6" />
                </div>
              ) : entries.length === 0 ? (
                <div className="flex h-full items-center justify-center p-6 text-center font-desc text-sm text-description">
                  {st.files.emptyDir}
                </div>
              ) : (
                <>
                  {listQ.data?.truncated && (
                    <div className="px-3 pt-2">
                      <Callout tone="info">{st.files.truncatedDir}</Callout>
                    </div>
                  )}
                  <ul className="divide-y divide-border-light">
                    {entries.map((entry) => {
                      const canDelete = !PROTECTED_PATHS.has(entry.path) && (entry.path.startsWith('/home/user/') || entry.path.startsWith('/tmp/'))
                      const opening = loadingFile === entry.path
                      return (
                        <li
                          key={entry.path}
                          className="group flex items-center gap-2 px-3 py-2 transition-colors hover:bg-fill-weak"
                        >
                          <button
                            type="button"
                            disabled={opening}
                            onClick={() => void openEntry(entry)}
                            className="flex min-w-0 flex-1 items-center gap-2 text-left"
                          >
                            {opening ? (
                              <Spinner className="size-4 shrink-0 text-description" />
                            ) : entry.is_dir ? (
                              <Folder className="size-4 shrink-0 text-subtitle" />
                            ) : (
                              <FileCode2 className="size-4 shrink-0 text-description" />
                            )}
                            <span className="min-w-0 flex-1 truncate font-mono text-xs text-title">
                              {entry.name}
                              {entry.is_dir ? '/' : ''}
                            </span>
                            {!entry.is_dir && (
                              <span className="shrink-0 font-mono text-[11px] tabular-nums text-description">
                                {fmtBytes(entry.size)}
                              </span>
                            )}
                          </button>
                          {canDelete && (
                            <Button
                              type="button"
                              size="icon-xs"
                              variant="ghost"
                              aria-label={`${t.common.delete} ${entry.name}`}
                              className="opacity-60 hover:text-danger-fg hover:opacity-100 group-hover:opacity-100"
                              onClick={() => setDeleteTarget(entry)}
                            >
                              <Trash2 className="size-3.5" />
                            </Button>
                          )}
                        </li>
                      )
                    })}
                  </ul>
                </>
              )}
            </div>
          )}
        </>
      )}

      <Dialog open={creating} onOpenChange={(v) => { if (!createFile.isPending) setCreating(v) }}>
        <DialogContent
          title={st.files.newFileTitle}
          className="sm:max-w-[520px]"
          dismissible={!createFile.isPending}
          footer={
            <>
              <Button type="button" disabled={createFile.isPending} onClick={() => setCreating(false)}>
                {t.common.cancel}
              </Button>
              <Button
                type="submit"
                form="sandbox-new-file"
                variant="primary"
                loading={createFile.isPending}
                disabled={!validNewPath}
              >
                {st.files.create}
              </Button>
            </>
          }
        >
          <form
            id="sandbox-new-file"
            onSubmit={handleCreateSubmit}
            className="flex flex-col gap-4"
          >
            <Field label={st.files.pathLabel} htmlFor="sbx-new-file-path">
              <Input
                id="sbx-new-file-path"
                inputSize="md"
                autoFocus
                className="font-mono"
                placeholder={st.files.pathPlaceholder}
                value={newPath}
                onChange={(e) => setNewPath(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter' && !isValidNewSandboxFilePath(newPath)) {
                    e.preventDefault()
                  }
                }}
              />
            </Field>
            <Field label={st.files.contentLabel} htmlFor="sbx-new-file-content">
              <Textarea
                id="sbx-new-file-content"
                rows={8}
                className="font-mono text-xs"
                spellCheck={false}
                value={newContent}
                onChange={(e) => setNewContent(e.target.value)}
              />
            </Field>
          </form>
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={!!deleteTarget}
        onOpenChange={(v) => { if (!v) setDeleteTarget(null) }}
        title={deleteTarget ? st.files.deleteTitle(deleteTarget.path) : ''}
        body={st.files.deleteBody}
        confirmLabel={t.common.delete}
        danger
        loading={delFile.isPending}
        onConfirm={() => { if (deleteTarget) delFile.mutate(deleteTarget) }}
      />
    </div>
  )
}
