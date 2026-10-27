import { useEffect, useRef } from 'react'
import { useRouter } from '@tanstack/react-router'
import { useQueryErrorResetBoundary } from '@tanstack/react-query'
import { isAssetLoadError, reloadAppOnce } from '@/lib/app-recovery'

export function useAssetRecovery(error: unknown, reset: () => void) {
  const router = useRouter()
  const { reset: resetQuery } = useQueryErrorResetBoundary()
  const assetError = isAssetLoadError(error)
  useEffect(() => {
    if (assetError) reloadAppOnce()
  }, [assetError, error])
  return {
    assetError,
    retry: assetError ? () => window.location.reload() : () => {
      resetQuery()
      reset()
      // Resetting only the component leaves failed route loaders in their error state.
      void router.invalidate()
    },
  }
}

/** Only the update page refreshes proactively; other pages may contain unsaved edits. */
export function useUpdatedPanelReload(current: string) {
  const initial = useRef(current)
  useEffect(() => {
    if (current && initial.current && current !== initial.current) reloadAppOnce(current)
  }, [current])
}
