import type { List } from './types'

type Item = { id: string; created_at: string }

/** Newest first, like the API's cursor (time, then id): negative when `a` is older than `b`. */
function order(a: Item, b: Item): number {
  const d = Date.parse(a.created_at) - Date.parse(b.created_at)
  return d !== 0 ? d : a.id < b.id ? -1 : a.id > b.id ? 1 : 0
}

/**
 * Folds a re-read first page into the pages already loaded, so polling never refetches every
 * page. Everything at or after the fresh page's last item was re-read: an older copy missing from
 * it has left the filter (or the list) and is dropped. Older items keep their loaded copy, and the
 * last loaded page's cursor stays the way to load more.
 */
export function foldHead<T extends Item>(loaded: List<T>[], head: List<T>): List<T>[] {
  const last = head.items.at(-1)
  // One page loaded, or the fresh page reaches the end of the list: it is the whole list.
  if (loaded.length <= 1 || !head.next || !last) return [head]
  const fresh = new Set(head.items.map((d) => d.id))
  const tail = loaded.flatMap((p) => p.items).filter((d) => !fresh.has(d.id) && order(d, last) < 0)
  const next = loaded.at(-1)!.next
  if (tail.length === 0) return [{ ...head, next: next ? head.next : '' }]
  return [head, { items: tail, next }]
}
