import { test, expect } from '@playwright/test'
import { zh } from '../src/i18n/zh'

const ORG = '/o/org_harbor'

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('berth_lang', 'zh')
    localStorage.setItem('berth_theme', 'light')
  })
})

test('a new deployment shows persisted events that preceded its live connection', async ({ page }, testInfo) => {
  await page.goto(`${ORG}/services/svc_web`)
  await page.getByRole('button', { name: zh.remoteBuild.rebuild, exact: true }).click()
  await expect(page.getByRole('button', { name: zh.deployments.cancel, exact: true })).toBeVisible()
  await page.getByRole('radio', { name: zh.deployments.timeline, exact: true }).click()
  // queued is persisted before POST returns; the SSE protocol does not replay it.
  await expect(page.getByText('Deployment queued', { exact: false }).last()).toBeVisible()
  await page.screenshot({ path: testInfo.outputPath('timeline-desktop.png'), fullPage: true })
  await page.setViewportSize({ width: 360, height: 780 })
  await expect(page.getByText('Deployment queued', { exact: false }).last()).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(360)
  await page.screenshot({ path: testInfo.outputPath('timeline-mobile.png'), fullPage: true })
})

test('reconnecting recovers missed timeline events without duplicating old rows', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_api`)
  await page.getByRole('radio', { name: zh.deployments.timeline, exact: true }).click()
  await expect(page.getByText('Deployment queued', { exact: false })).toBeVisible()
  await page.evaluate(async () => {
    const f = await import(/* @vite-ignore */ '/src/mock/fixtures.ts' as string)
    // Use the app's active instance even when Vite adds an HMR query to its module URL.
    const counters = (window as unknown as { __berthMock: typeof import('../src/mock/server').counters }).__berthMock
    counters.dropDeploymentStreams()
    const d = f.activeApiDep
    f.events.set(d.id, [...f.events.get(d.id), {
      deployment_id: d.id, at: new Date().toISOString(), message: 'Progress recorded while disconnected',
    }])
  })
  await expect(page.getByText('Progress recorded while disconnected', { exact: true })).toBeVisible()
  await expect(page.getByText('Deployment queued', { exact: false })).toHaveCount(1)
})

test('an empty timeline explains that no events have been recorded', async ({ page }) => {
  await page.goto(ORG)
  await page.evaluate(async () => {
    const f = await import(/* @vite-ignore */ '/src/mock/fixtures.ts' as string)
    for (const d of f.deployments) if (d.service_id === 'svc_blog') f.events.set(d.id, [])
    history.pushState({}, '', '/o/org_harbor/services/svc_blog')
    dispatchEvent(new PopStateEvent('popstate'))
  })
  await page.getByRole('radio', { name: zh.deployments.timeline, exact: true }).click()
  await expect(page.getByText(zh.deployments.noEvents, { exact: true })).toBeVisible()
})

test('a failed timeline request is visible and can be retried without reloading', async ({ page }) => {
  await page.goto(ORG)
  await expect(page.getByRole('heading', { name: zh.nav.projects, exact: true })).toBeVisible()
  await page.evaluate(async () => {
    // Use the app's active instance even when Vite adds an HMR query to its module URL.
    const counters = (window as unknown as { __berthMock: typeof import('../src/mock/server').counters }).__berthMock
    counters.deploymentDetailsDown = true
    history.pushState({}, '', '/o/org_harbor/services/svc_worker')
    dispatchEvent(new PopStateEvent('popstate'))
  })
  await page.getByRole('radio', { name: zh.deployments.timeline, exact: true }).click()
  const retry = page.getByRole('button', { name: zh.common.retry, exact: true })
  await expect(retry).toBeVisible({ timeout: 10_000 })
  await expect(page.getByText(zh.deployments.noEvents, { exact: true })).toHaveCount(0)
  await page.evaluate(async () => {
    // Use the app's active instance even when Vite adds an HMR query to its module URL.
    const counters = (window as unknown as { __berthMock: typeof import('../src/mock/server').counters }).__berthMock
    counters.deploymentDetailsDown = false
  })
  await retry.click()
  await expect(page.getByText('Deployment queued', { exact: false })).toBeVisible()
  await expect(retry).toHaveCount(0)
})
