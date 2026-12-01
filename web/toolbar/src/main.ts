// Berth preview toolbar. Injected by the edge proxy as
// <script src="/_berth/toolbar.js" defer data-berth-toolbar>. Dependency free, same-origin only,
// rendered inside a Shadow DOM so the app's CSS cannot reach it and its CSS cannot leak.
import { strings, type Strings } from './i18n'

interface Info {
  host: string
  env: { name: string; kind: string }
  service: string
  branch: string
  commit: { sha: string; message: string }
  pr: { number: number; url: string } | null
  status: string
  protected: boolean
  links: { open: string; logs: string; share: string; pr: string }
  logout: string
}

const HOST_TAG = 'berth-toolbar'
const SVGNS = 'http://www.w3.org/2000/svg'

type Attrs = Record<string, string>

function el<K extends keyof HTMLElementTagNameMap>(tag: K, attrs: Attrs = {}, ...kids: (Node | string)[]) {
  const e = document.createElement(tag)
  for (const k in attrs) e.setAttribute(k, attrs[k]!)
  for (const c of kids) e.append(c)
  return e
}

// Icons are built with createElementNS (no innerHTML, so Trusted Types CSPs are fine).
function svg(viewBox: string, cls: string, parts: [string, Attrs][]): SVGSVGElement {
  const s = document.createElementNS(SVGNS, 'svg')
  s.setAttribute('viewBox', viewBox)
  s.setAttribute('class', cls)
  s.setAttribute('aria-hidden', 'true')
  s.setAttribute('focusable', 'false')
  for (const [tag, a] of parts) {
    const p = document.createElementNS(SVGNS, tag)
    for (const k in a) p.setAttribute(k, a[k]!)
    s.append(p)
  }
  return s
}

function mark(): SVGSVGElement {
  const knock = { stroke: 'var(--bt-mark-fg)', 'stroke-width': '1.7', fill: 'none' }
  return svg('0 0 24 24', 'mark', [
    ['rect', { width: '24', height: '24', rx: '6.5', fill: 'var(--bt-mark-bg)' }],
    ['path', { d: 'M8.6 11.2V8.4a.9.9 0 0 1 .9-.9h3.2l2.6 3.7', ...knock, 'stroke-linejoin': 'round' }],
    ['path', { d: 'M4.9 11.2h14.2l-1.75 3.9a1.6 1.6 0 0 1-1.46.95H8.11a1.6 1.6 0 0 1-1.46-.95Z', fill: 'var(--bt-mark-fg)' }],
    [
      'path',
      { d: 'M4.6 18.9c1.23.85 2.47.85 3.7 0s2.47-.85 3.7 0 2.47.85 3.7 0 2.47-.85 3.7 0', ...knock, 'stroke-width': '1.6', 'stroke-linecap': 'round' },
    ],
  ])
}

const line = (d: string): [string, Attrs] => ['path', { d }]
const icon = (...d: string[]) => svg('0 0 24 24', 'ic', d.map(line))
const icons = {
  branch: () => icon('M6 3v12', 'M18 9a3 3 0 1 0 0-6 3 3 0 0 0 0 6Z', 'M6 21a3 3 0 1 0 0-6 3 3 0 0 0 0 6Z', 'M18 9a9 9 0 0 1-9 9'),
  chevron: () => icon('m18 15-6-6-6 6'),
  open: () => icon('M15 3h6v6', 'M10 14 21 3', 'M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6'),
  logs: () => icon('M4 6h16', 'M4 12h10', 'M4 18h14'),
  share: () => icon('M10 13a5 5 0 0 0 7.54.54l3-3a5 5 0 0 0-7.07-7.07l-1.72 1.71', 'M14 11a5 5 0 0 0-7.54-.54l-3 3a5 5 0 0 0 7.07 7.07l1.71-1.71'),
  pr: () => icon('M18 21a3 3 0 1 0 0-6 3 3 0 0 0 0 6Z', 'M6 9a3 3 0 1 0 0-6 3 3 0 0 0 0 6Z', 'M13 6h3a2 2 0 0 1 2 2v7', 'M6 9v12'),
  hide: () => icon('M9.88 9.88a3 3 0 1 0 4.24 4.24', 'M10.73 5.08A10.43 10.43 0 0 1 12 5c7 0 10 7 10 7a13.16 13.16 0 0 1-1.67 2.68', 'M6.61 6.61A13.53 13.53 0 0 0 2 12s3 7 10 7a9.74 9.74 0 0 0 5.39-1.61', 'M2 2l20 20'),
  logout: () => icon('M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4', 'm16 17 5-5-5-5', 'M21 12H9'),
}

