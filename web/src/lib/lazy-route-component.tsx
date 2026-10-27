import { lazy, type ComponentType } from 'react'
import type { AsyncRouteComponent } from '@tanstack/react-router'

/**
 * Keep TanStack's route-preload contract, but leave document recovery to app-recovery.
 * The upstream wrapper has a second, independent reload guard which would otherwise refresh
 * a broken deployment twice. React.lazy supports both client rendering and streaming SSR.
 */
export function lazyRouteComponent<
  T extends Record<string, unknown>,
  TKey extends keyof T = 'default',
>(
  importer: () => Promise<T>,
  exportName?: TKey,
): T[TKey] extends (props: infer TProps) => unknown ? AsyncRouteComponent<TProps> : never {
  type Component = ComponentType<Record<string, unknown>>
  let promise: Promise<{ default: Component }> | undefined
  const load = () => promise ??= Promise.resolve().then(importer).then((module) => ({
    default: module[exportName ?? 'default'] as Component,
  }))
  const component = Object.assign(lazy(load), {
    // Hover preloads must not throw into the current page or discard unsaved form values.
    // Keep the original rejected promise: rendering this route still reaches its boundary.
    preload: () => load().then(() => undefined, () => undefined),
  })
  return component as unknown as T[TKey] extends (props: infer TProps) => unknown ? AsyncRouteComponent<TProps> : never
}
