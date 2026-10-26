import { Plus, X } from 'lucide-react'
import { useT } from '@/i18n'
import { Button } from './ui/button'
import { Input } from './ui/input'
import { argvPreview, type ArgvPart } from '@/lib/command'

/** One input per argument; never splits on spaces. */
export function CommandEditor({
  id,
  value,
  onChange,
  disabled,
}: {
  id: string
  value: string[]
  onChange: (v: string[]) => void
  disabled?: boolean
}) {
  const t = useT()
  return (
    <div className="flex flex-col gap-2" id={id} role="group" aria-label={t.wizard.command}>
      {value.map((arg, i) => (
        <div key={i} className="flex items-center gap-2">
          <Input
            disabled={disabled}
            value={arg}
            spellCheck={false}
            placeholder={i === 0 ? 'npm' : ''}
            aria-label={t.wizard.commandArg(i + 1)}
            onChange={(e) => onChange(value.map((x, j) => (j === i ? e.target.value : x)))}
            inputSize="md"
            className="font-mono text-sm"
          />
          <Button
            type="button"
            size="icon-sm"
            variant="ghost"
            disabled={disabled}
            aria-label={t.wizard.commandRemoveArg(i + 1)}
            onClick={() => onChange(value.filter((_, j) => j !== i))}
          >
            <X />
          </Button>
        </div>
      ))}
      <div>
        <Button type="button" size="sm" variant="secondary" disabled={disabled} onClick={() => onChange([...value, ''])}>
          <Plus />
          {t.wizard.commandAddArg}
        </Button>
      </div>
      <ArgvPreview args={value} label={t.wizard.commandPreview} />
    </div>
  )
}

const PART_COLOR: Record<ArgvPart['kind'], string | undefined> = {
  program: 'var(--hl-function)',
  flag: 'var(--hl-variable)',
  quoted: 'var(--hl-string)',
  arg: 'var(--hl-fg)',
  space: undefined,
}

/** The argv as one shell line, so a reader sees where each argument starts and ends. */
function ArgvPreview({ args, label }: { args: string[]; label: string }) {
  const parts = argvPreview(args)
  if (parts.length === 0) return null
  return (
    <div className="flex min-w-0 flex-col gap-1" data-testid="argv-preview">
      <span className="font-desc text-xs text-description">{label}</span>
      <code className="block min-w-0 overflow-x-auto whitespace-pre rounded-md border border-border-light bg-[var(--hl-bg)] px-3 py-2 font-mono text-[13px] leading-5 scrollbar-thin">
        <span className="select-none text-helper">$ </span>
        {parts.map((p, i) => (
          <span key={i} style={{ color: PART_COLOR[p.kind] }}>
            {p.text}
          </span>
        ))}
      </code>
    </div>
  )
}
