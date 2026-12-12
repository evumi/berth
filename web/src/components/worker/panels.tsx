import * as React from 'react'
import { cn } from '@/lib/utils'
import { clamp, constrainPanels, PANEL_STORAGE_KEY, panelDefaults, readPanelSizes, type PanelSizes } from './panel-sizes'

const useBrowserLayoutEffect = typeof window === 'undefined' ? React.useEffect : React.useLayoutEffect

export function useWorkerPanels(storageKey = PANEL_STORAGE_KEY) {
  const container = React.useRef<HTMLDivElement>(null)
  const [preferred, setPreferred] = React.useState<PanelSizes>(panelDefaults)
  const latest = React.useRef(preferred)
  const [bounds, setBounds] = React.useState({ width: 0, height: 0 })
  const sizes = constrainPanels(preferred, bounds.width, bounds.height)
  useBrowserLayoutEffect(() => {
    try {
      latest.current = readPanelSizes(localStorage.getItem(storageKey))
      setPreferred(latest.current)
    } catch { /* Storage may be disabled. */ }
  }, [storageKey])
  useBrowserLayoutEffect(() => {
    const node = container.current
    if (!node) return
    const measure = () => setBounds({ width: node.clientWidth, height: node.clientHeight })
    measure()
    const observer = new ResizeObserver(measure)
    observer.observe(node)
    return () => observer.disconnect()
  }, [sizes.narrow])
  const update = React.useCallback((key: keyof PanelSizes, value: number) => {
    latest.current = { ...latest.current, [key]: value }
    setPreferred(latest.current)
  }, [])
  const commit = React.useCallback(() => {
    try { localStorage.setItem(storageKey, JSON.stringify({ version: 1, ...latest.current })) } catch { /* Keep the in-memory preference. */ }
  }, [storageKey])
  return { container, bounds, sizes, update, commit }
}

type SeparatorProps = { label: string; horizontal?: boolean; reverse?: boolean; value: number; min: number; max: number; defaultValue: number; onChange: (value: number) => void; onCommit: () => void }
export function PanelSeparator({ label, horizontal = false, reverse = false, value, min, max, defaultValue, onChange, onCommit }: SeparatorProps) {
  const [dragging, setDragging] = React.useState(false)
  const drag = React.useRef<{ id: number; origin: number; value: number; node: HTMLDivElement; restore: () => void } | null>(null)
  const latest = React.useRef({ min, max, onChange, onCommit })
  latest.current = { min, max, onChange, onCommit }
  const finish = React.useCallback(() => {
    const current = drag.current
    if (!current) return
    drag.current = null
    latest.current.onCommit()
    current.restore()
    if (current.node.hasPointerCapture(current.id)) current.node.releasePointerCapture(current.id)
    setDragging(false)
  }, [])
  React.useEffect(() => {
    window.addEventListener('blur', finish)
    return () => { window.removeEventListener('blur', finish); finish() }
  }, [finish])
  const save = (next: number) => { onChange(next); onCommit() }
  const change = (next: number) => save(clamp(next, min, max))
  return <div role="separator" tabIndex={0} aria-label={label} title={label} aria-orientation={horizontal ? 'horizontal' : 'vertical'} aria-valuemin={min} aria-valuemax={max} aria-valuenow={value}
    className={cn('group relative z-10 shrink-0 touch-none select-none outline-none', horizontal ? 'h-[7px] cursor-row-resize' : 'w-[7px] cursor-col-resize')}
    onDoubleClick={() => save(defaultValue)}
    onKeyDown={(event) => {
      const direction: Record<string, number> = horizontal ? { ArrowUp: -1, ArrowDown: 1 } : { ArrowLeft: -1, ArrowRight: 1 }
      const delta = direction[event.key]
      if (delta !== undefined) { event.preventDefault(); change(value + delta * (reverse ? -1 : 1) * (event.shiftKey ? 40 : 10)) }
      else if (event.key === 'Home' || event.key === 'End') { event.preventDefault(); change(event.key === 'Home' ? min : max) }
      else if (event.key === 'Enter') { event.preventDefault(); save(defaultValue) }
      else if (event.key === 'Escape') finish()
    }}
    onPointerDown={(event) => {
      if (event.button !== 0 || drag.current) return
      event.preventDefault()
      const node = event.currentTarget
      node.focus()
      node.setPointerCapture(event.pointerId)
      const body = node.ownerDocument.body
      const selection = body.style.userSelect, cursor = body.style.cursor
      body.style.userSelect = 'none'; body.style.cursor = horizontal ? 'row-resize' : 'col-resize'
      drag.current = { id: event.pointerId, origin: horizontal ? event.clientY : event.clientX, value, node, restore: () => { body.style.userSelect = selection; body.style.cursor = cursor } }
      setDragging(true)
    }}
    onPointerMove={(event) => {
      const current = drag.current
      if (!current || current.id !== event.pointerId) return
      const delta = (horizontal ? event.clientY : event.clientX) - current.origin
      const next = current.value + delta * (reverse ? -1 : 1)
      latest.current.onChange(clamp(next, latest.current.min, latest.current.max))
    }}
    onPointerUp={finish} onPointerCancel={finish} onLostPointerCapture={finish}>
    <span className={cn('pointer-events-none absolute bg-border-light group-hover:bg-info group-focus-visible:bg-info', horizontal ? 'inset-x-0 top-[3px] h-px group-hover:h-[3px] group-focus-visible:h-[3px]' : 'inset-y-0 left-[3px] w-px group-hover:w-[3px] group-focus-visible:w-[3px]', dragging && 'bg-info')} />
  </div>
}
