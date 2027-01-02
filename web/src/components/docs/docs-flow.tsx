import * as React from 'react'
import { ArrowDown, ArrowRight, CircleCheck, CircleDot, CornerDownRight } from 'lucide-react'
import { parseFlow } from '@/lib/flowchart'
import { DiagramFrame } from './docs-diagrams'

/** The stages something goes through, top to bottom, with the ways out beside each stage. */
export function FlowDiagram({ source }: { source: string }) {
  const flow = React.useMemo(() => parseFlow(source), [source])
  const exits = flow.steps.some((s) => s.exits.length > 0)
  // Without ways out, one centred column; with them, the stages keep the left one.
  const grid = exits ? 'grid sm:grid-cols-2 sm:gap-x-4' : 'mx-auto grid w-full max-w-[420px]'
  const end = (text: string, Icon: typeof CircleDot) => (
    <div className="flex items-center justify-center gap-2 rounded-full bg-fill px-4 py-2 text-center text-sm font-medium text-title">
      <Icon className="size-4 shrink-0 text-description" aria-hidden />
      <span className="min-w-0">{text}</span>
    </div>
  )
  const down = (
    <div className={grid} aria-hidden>
      <ArrowDown className="mx-auto my-1 size-4 text-description" />
    </div>
  )

  return (
    <DiagramFrame testId="doc-diagram-flow" title={flow.title}>
      <div className="max-sm:pt-9 sm:py-1">
        <div className={grid}>{end(flow.start, CircleDot)}</div>
        <ol aria-label={flow.title} className="m-0 list-none p-0">
          {flow.steps.map((step, i) => (
            <li key={i} className="m-0 p-0">
              {down}
              <div className={`${grid} items-center gap-y-2`}>
                <div className="flex min-w-0 items-start gap-3 rounded-lg border border-border bg-surface px-3 py-2.5">
                  <span className="mt-px flex size-5 shrink-0 items-center justify-center rounded-full bg-primary text-[11px] font-medium tabular-nums text-bg" aria-hidden>
                    {i + 1}
                  </span>
                  <span className="min-w-0">
                    <span className="block text-sm font-medium text-title">{step.text}</span>
                    {step.detail && <span className="mt-0.5 block font-desc text-xs text-description">{step.detail}</span>}
                  </span>
                </div>
                {step.exits.length > 0 && (
                  <ul className="m-0 flex min-w-0 list-none flex-col gap-1.5 p-0 max-sm:pl-3">
                    {step.exits.map((exit, n) => (
                      <li key={n} className="m-0 flex items-center gap-2 p-0">
                        <CornerDownRight className="size-3.5 shrink-0 text-description sm:hidden" aria-hidden />
                        <ArrowRight className="size-3.5 shrink-0 text-description max-sm:hidden" aria-hidden />
                        <span className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 text-xs">
                          <span className="text-subtitle">{exit.when}</span>
                          <span className="sr-only">: </span>
                          <span className="rounded-md border border-border-light bg-fill-weak px-1.5 py-0.5 font-medium text-title">{exit.then}</span>
                        </span>
                      </li>
                    ))}
                  </ul>
                )}
              </div>
            </li>
          ))}
        </ol>
        {down}
        <div className={grid}>{end(flow.end, CircleCheck)}</div>
        {flow.note && <p className="mb-0 mt-4 border-t border-border-light pt-3 text-center font-desc text-xs text-description">{flow.note}</p>}
      </div>
    </DiagramFrame>
  )
}
