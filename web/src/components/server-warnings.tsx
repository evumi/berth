import * as React from 'react'
import { onServerWarnings } from '@/lib/api'
import { quotaWarningText, useT } from '@/i18n'
import { toast } from './ui/feedback'

/** Shows quota advisories from successful requests (e.g. over a hardware-derived budget). */
export function ServerWarnings() {
  const t = useT()
  React.useEffect(() => onServerWarnings((list) => list.forEach((m) => toast(quotaWarningText(t, m) ?? m, 'warn'))), [t])
  return null
}
