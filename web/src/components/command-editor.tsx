import { Plus, X } from 'lucide-react'
import { useT } from '@/i18n'
import { Button } from './ui/button'
import { Input } from './ui/input'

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
    </div>
  )
}
