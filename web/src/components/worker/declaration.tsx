import * as React from 'react'
import type { LanguageDeclaration, LanguageDefinition } from '@/lib/worker-language/protocol'
import { CodeBlock } from '../code-block'
import { Button } from '../ui/button'
import { Dialog, DialogContent } from '../ui/dialog'
import { useWorkerText } from './text'

export function WorkerDeclaration({ value, onClose }: { value?: { target: LanguageDefinition; declaration: LanguageDeclaration }; onClose: () => void }) {
  const w = useWorkerText()
  return <Dialog open={!!value} onOpenChange={(open) => { if (!open) onClose() }}><DialogContent className="sm:max-w-[900px]" title={<span className="font-mono text-sm">{value?.declaration.path.replace(/^\/node_modules\//, '')}</span>} description={w.sdkReadOnly} footer={<Button size="sm" onClick={onClose}>{w.backToSource}</Button>}>{value && <DeclarationCode value={value} />}</DialogContent></Dialog>
}

function DeclarationCode({ value }: { value: { target: LanguageDefinition; declaration: LanguageDeclaration } }) {
  const host = React.useRef<HTMLDivElement>(null)
  const w = useWorkerText()
  const line = value.declaration.content.slice(0, value.target.from).split('\n').length
  React.useEffect(() => {
    const pre = host.current?.querySelector('pre')
    if (pre) pre.scrollTop = Math.max(0, line - 4) * Number.parseFloat(getComputedStyle(pre).lineHeight)
  }, [line])
  return <div ref={host} data-testid="worker-sdk-definition"><p className="mb-2 text-xs text-helper">{w.readOnly} · {w.line} {line}</p><CodeBlock code={value.declaration.content} language="typescript" copy={false} preClassName="max-h-[52vh] overflow-y-auto" /></div>
}
