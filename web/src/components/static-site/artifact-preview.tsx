import * as React from 'react'
import { useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query'
import { Monitor, RefreshCw, Smartphone, Tablet } from 'lucide-react'
import { api } from '@/lib/api'
import {
  decodeStaticText,
  editableFile,
  localAssetPath,
  previewEntry,
  textLimit,
  type Draft,
} from '@/lib/artifacts'
import { useArtifacts } from '@/i18n/artifacts'
import { Button } from '../ui/button'
import { Skeleton } from '../ui/feedback'
import { ErrorState, Segmented } from '../common'

export function snapshotFile(org: string, base: string, path: string) {
  return {
    queryKey: ['org', org, 'snapshot-file', base, path],
    queryFn: ({ signal }: { signal: AbortSignal }) => api.staticFile(org, base, path, signal),
    staleTime: Infinity,
    gcTime: 60_000,
    retry: false,
  }
}

export async function asText(blob: Blob) {
  return decodeStaticText(await blob.arrayBuffer())
}

export function useSnapshotText(org: string, base: string, path: string, enabled: boolean) {
  const client = useQueryClient()
  return useQuery({
    queryKey: ['org', org, 'snapshot-text', base, path],
    queryFn: () => client.fetchQuery(snapshotFile(org, base, path)).then(asText),
    staleTime: Infinity,
    gcTime: 60_000,
    retry: false,
    enabled,
  })
}

const mime: Record<string, string> = {
  js: 'text/javascript',
  mjs: 'text/javascript',
  css: 'text/css',
  svg: 'image/svg+xml',
  png: 'image/png',
  jpg: 'image/jpeg',
  jpeg: 'image/jpeg',
  gif: 'image/gif',
  webp: 'image/webp',
  avif: 'image/avif',
}
async function dataUrl(blob: Blob) {
  return new Promise<string>((resolve, reject) => {
    const reader = new FileReader()
    reader.onload = () => resolve(String(reader.result))
    reader.onerror = () => reject(reader.error)
    reader.readAsDataURL(blob)
  })
}

interface PreviewFiles {
  org: string
  base: string
  draft: Draft
  paths: string[]
  selected: string
  sizes: ReadonlyMap<string, number>
}

async function renderDraft(
  qc: QueryClient,
  { org, base, draft, paths, selected, sizes }: PreviewFiles,
  signal: AbortSignal,
) {
  const path = previewEntry(selected, paths, draft)
  if (!path || !editableFile(path, sizes.get(path))) return ''
  const read = (file: string) => qc.fetchQuery(snapshotFile(org, base, file))
  const source = draft.get(path) ?? (await asText(await read(path)))
  if (!/\.html?$/i.test(path)) {
    if (/\.svg$/i.test(path))
      return `<img style="max-width:100%" src="${await dataUrl(new Blob([source], { type: 'image/svg+xml' }))}">`
    const pre = document.createElement('pre')
    pre.style.whiteSpace = 'pre-wrap'
    pre.style.overflowWrap = 'anywhere'
    pre.textContent = source
    return pre.outerHTML
  }
  // Detached documents have no browsing context. Never attach any tenant
  // element to the panel or fetch URLs from the HTML.
  const doc = document.implementation.createHTMLDocument()
  doc.documentElement.innerHTML = source
  const cache = new Map<string, string>()
  let remaining = 8 << 20
  for (const el of doc.querySelectorAll('script[src],link[rel="stylesheet"][href],img[src]')) {
    signal.throwIfAborted()
    const attr = el.tagName === 'LINK' ? 'href' : 'src'
    const name = localAssetPath(path, el.getAttribute(attr) ?? '')
    if (!name || draft.get(name) === null || (!sizes.has(name) && !draft.has(name))) continue
    const type = mime[name.split('.').at(-1)?.toLowerCase() ?? '']
    if (!type) continue
    let url = cache.get(name)
    if (!url) {
      if (cache.size >= 16 || (sizes.get(name) ?? 0) > Math.min(remaining, textLimit)) continue
      const blob = draft.has(name)
        ? new Blob([draft.get(name)!], { type })
        : await read(name).then((b) => b.slice(0, b.size, type))
      if (blob.size > remaining) continue
      remaining -= blob.size
      url = await dataUrl(blob)
      cache.set(name, url)
    }
    el.removeAttribute('integrity')
    el.setAttribute(attr, url)
  }
  return '<!doctype html>' + doc.documentElement.outerHTML
}

function Frame({ html, width }: { html: string; width: number }) {
  const a = useArtifacts()
  const frame = React.useRef<HTMLIFrameElement>(null)
  const container = React.useRef<HTMLDivElement>(null)
  const [bounds, setBounds] = React.useState({ width, height: 400 })
  React.useLayoutEffect(() => {
    const receive = (event: MessageEvent) => {
      if (
        event.origin !== 'null' ||
        event.source !== frame.current?.contentWindow ||
        event.data !== 'berth.artifact.ready' ||
        !event.ports[0]
      )
        return
      window.removeEventListener('message', receive)
      event.ports[0].postMessage(html)
      event.ports[0].close()
    }
    window.addEventListener('message', receive)
    const observer = new ResizeObserver(([entry]) => setBounds(entry!.contentRect))
    observer.observe(container.current!)
    return () => {
      window.removeEventListener('message', receive)
      observer.disconnect()
    }
  }, [html])
  const scale = Math.min(1, bounds.width / width) || 1
  return (
    <div ref={container} className="relative min-h-0 flex-1 overflow-hidden bg-fill-weak">
      <iframe
        ref={frame}
        title={a.preview}
        sandbox="allow-scripts"
        referrerPolicy="no-referrer"
        src="/_berth/artifact-preview"
        className="absolute left-1/2 top-0 origin-top-left bg-white"
        style={{
          width,
          height: bounds.height / scale,
          transform: `scale(${scale}) translateX(-50%)`,
        }}
      />
    </div>
  )
}

const screens = { desktop: 1280, tablet: 768, phone: 375 }
export function ArtifactPreview(props: PreviewFiles) {
  const a = useArtifacts()
  const [screen, setScreen] = React.useState<keyof typeof screens>('desktop')
  const [refresh, setRefresh] = React.useState(0)
  const [version, setVersion] = React.useState<{ id: number; html: string }>()
  const [error, setError] = React.useState<unknown>()
  const qc = useQueryClient()
  const { org, base, draft, paths, sizes, selected } = props
  React.useEffect(() => {
    const ctrl = new AbortController()
    const timer = setTimeout(() => {
      void renderDraft(qc, { org, base, draft, paths, sizes, selected }, ctrl.signal)
        .then((html) => {
          if (!ctrl.signal.aborted) {
            setError(undefined)
            setVersion((prev) => ({ id: (prev?.id ?? 0) + 1, html }))
          }
        })
        .catch((e) => {
          if (!ctrl.signal.aborted) setError(e)
        })
    }, 250)
    return () => {
      clearTimeout(timer)
      ctrl.abort()
    }
  }, [qc, org, base, draft, paths, sizes, selected, refresh])
  const retry = () => setRefresh((v) => v + 1)
  return (
    <section aria-label={a.preview} className="flex h-full min-h-0 min-w-0 flex-col overflow-hidden bg-surface">
      <div className="flex h-10 max-sm:h-12 shrink-0 items-center justify-between gap-1 border-b border-border-light px-2">
        <h3 className="min-w-0 truncate pl-1 text-xs font-medium text-subtitle">{a.preview}</h3>
        <div className="flex items-center gap-1">
          <Segmented
            className="rounded-[6px] border-0 max-sm:h-11 [&_button]:rounded-[5px] [&_button]:justify-center [&_button]:px-2 max-sm:[&_button]:w-10"
            aria-label={a.preview}
            size="sm"
            value={screen}
            onChange={setScreen}
            options={(
              [
                ['desktop', Monitor],
                ['tablet', Tablet],
                ['phone', Smartphone],
              ] as const
            ).map(([value, Icon]) => ({
              value,
              label: (
                <span title={a[value]}>
                  <Icon className="size-4" />
                  <span className="sr-only">{a[value]}</span>
                </span>
              ),
            }))}
          />
          <Button
            className="rounded-[6px] max-sm:size-10"
            variant="ghost"
            size="icon-sm"
            onClick={retry}
            title={a.refresh}
            aria-label={a.refresh}
          >
            <RefreshCw />
          </Button>
        </div>
      </div>
      {error ? (
        <ErrorState error={error} onRetry={retry} />
      ) : version ? (
        <Frame key={version.id} html={version.html} width={screens[screen]} />
      ) : (
        <Skeleton className="h-80" />
      )}
      <p
        title={a.isolated}
        className="flex min-h-6 shrink-0 items-center border-t border-border-light px-3 text-[10px] text-description"
      >
        {a.isolated}
      </p>
    </section>
  )
}