const STATUS_TONE: Record<string, string> = {
  live: 'ok', healthy: 'ok',
  queued: 'busy', building: 'busy', starting: 'busy', switching: 'busy',
  failed: 'bad', rolled_back: 'bad',
  sleeping: 'idle', cancelled: 'idle', superseded: 'idle',
}

const str = (v: unknown, max = 512): string => (typeof v === 'string' ? v.slice(0, max) : '')

// Links leave the page only to http(s) URLs; anything else (javascript:, data:) is dropped.
function safeURL(v: unknown): string {
  const s = str(v, 2048)
  if (!s) return ''
  try {
    const u = new URL(s, location.href)
    return u.protocol === 'https:' || u.protocol === 'http:' ? u.href : ''
  } catch {
    return ''
  }
}

// The logout link must stay on this origin.
function samePath(v: unknown): string {
  const s = str(v, 512)
  return s.startsWith('/') && !s.startsWith('//') && !/[\x00-\x1f\\]/.test(s) ? s : ''
}

function parse(raw: unknown): Info | null {
  if (!raw || typeof raw !== 'object') return null
  const o = raw as Record<string, any>
  const env = o.env && typeof o.env === 'object' ? o.env : {}
  const commit = o.commit && typeof o.commit === 'object' ? o.commit : {}
  const links = o.links && typeof o.links === 'object' ? o.links : {}
  const host = str(o.host, 253) || location.hostname
  // Unprotected hosts get a reduced toolbar.json (environment kind and status only: no name,
  // commit, pull request or panel links); the toolbar renders what is there.
  const name = str(env.name, 128) || str(env.kind, 32)
  if (!name) return null
  const pr = o.pr && typeof o.pr === 'object' && Number.isFinite(o.pr.number) ? { number: Number(o.pr.number), url: safeURL(o.pr.url) } : null
  return {
    host,
    env: { name, kind: str(env.kind, 32) },
    service: str(o.service, 128),
    branch: str(o.branch, 256),
    commit: { sha: str(commit.sha, 64), message: str(commit.message, 2000) },
    pr,
    status: str(o.status, 32),
    protected: o.protected === true,
    links: { open: safeURL(links.open), logs: safeURL(links.logs), share: safeURL(links.share), pr: safeURL(links.pr) || (pr ? pr.url : '') },
    logout: samePath(o.logout),
  }
}

function storageKey(host: string) {
  return 'berth-toolbar-hidden:' + host
}
function readHidden(host: string): boolean {
  try {
    return window.localStorage.getItem(storageKey(host)) === '1'
  } catch {
    return false
  }
}
function writeHidden(host: string, hidden: boolean) {
  try {
    if (hidden) window.localStorage.setItem(storageKey(host), '1')
    else window.localStorage.removeItem(storageKey(host))
  } catch {
    /* storage blocked: hiding lasts for this page only */
  }
}

