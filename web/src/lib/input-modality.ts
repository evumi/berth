import * as React from 'react'

const MODIFIERS = new Set(['Shift', 'Control', 'Alt', 'Meta', 'CapsLock'])

/** What the next focus ring should follow; null when the key is not navigation (a shortcut, a bare modifier). */
export function modalityOfKey(e: Pick<KeyboardEvent, 'key' | 'metaKey' | 'ctrlKey'>): 'keyboard' | null {
  // Alt is not a shortcut here: Safari moves focus to links and buttons with Option+Tab.
  return MODIFIERS.has(e.key) || e.metaKey || e.ctrlKey ? null : 'keyboard'
}

/**
 * Records the last input device on <html data-input>. Radix moves focus with script (a tab when
 * it is pressed, a trigger when its menu or dialog closes), and the browser then guesses the
 * ring from the element that had focus before, so a tab clicked after typing in a field got a
 * keyboard ring. styles.css hides the ring while the last input was a pointer.
 */
export function useInputModality() {
  React.useEffect(() => {
    const root = document.documentElement
    const pointer = () => {
      root.dataset.input = 'pointer'
    }
    const key = (e: KeyboardEvent) => {
      if (modalityOfKey(e)) root.dataset.input = 'keyboard'
    }
    window.addEventListener('pointerdown', pointer, true)
    window.addEventListener('keydown', key, true)
    return () => {
      window.removeEventListener('pointerdown', pointer, true)
      window.removeEventListener('keydown', key, true)
    }
  }, [])
}
