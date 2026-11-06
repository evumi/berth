import { describe, expect, it, vi } from 'vitest'
import { ApiError } from './api'
import { isStepUpCancelled, sharedPrompt, withStepUp } from './step-up'

const reauth = () => new ApiError(403, 'reauth_required', 'recent authentication required')

describe('withStepUp', () => {
  it('does not prompt when the action succeeds', async () => {
    const confirm = vi.fn(async () => true)
    await expect(withStepUp(async () => 'ok', confirm)).resolves.toBe('ok')
    expect(confirm).not.toHaveBeenCalled()
  })
  it('prompts on reauth_required and retries the original action once', async () => {
    const action = vi.fn().mockRejectedValueOnce(reauth()).mockResolvedValueOnce('done')
    const confirm = vi.fn(async () => true)
    await expect(withStepUp(action, confirm)).resolves.toBe('done')
    expect(confirm).toHaveBeenCalledOnce()
    expect(action).toHaveBeenCalledTimes(2)
  })
  it('stops with StepUpCancelled when the prompt is dismissed, without retrying', async () => {
    const action = vi.fn().mockRejectedValue(reauth())
    const err = await withStepUp(action, async () => false).catch((e) => e)
    expect(isStepUpCancelled(err)).toBe(true)
    expect(action).toHaveBeenCalledOnce()
  })
  it('passes other errors through without prompting', async () => {
    const confirm = vi.fn(async () => true)
    const e = new ApiError(409, 'conflict', 'last sign-in method')
    await expect(withStepUp(async () => { throw e }, confirm)).rejects.toBe(e)
    expect(confirm).not.toHaveBeenCalled()
  })
  it('does not loop when the retry is refused again', async () => {
    const action = vi.fn().mockRejectedValue(reauth())
    const confirm = vi.fn(async () => true)
    await expect(withStepUp(action, confirm)).rejects.toMatchObject({ code: 'reauth_required' })
    expect(confirm).toHaveBeenCalledOnce()
    expect(action).toHaveBeenCalledTimes(2)
  })
  it('does not treat a plain 403 as step-up', async () => {
    const confirm = vi.fn(async () => true)
    await expect(withStepUp(async () => { throw new ApiError(403, 'forbidden', 'no') }, confirm)).rejects.toMatchObject({ code: 'forbidden' })
    expect(confirm).not.toHaveBeenCalled()
  })
})

describe('sharedPrompt', () => {
  it('opens one prompt for concurrent callers and a new one afterwards', async () => {
    let answer!: (v: boolean) => void
    const open = vi.fn(() => new Promise<boolean>((r) => { answer = r }))
    const prompt = sharedPrompt(open)
    const a = prompt(), b = prompt()
    expect(open).toHaveBeenCalledOnce()
    answer(true)
    await expect(Promise.all([a, b])).resolves.toEqual([true, true])
    void prompt()
    expect(open).toHaveBeenCalledTimes(2)
  })
})