// render fills wrap with the toolbar for info. Document listeners end with signal, so a
// re-render (fresh metadata) replaces the toolbar without stacking handlers. busy() is true
// while the visitor uses it (menu open or focus inside): updates wait then.
function render(root: ShadowRoot, wrap: HTMLElement, info: Info, t: Strings, signal: AbortSignal): { busy: () => boolean } {
  const statusKey = info.status || 'unknown'
  const statusLabel = t.status[statusKey] ?? info.status
  const tone = STATUS_TONE[statusKey] ?? 'idle'
  const sha = info.commit.sha.slice(0, 7)
  const envName = info.env.kind === 'production' && info.env.name === 'production' ? t.production : info.env.name

  // Pill
  const pill = el('button', {
    class: 'pill',
    type: 'button',
    'aria-haspopup': 'menu',
    'aria-expanded': 'false',
    'aria-controls': 'bt-menu',
    'aria-label': [t.toolbar, envName, info.branch, sha, statusLabel].filter(Boolean).join(' · '),
  })
  pill.append(mark(), el('span', { class: 'env' }, envName))
  if (info.branch) {
    const b = el('span', { class: 'branch' })
    b.append(icons.branch(), el('span', { class: 'trunc' }, info.branch))
    pill.append(b)
  }
  if (sha) pill.append(el('span', { class: 'sha' }, sha))
  if (statusLabel) {
    pill.append(el('span', { class: 'status', 'data-tone': tone }, el('span', { class: 'dot' }), el('span', { class: 'slabel' }, statusLabel)))
  }
  const chev = icons.chevron()
  chev.classList.add('chev')
  pill.append(chev)

  // Menu
  // The panel holds the commit summary and the menu; the role=menu element holds only menu items
  // and separators (ARIA), and takes the summary as its description.
  const panel = el('div', { class: 'menu', hidden: '' })
  const menu = el('div', { id: 'bt-menu', role: 'menu', 'aria-label': t.toolbar })
  const head = el('div', { class: 'head', id: 'bt-head' })
  const msg = info.commit.message.split('\n')[0] || (info.commit.sha ? t.noMessage : '')
  if (msg) head.append(el('div', { class: 'msg' }, msg))
  const meta = [info.service, info.host].filter(Boolean).join(' · ')
  if (meta) head.append(el('div', { class: 'meta' }, meta))
  menu.setAttribute('aria-describedby', 'bt-head')
  panel.append(head, el('div', { class: 'sep', 'aria-hidden': 'true' }), menu)

  const items: HTMLElement[] = []
  const link = (label: string, href: string, ic: SVGSVGElement, external: boolean) => {
    if (!href) return
    const a = el('a', { role: 'menuitem', class: 'item', href, tabindex: '-1' })
    if (external) {
      a.target = '_blank'
      a.rel = 'noopener noreferrer'
    }
    a.append(ic, el('span', {}, label))
    menu.append(a)
    items.push(a)
  }
  link(t.open, info.links.open, icons.open(), true)
  link(t.logs, info.links.logs, icons.logs(), true)
  link(t.share, info.links.share, icons.share(), true)
  link(t.pr, info.links.pr, icons.pr(), true)
  if (items.length) menu.append(el('div', { class: 'sep', role: 'separator' }))
  const hideBtn = el('button', { role: 'menuitem', class: 'item', type: 'button', tabindex: '-1' })
  hideBtn.append(icons.hide(), el('span', {}, t.hide))
  menu.append(hideBtn)
  items.push(hideBtn)
  if (info.protected && info.logout) {
    // Signing out is a same-origin POST; the GET page (a confirmation) is the fallback.
    const out = el('button', { role: 'menuitem', class: 'item', type: 'button', tabindex: '-1' })
    out.append(icons.logout(), el('span', {}, t.logout))
    out.addEventListener('click', () => {
      setOpen(false)
      fetch(info.logout, { method: 'POST', credentials: 'same-origin' })
        .then((r) => location.assign(r.ok ? r.url : info.logout))
        .catch(() => location.assign(info.logout))
    })
    menu.append(out)
    items.push(out)
  }

  // Restore handle shown while hidden.
  const handle = el('button', { class: 'handle', type: 'button', 'aria-label': t.show, title: t.show, hidden: '' })
  handle.append(mark())

  const bar = el('div', { class: 'bar' }, panel, pill)
  wrap.append(bar, handle)

  let open = false
  const setOpen = (v: boolean, focus: 'first' | 'last' | 'pill' | 'none' = 'none') => {
    open = v
    panel.hidden = !v
    pill.setAttribute('aria-expanded', String(v))
    if (v && focus === 'first') items[0]?.focus()
    if (v && focus === 'last') items[items.length - 1]?.focus()
    if (!v && focus === 'pill') pill.focus()
  }
  const setHidden = (h: boolean, persist: boolean) => {
    bar.hidden = h
    handle.hidden = !h
    if (persist) writeHidden(info.host, h)
  }

  pill.addEventListener('click', () => setOpen(!open, open ? 'none' : 'first'))
  pill.addEventListener('keydown', (e) => {
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      e.preventDefault()
      setOpen(true, e.key === 'ArrowDown' ? 'first' : 'last')
    }
  })
  panel.addEventListener('keydown', (e) => {
    const i = items.indexOf(root.activeElement as HTMLElement)
    const move = (n: number) => {
      e.preventDefault()
      items[(n + items.length) % items.length]?.focus()
    }
    switch (e.key) {
      case 'ArrowDown':
        return move(i + 1)
      case 'ArrowUp':
        return move(i - 1)
      case 'Home':
        return move(0)
      case 'End':
        return move(items.length - 1)
      case 'Escape':
        e.preventDefault()
        return setOpen(false, 'pill')
      case 'Tab':
        return setOpen(false)
    }
  })
  panel.addEventListener('click', (e) => {
    if ((e.target as Element).closest?.('a')) setOpen(false)
  })
  hideBtn.addEventListener('click', () => {
    setOpen(false)
    setHidden(true, true)
    handle.focus()
  })
  handle.addEventListener('click', () => {
    setHidden(false, true)
    pill.focus()
  })
  // Outside clicks close the menu (composedPath sees through the shadow boundary).
  document.addEventListener(
    'pointerdown',
    (e) => {
      if (open && !e.composedPath().includes(root.host)) setOpen(false)
    },
    { capture: true, signal },
  )
  document.addEventListener(
    'keydown',
    (e) => {
      if (open && e.key === 'Escape') setOpen(false, 'pill')
    },
    { signal },
  )

  setHidden(readHidden(info.host), false)
  return { busy: () => open || root.activeElement !== null }
}

