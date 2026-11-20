import * as React from 'react'
import { cn } from '@/lib/utils'
import { useLandingText } from '@/i18n/landing'
import { GATE_CALLS, gateOutcome, gatesFinal, gatesReducer, gatesTimeline, mcpClients, type McpClient } from './logic'
import { prefersReducedMotion, usePageOrigin, useScript } from './hooks'
import { CopyBtn, Section, SectionTitle, Seg, linkCls } from './parts'

const gateMark = 'absolute top-[13px] h-[18px] w-px bg-description'

export function McpGates() {
  const t = useLandingText()
  const { origin } = usePageOrigin()
  const [s, dispatch] = React.useReducer(gatesReducer, undefined, () => gatesFinal())
  const { play } = useScript(dispatch)
  const [readOnly, setReadOnly] = React.useState(false)
  const [client, setClient] = React.useState<McpClient['id']>('cc')
  const replay = React.useCallback(() => {
    if (!prefersReducedMotion()) play(gatesTimeline(), { gap: 4000 })
  }, [play])

  const clients = mcpClients(`${origin}/mcp`)
  const current = clients.find((c) => c.id === client) ?? clients[0]!

  return (
    <Section id="mcp" onEnter={replay}>
      <SectionTitle className="mb-2">{t.mcpTitle}</SectionTitle>
      <div>
        <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 pb-3">
          <p className="m-0 font-desc text-lg leading-[26px] text-description">{t.mcpLead}</p>
          <span className="inline-flex items-center gap-1">
            <button
              type="button"
              role="switch"
              aria-checked={readOnly}
              onClick={() => setReadOnly((v) => !v)}
              className="inline-flex min-h-11 items-center gap-2.5 rounded-full px-2 text-title"
            >
              {t.readOnly}
              <span className={cn('inline-block h-5 w-9 box-border rounded-full p-0.5 transition-colors duration-200', readOnly ? 'bg-primary' : 'bg-border')} aria-hidden>
                <span className={cn('block size-4 rounded-full shadow-xs transition-transform duration-200', readOnly ? 'translate-x-4 bg-on-primary' : 'bg-surface-strong')} />
              </span>
            </button>
          </span>
        </div>

        <div className="overflow-x-auto overflow-y-hidden">
          <div className="min-w-[680px]">
            <div className="ld-gate-grid min-h-[68px] border-t border-border font-desc text-description">
              <span>{t.colCall}</span>
              <span className="block px-2">
                <span className="relative block h-10">
                  <GateLabel at="25%" name={t.gateRole} value="member" mono />
                  <GateLabel at="50%" name={t.gateScopes} value={t.scopesValue} />
                  <GateLabel at="75%" name={t.gateOrg} value="acme" mono />
                  <span className="absolute right-0 top-2.5 font-mono text-xs">API</span>
                </span>
              </span>
              <span>{t.colResult}</span>
            </div>
            <div className="min-h-[294px]">
              {GATE_CALLS.slice(0, s.shown).map((row, i) => {
                const out = gateOutcome(row, readOnly)
                const cut = out.kind === 'skipped' && out.verdict === 'readOnly'
                const pos = cut ? 0 : (s.pos[i] ?? 0)
                const done = cut || !!s.done[i]
                const kind = out.kind === 'skipped' ? 'skipped' : done ? out.kind : 'moving'
                return (
                  <div key={row.cmd} className="ld-gate-grid animate-reveal min-h-12 border-t border-border-light">
                    <span className={cn('ld-lit font-mono text-sm text-title [overflow-wrap:anywhere]', cut && 'opacity-50')}>{row.cmd}</span>
                    <span aria-hidden className="block overflow-hidden px-2">
                      <span className="ld-track">
                        <span className="absolute inset-x-0 top-[22px] h-px bg-border" />
                        <span className={cn(gateMark, 'left-1/4')} />
                        <span className={cn(gateMark, 'left-1/2')} />
                        <span className={cn(gateMark, 'left-3/4')} />
                        <span className="absolute -right-[3px] top-[19px] size-1.5 rounded-[1px] bg-description" />
                        <span className="ld-glide" style={{ transform: `translateX(${pos * 25}%)` }}>
                          <span className="ld-gdot" data-kind={kind} />
                        </span>
                      </span>
                    </span>
                    <span className={cn('ld-lit', out.kind === 'pass' && !cut ? 'font-medium text-title' : 'text-subtitle')}>{done ? t.verdict[out.verdict] : ''}</span>
                  </div>
                )
              })}
            </div>
          </div>
        </div>
        <div className="mt-3 flex flex-wrap gap-x-5 gap-y-1.5 border-t border-border-light pt-3 font-desc text-description">
          <span className="inline-flex items-center gap-2"><span className="size-2 rounded-full bg-success" aria-hidden />{t.legendReach}</span>
          <span className="inline-flex items-center gap-2"><span className="box-border size-2.5 rounded-[2px] border-2 border-danger" aria-hidden />{t.legendStop}</span>
          <span className="inline-flex items-center gap-2"><span className="h-0.5 w-2 bg-disabled" aria-hidden />{t.legendNone}</span>
        </div>
      </div>

      <div className="mt-10 flex flex-wrap items-center gap-x-6 gap-y-3 border-y border-y-border-light border-t-border py-3.5">
        <Seg<McpClient['id']>
          aria-label={t.clientsAria}
          className="max-w-full overflow-x-auto scrollbar-none"
          value={client}
          onChange={(id) => {
            if (id === client) return
            setClient(id)
            replay()
          }}
          options={clients.map((c) => ({ value: c.id, label: c.label }))}
        />
        <div className="flex min-h-[60px] min-w-0 flex-[1_1_360px] flex-col justify-center">
          <div key={current.id} className="animate-reveal">
            <span className="block font-mono text-xs text-description">{current.file ?? t.terminal}</span>
            <span className="block whitespace-pre-wrap font-mono text-sm leading-[22px] text-title [overflow-wrap:anywhere]">{current.code}</span>
          </div>
        </div>
        <CopyBtn text={current.code} className="shrink-0" />
        <a href="/docs/mcp/connect" className={cn(linkCls, 'inline-flex min-h-11 items-center')}>{t.mcpGuide}</a>
      </div>
    </Section>
  )
}

function GateLabel({ at, name, value, mono }: { at: string; name: string; value: string; mono?: boolean }) {
  return (
    <span className="absolute -translate-x-1/2 whitespace-nowrap text-center" style={{ left: at }}>
      {name}
      <br />
      <span className={cn('text-xs text-title', mono && 'font-mono')}>{value}</span>
    </span>
  )
}
