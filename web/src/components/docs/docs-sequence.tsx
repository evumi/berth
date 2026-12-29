import * as React from 'react'
import { parseSequence } from '@/lib/sequence'
import { DiagramFrame } from './docs-diagrams'

const WIDTH = 760
const EDGE = 78 // center of the first and last actor
const HEAD = 34
const FIRST = 84
const ROW = 48

/** Who asks whom, in order: numbered arrows between the lifelines of the actors. */
export function SequenceDiagram({ source }: { source: string }) {
  const id = React.useId()
  const s = React.useMemo(() => parseSequence(source), [source])
  const gap = (WIDTH - 2 * EDGE) / Math.max(s.actors.length - 1, 1)
  const x = (actor: number) => EDGE + actor * gap
  const y = (row: number) => FIRST + row * ROW
  const height = y(s.rows.length) - 12
  const label = `${s.title}. ${s.rows
    .map((r) => (r.kind === 'note' ? r.text : `${r.number}. ${s.actors[r.from]}${r.from === r.to ? '' : ` → ${s.actors[r.to]}`}: ${r.text}`))
    .join('. ')}`
  const halo = { stroke: 'var(--bg)', strokeWidth: 6, paintOrder: 'stroke', strokeLinejoin: 'round' } as const

  return (
    <DiagramFrame testId="doc-diagram-sequence" title={s.title}>
      {/* Scrolls on a phone: shrunk to its width, the text could not be read. */}
      <div className="overflow-x-auto max-sm:pt-9" tabIndex={0} role="group" aria-label={s.title}>
        <svg viewBox={`0 0 ${WIDTH} ${height}`} role="img" aria-label={label} className="mx-auto block h-auto w-full min-w-[600px] select-none" fontFamily="var(--font-sans)">
          <defs>
            <marker id={id} viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto">
              <path d="M 0 1 L 9 5 L 0 9 z" fill="var(--text-description)" />
            </marker>
          </defs>
          {s.actors.map((name, i) => (
            <g key={name}>
              <line x1={x(i)} y1={HEAD + 6} x2={x(i)} y2={height - 4} stroke="var(--border)" strokeDasharray="4 4" />
              <rect x={x(i) - 70} y={6} width={140} height={HEAD} rx={8} fill="var(--surface)" stroke="var(--border)" />
              <text x={x(i)} y={27.5} textAnchor="middle" fontSize={13} fontWeight={500} fill="var(--text-title)">
                {name}
              </text>
            </g>
          ))}
          {s.rows.map((r, i) => {
            if (r.kind === 'note') {
              return (
                <g key={i}>
                  <rect x={EDGE - 40} y={y(i) - 22} width={WIDTH - 2 * EDGE + 80} height={32} rx={8} fill="var(--surface)" stroke="var(--border-light)" />
                  <text x={WIDTH / 2} y={y(i) - 1.5} textAnchor="middle" fontSize={12.5} fill="var(--text-subtitle)">
                    {r.text}
                  </text>
                </g>
              )
            }
            const from = x(r.from)
            const dir = Math.sign(r.to - r.from)
            const line = { fill: 'none', stroke: 'var(--text-description)', strokeWidth: 1.3, strokeDasharray: r.dashed ? '5 4' : undefined, markerEnd: `url(#${id})` }
            return (
              <g key={i}>
                {dir === 0 ? (
                  <>
                    <path d={`M ${from} ${y(i) - 10} h 34 v 20 h -22`} {...line} />
                    <text x={from + 44} y={y(i) + 4} fontSize={12.5} fill="var(--text-body)" {...halo}>
                      {r.text}
                    </text>
                  </>
                ) : (
                  <>
                    <line x1={from + dir * 11} y1={y(i)} x2={x(r.to) - dir * 2} y2={y(i)} {...line} />
                    <text x={(from + x(r.to)) / 2} y={y(i) - 9} textAnchor="middle" fontSize={12.5} fill="var(--text-body)" {...halo}>
                      {r.text}
                    </text>
                  </>
                )}
                <circle cx={from} cy={dir === 0 ? y(i) - 10 : y(i)} r={10} fill="var(--primary)" />
                <text x={from} y={(dir === 0 ? y(i) - 10 : y(i)) + 4} textAnchor="middle" fontSize={11} fontWeight={500} fill="var(--bg)">
                  {r.number}
                </text>
              </g>
            )
          })}
        </svg>
      </div>
    </DiagramFrame>
  )
}