// While a deployment moves the status is checked often; otherwise rarely, for the next push.
const IN_FLIGHT = new Set(['queued', 'building', 'starting', 'healthy', 'switching', 'dispatching', 'waiting_runner', 'artifact_ready'])
const POLL_IN_FLIGHT_MS = 5_000
const POLL_STEADY_MS = 30_000

async function load(url: string): Promise<{ raw: string; info: Info } | null> {
  const res = await fetch(url, { credentials: 'same-origin', cache: 'no-store', headers: { Accept: 'application/json' } })
  if (!res.ok) return null
  const raw = await res.text()
  const info = parse(JSON.parse(raw))
  return info ? { raw, info } : null
}

function base(): URL | null {
  const s = document.currentScript as HTMLScriptElement | null
  try {
    const u = new URL(s && s.src ? s.src : '/_berth/toolbar.js', location.href)
    return u.origin === location.origin ? new URL('.', u) : null
  } catch {
    return null
  }
}

async function start(b: URL) {
  if (document.querySelector(HOST_TAG)) return
  const url = new URL('toolbar.json', b).href
  const first = await load(url)
  if (!first || document.querySelector(HOST_TAG)) return
  const host = document.createElement(HOST_TAG)
  // CSSOM writes (not a style attribute), so a CSP without 'unsafe-inline' allows them; inline
  // !important wins over any author rule, including `* { ... !important }`.
  const st = host.style
  for (const [k, v] of [
    ['all', 'initial'],
    ['position', 'fixed'],
    ['left', '0'],
    ['right', '0'],
    ['bottom', '0'],
    ['height', '0'],
    ['display', 'block'],
    ['z-index', '2147483647'],
    ['pointer-events', 'none'],
    ['contain', 'layout style'],
  ]) {
    st.setProperty(k!, v!, 'important')
  }
  const root = host.attachShadow({ mode: 'open' })
  const wrap = el('div', { class: 'bt', hidden: '' })
  const css = el('link', { rel: 'stylesheet', href: new URL('toolbar.css', b).href })
  // Show nothing until the stylesheet is in: an unstyled toolbar would land in the page flow.
  css.addEventListener('load', () => wrap.removeAttribute('hidden'))
  root.append(css, wrap)
  const t = strings(navigator.language)
  let shown = first
  let ctl = new AbortController()
  let view = render(root, wrap, shown.info, t, ctl.signal)
  // On <html>, not <body>: a transform, filter or contain on body would make body the
  // containing block of the fixed host (off screen on a long page), and apps that replace body
  // (Turbo, `body.innerHTML = ...`) would drop it.
  const mount = () => {
    if (!host.isConnected) document.documentElement.append(host)
  }
  mount()
  // Something removed it anyway (a whole-document swap): put it back. Only childList of <html>
  // is watched, and re-adding is a no-op once it is connected, so this cannot loop.
  new MutationObserver(mount).observe(document.documentElement, { childList: true })

  // Follow the deployment on an open page: the edge updates toolbar.json when routes change
  // (a new deployment, its final status). Failures and a lapsed sign-in keep what is shown.
  let timer = 0
  const schedule = () => {
    clearTimeout(timer)
    if (document.visibilityState !== 'visible') return
    timer = window.setTimeout(poll, IN_FLIGHT.has(shown.info.status) ? POLL_IN_FLIGHT_MS : POLL_STEADY_MS)
  }
  const poll = async () => {
    try {
      const next = await load(url)
      if (next && next.raw !== shown.raw && !view.busy()) {
        shown = next
        ctl.abort()
        ctl = new AbortController()
        wrap.replaceChildren()
        view = render(root, wrap, shown.info, t, ctl.signal)
      }
    } catch {
      /* keep the current toolbar */
    }
    schedule()
  }
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible') void poll()
    else clearTimeout(timer)
  })
  schedule()
}

;(() => {
  try {
    const w = window as unknown as { __berthToolbar?: boolean }
    if (w.__berthToolbar || window.top !== window.self) return
    w.__berthToolbar = true
    const b = base()
    if (!b) return
    const go = () => start(b).catch(() => {})
    if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', go, { once: true })
    else go()
  } catch {
    /* never break the page */
  }
})()
