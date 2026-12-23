import { errorText, type useT } from '@/i18n'
import { toast } from './ui/feedback'

export function toastError(t: ReturnType<typeof useT>, e: unknown) {
  toast(errorText(t, e), 'danger')
}
