/** True on macOS and iOS, where the command key is ⌘; everywhere else it is Ctrl. */
export function isApple(platform?: string): boolean {
  const p =
    platform ??
    (typeof navigator === 'undefined'
      ? ''
      : ((navigator as Navigator & { userAgentData?: { platform?: string } }).userAgentData?.platform ?? navigator.platform ?? ''))
  return /mac|iphone|ipad|ipod/i.test(p)
}

/** The hint shown next to "command menu": "⌘K" on Apple, "Ctrl K" elsewhere. */
export function commandKeyHint(platform?: string): string {
  return isApple(platform) ? '⌘K' : 'Ctrl K'
}

type KeyLike = Pick<KeyboardEvent, 'key' | 'metaKey' | 'ctrlKey' | 'altKey' | 'shiftKey' | 'defaultPrevented'>

/**
 * Whether a keydown should toggle the command menu. Another handler (a terminal, an editor)
 * that already took the key wins, and so does any other open dialog or menu.
 */
export function isCommandShortcut(e: KeyLike, otherOverlayOpen: boolean): boolean {
  if (e.defaultPrevented || otherOverlayOpen) return false
  if (e.altKey || e.shiftKey) return false
  return (e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k'
}

/** Open Radix dialogs, alert dialogs and menus, except the element marked `data-command-menu`. */
export function otherOverlayOpen(doc: Document): boolean {
  return !!doc.querySelector(
    '[role="dialog"][data-state="open"]:not([data-command-menu]), [role="alertdialog"][data-state="open"], [role="menu"][data-state="open"]',
  )
}
