import { fmtDateTime, useLang, useT } from '@/i18n'
import { Field, NativeSelect } from '../ui/input'

export function SiteExpiry({
  id,
  value,
  onChange,
  disabled,
}: {
  id: string
  value: string | null
  onChange: (expiresAt: string | null) => void
  disabled?: boolean
}) {
  const t = useT()
  const w = t.staticSite.workbench
  const lang = useLang()
  return (
    <Field label={w.ttl} hint={w.expireHint} htmlFor={id}>
      <NativeSelect
        id={id}
        disabled={disabled}
        value={value || ''}
        onChange={(e) => {
          const hours = Number(e.target.value)
          onChange(hours ? new Date(Date.now() + hours * 3600000).toISOString() : null)
        }}
      >
        {value && <option value={value}>{fmtDateTime(lang, value)}</option>}
        <option value="">{w.forever}</option>
        {[1, 24, 168, 720, 8760].map((h) => (
          <option key={h} value={h}>
            {t.protection.ttlOption(h)}
          </option>
        ))}
      </NativeSelect>
    </Field>
  )
}
