import type { NotificationSettings } from './types'

/** PUT /notifications replaces the whole list; this says the list changed since it was shown. */
export class StaleSettingsError extends Error {
  constructor() {
    super('notification settings changed since they were loaded')
    this.name = 'StaleSettingsError'
  }
}

const shape = (s: NotificationSettings) =>
  JSON.stringify([
    s.language,
    s.items.map((c) => [c.id, c.kind, c.target ?? '', c.secret_last4 ?? '', [...c.events].sort(), c.updated_at]),
  ])

/** Same language and the same channels (ids, targets, secrets' last4, events, last change). */
export function sameNotifySettings(a: NotificationSettings, b: NotificationSettings): boolean {
  return shape(a) === shape(b)
}
