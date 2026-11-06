import { ApiError } from './api'

// Sensitive account actions answer 403 reauth_required when the session's last real sign-in is
// older than the step-up window. The UI asks the user to confirm (password or passkey), then
// repeats the original request once.

export function isReauthRequired(e: unknown): boolean {
  return e instanceof ApiError && e.code === 'reauth_required'
}

/** The user closed the step-up prompt; callers treat it as "nothing happened", not an error. */
export class StepUpCancelled extends Error {
  constructor() {
    super('step-up cancelled')
    this.name = 'StepUpCancelled'
  }
}

export function isStepUpCancelled(e: unknown): boolean {
  return e instanceof StepUpCancelled
}

/**
 * Runs `action`; on reauth_required asks `confirm` (resolves true once the user re-authenticated,
 * false when they gave up) and retries once. A second reauth_required is returned as the error
 * instead of prompting in a loop.
 */
export async function withStepUp<T>(action: () => Promise<T>, confirm: () => Promise<boolean>): Promise<T> {
  try {
    return await action()
  } catch (e) {
    if (!isReauthRequired(e)) throw e
  }
  if (!(await confirm())) throw new StepUpCancelled()
  return action()
}

/**
 * One shared prompt: concurrent actions that all hit reauth_required wait for the same answer
 * instead of stacking dialogs.
 */
export function sharedPrompt(open: () => Promise<boolean>): () => Promise<boolean> {
  let pending: Promise<boolean> | null = null
  return () => {
    pending ??= open().finally(() => { pending = null })
    return pending
  }
}
