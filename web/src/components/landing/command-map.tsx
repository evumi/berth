import * as React from 'react'
import { Input } from '@/components/ui/input'
import { cn } from '@/lib/utils'
import { useLandingText } from '@/i18n/landing'
import {
  cellTone, cmdFinal, cmdReducer, cmdTimeline, currentCell, filterCells, mapCells, mapColumns, mcpToolLabel, parseCommands,
  type CommandsData,
} from './logic'
import { prefersReducedMotion, useScript } from './hooks'
import { CopyBtn, Section, SectionTitle, linkCls } from './parts'

export type CommandsState = { status: 'loading' } | { status: 'empty' } | { status: 'ready'; data: CommandsData }

/** The generated command list (/docs/commands.json); `empty` when it is missing or malformed. */
export function useCommandsData(): CommandsState {
  const [state, setState] = React.useState<CommandsState>({ status: 'loading' })
  React.useEffect(() => {
    const ctl = new AbortController()
    fetch('/docs/commands.json', { signal: ctl.signal, headers: { Accept: 'application/json' } })
      .then((res) => (res.ok ? res.json() : null))
      .then((raw) => {
        const data = parseCommands(raw)
        setState(data ? { status: 'ready', data } : { status: 'empty' })
      })
      .catch((e: unknown) => {
        if (!(e instanceof DOMException && e.name === 'AbortError')) setState({ status: 'empty' })
      })
    return () => ctl.abort()
  }, [])
  return state
}

const SKELETON_ROWS = [6, 24, 6, 6, 7, 6, 11, 11, 6, 17]

