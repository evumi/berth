import { createContext, useContext, type ReactNode } from 'react'
import { getNonce } from 'get-nonce'
import { Skeleton as Measured, SkulletProvider } from 'skullet/react'
import { useHydrated } from '@tanstack/react-router'
import { SHELL_LOADING, useT } from '@/i18n'
// Colours live in styles.css (--skullet-*), not in a theme prop: skullet would write a theme
// <style> whose text changes with the light/dark mode, and the shell's CSP only allows the text
// it was built with.
export function LoadingProvider({ children }: { children: ReactNode }) {
  return <SkulletProvider nonce={getNonce()} reveal="smart">{children}</SkulletProvider>
}

const InsideLoading = createContext(false)

/** Draws a skeleton measured from its placeholder children; bars inside stay plain. */
export function LoadingSkeleton({ children, className = '' }: { children: ReactNode; className?: string }) {
  const t = useT()
  // The prerendered shell says this in Chinese; hydration must match it before switching.
  const label = useHydrated() ? t.common.loading : SHELL_LOADING
  return <div role="status" className={`min-w-0 ${className}`}>
    <InsideLoading.Provider value>
      <Measured loading label={label}>{children}</Measured>
    </InsideLoading.Provider>
  </div>
}

/** A bar on its own is measured itself; inside a LoadingSkeleton it is drawn by the skeleton. */
export function LoadingBar({ children }: { children: ReactNode }) {
  const inside = useContext(InsideLoading)
  return inside ? children : <Measured loading>{children}</Measured>
}