export function CommandMap({ state }: { state: CommandsState }) {
  const t = useLandingText()
  const [s, dispatch] = React.useReducer(cmdReducer, undefined, cmdFinal)
  const { play, stop } = useScript(dispatch)
  const ready = state.status === 'ready' ? state.data : null
  const entered = React.useRef(false)
  const played = React.useRef(false)
  const typed = React.useRef(false)

  const cells = React.useMemo(() => (ready ? mapCells(ready) : []), [ready])
  const cols = ready ? mapColumns(ready) : 0
  const matches = filterCells(cells, s.cq)
  const matched = new Set(matches.map((c) => c.cmd.name))
  const cur = currentCell(cells, s.sel, s.cq)

  const replay = React.useCallback(() => {
    played.current = true
    if (!prefersReducedMotion()) play(cmdTimeline(), { gap: 3000 })
  }, [play])
  // The demo starts when the section is in view and the list has arrived, whichever is last.
  React.useEffect(() => {
    if (ready && entered.current && !played.current) replay()
  }, [ready, replay])

  // Pointing at a cell or a result pauses the demo; it resumes after a quiet while. Typing a
  // query stops it for good: the visitor is using the search.
  const pause = () => {
    if (!prefersReducedMotion() && !typed.current) play([], { gap: 8000, next: replay })
  }
  const hover = (name: string) => {
    stop()
    if (s.sel !== name) dispatch({ patch: { sel: name } })
    pause()
  }
  const pickResult = (name: string) => {
    stop()
    if (s.sel !== name) dispatch({ pick: name })
    pause()
  }

  return (
    <Section
      id="commands"
      onEnter={() => {
        entered.current = true
        if (ready && !played.current) replay()
      }}
    >
      <div className="mb-6 flex flex-wrap items-end justify-between gap-x-8 gap-y-4">
        <SectionTitle>{ready ? t.cmdTitle(ready.total) : t.cmdTitleBare}</SectionTitle>
      </div>

      <div className="border-t border-border pt-2">
        {state.status === 'empty' && (
          <div className="flex flex-col items-start gap-4 py-10">
            <p className="m-0 font-desc text-lg leading-[26px] text-description">{t.cmdEmpty}</p>
            <div className="flex items-center gap-3 rounded-sm border border-input bg-surface py-1.5 pl-4 pr-1.5">
              <code className="font-mono text-base text-title">make docs-data</code>
              <CopyBtn text="make docs-data" />
            </div>
          </div>
        )}

        {state.status === 'loading' && (
          <div role="status" aria-busy="true" aria-label={t.cmdLoading} className="flex flex-wrap items-start gap-x-14 gap-y-8 pt-3">
            <div className="min-w-0 flex-[6_1_520px] overflow-x-auto overflow-y-hidden">
              <div className="mb-5 h-16 border-b border-border-light" />
              <div className="flex w-max flex-col gap-1">
                {SKELETON_ROWS.map((n, i) => (
                  <div key={i} className="flex h-3.5 items-center gap-[3px]">
                    <span className="ld-skel mr-[69px] h-2.5 w-10 rounded-[2px]" />
                    {Array.from({ length: n }, (_, j) => <span key={j} className="ld-skel size-2.5 rounded-[2px]" />)}
                  </div>
                ))}
              </div>
            </div>
            <div className="min-w-0 flex-[5_1_340px]">
              <div className="min-h-[148px] border-b border-border-light py-5" />
              <div className="flex flex-col gap-2 pt-4">
                {Array.from({ length: 5 }, (_, i) => <span key={i} className="ld-skel block h-8 rounded-sm" />)}
              </div>
            </div>
          </div>
        )}

        {ready && (
          <div className="flex flex-wrap items-start gap-x-14 gap-y-8">
            <div className="min-w-0 flex-[6_1_520px]">
              <label className="mb-5 flex min-h-16 items-center gap-3 border-b border-border-light">
                <span className="flex-none font-mono text-lg text-description">$ berth_search</span>
                <Input
                  className="h-11 min-w-0 flex-1 border-0 bg-transparent px-2 font-mono text-[20px] shadow-none"
                  aria-label={t.cmdSearchAria}
                  value={s.cq}
                  onChange={(e) => {
                    stop()
                    typed.current = true
                    dispatch({ patch: { cq: e.target.value, sel: '' } })
                  }}
                  spellCheck={false}
                  autoComplete="off"
                />
                <span className="flex-none font-desc text-description">{s.cq.trim() ? t.countMatch(matches.length) : t.countAll(ready.total)}</span>
              </label>
              {/* overflow-x alone turns overflow-y into auto, and a 1px-tall overflow then shows a scrollbar. */}
              <div className="overflow-x-auto overflow-y-hidden py-px">
                <div aria-hidden className="ld-map" style={{ '--ld-cols': cols } as React.CSSProperties}>
                  {ready.groups.map((g, i) => (
                    <span key={g.name + i} className="whitespace-nowrap font-mono text-xs leading-[14px] text-description" style={{ gridRow: i + 1, gridColumn: 1 }}>{g.name}</span>
                  ))}
                  {cells.map((c) => (
                    <span
                      key={c.cmd.name}
                      className="ld-cell"
                      data-tone={cellTone(c, matched.has(c.cmd.name), c.cmd.name === cur?.cmd.name)}
                      style={{ gridRow: c.row, gridColumn: c.col }}
                      onMouseEnter={() => hover(c.cmd.name)}
                      onClick={() => hover(c.cmd.name)}
                    />
                  ))}
                </div>
              </div>
              <div className="mt-5 flex flex-wrap gap-x-5 gap-y-1.5 font-desc text-description">
                <span className="inline-flex items-center gap-2"><span className="ld-swatch-read size-2.5 rounded-[2px]" aria-hidden />{t.legendRead}</span>
                <span className="inline-flex items-center gap-2"><span className="ld-swatch-write size-2.5 rounded-[2px]" aria-hidden />{t.legendWrite}</span>
                <span className="inline-flex items-center gap-2"><span className="size-2.5 rounded-[2px] bg-accent" aria-hidden />{t.legendCurrent}</span>
              </div>
            </div>

            <div className="min-w-0 flex-[5_1_340px]">
              <div className="min-h-[148px] border-b border-border-light py-5">
                {cur && (
                  <div key={s.flip ? 'a' : 'b'} className="animate-reveal">
                    <div className="mb-3.5 font-mono text-2xl leading-7 text-title [overflow-wrap:anywhere]">berth {cur.cmd.name}</div>
                    <div className="flex flex-wrap gap-x-6 gap-y-2 text-subtitle">
                      <span className="inline-flex items-center gap-2">
                        <span className={cn('size-2.5 rounded-[2px]', cur.cmd.readOnly ? 'ld-swatch-read' : 'ld-swatch-write')} aria-hidden />
                        {cur.cmd.readOnly ? t.kindRead : t.kindWrite}
                      </span>
                      <span>{t.scopeLabel} <span className="font-mono text-sm text-title">{cur.cmd.scope}</span></span>
                      <span>{t.mcpLabel} <span className="font-mono text-sm text-title">{mcpToolLabel(cur.cmd.mcpTool, t.mcpNone)}</span></span>
                    </div>
                    <a href={`/docs/commands/${cur.cmd.slug}`} className={cn(linkCls, 'mt-1.5 inline-flex min-h-11 items-center')}>{t.cmdDocs}</a>
                  </div>
                )}
                {matches.length === 0 && <p className="m-0 font-desc text-description">{t.noMatch}</p>}
              </div>
              <div className="min-h-[308px] pt-2">
                {matches.slice(0, 7).map((c) => (
                  <button
                    key={c.cmd.name}
                    type="button"
                    onClick={() => pickResult(c.cmd.name)}
                    aria-pressed={c.cmd.name === cur?.cmd.name}
                    className={cn('flex min-h-11 w-full items-center justify-between gap-3 rounded-sm px-3 text-left text-title transition-colors duration-100 hover:bg-fill-weak', c.cmd.name === cur?.cmd.name && 'bg-fill')}
                  >
                    <span className="font-mono text-sm">{c.cmd.name}</span>
                    <span className="font-mono text-xs text-description">{c.cmd.scope}</span>
                  </button>
                ))}
              </div>
            </div>
          </div>
        )}
      </div>
    </Section>
  )
}
