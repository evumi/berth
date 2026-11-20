import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'

// Pausing a service stops it without deleting anything; the header, the project page and the
// deployment list all say so, and resuming starts the last live version again.

const ORG = '/o/org_harbor'
const posts = (page: Page, suffix: string) =>
  page.evaluate((s) => (window as unknown as { __berthMock: { requests: { method: string; path: string }[] } }).__berthMock.requests.filter((r) => r.method === 'POST' && r.path.endsWith(s)).length, suffix)

test('pause from the danger zone, see it everywhere, resume from the header', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_web/settings?tab=danger`)
  const s = zh.settings
  // Pause sits above delete and asks first.
  await expect(page.getByRole('heading', { name: s.pauseService })).toBeVisible()
  await expect(page.getByRole('heading', { name: s.deleteService })).toBeVisible()
  await page.getByTestId('settings-pause').click()
  const dialog = page.getByRole('dialog')
  await expect(dialog).toContainText(s.pauseConfirmTitle('web'))
  expect(await posts(page, '/services/svc_web/pause')).toBe(0)
  await dialog.getByRole('button', { name: s.pauseService }).click()

  await expect(page.getByTestId('service-paused')).toHaveText(s.paused)
  await expect(page.getByRole('heading', { name: s.resumeService })).toBeVisible()
  await expect(page.getByRole('heading', { name: s.pauseService })).toHaveCount(0)
  await expect(page.getByRole('heading', { name: s.deleteService })).toBeVisible()
  expect(await posts(page, '/services/svc_web/pause')).toBe(1)

  // The live deployment row stays, but nothing is serving.
  await page.getByRole('link', { name: zh.service.tabs.deployments }).first().click()
  await expect(page).toHaveURL(/\/services\/svc_web\/deployments/)
  await expect(page.getByTestId('service-paused')).toBeVisible()
  await expect(page.getByText(zh.deployments.live, { exact: true })).toHaveCount(0)

  // The header's primary action is Resume, which queues a resume deployment.
  await page.getByTestId('service-resume').click()
  await expect(page.getByTestId('service-paused')).toHaveCount(0)
  expect(await posts(page, '/services/svc_web/resume')).toBe(1)
  await expect(page.getByText(zh.trigger.resume as string).first()).toBeVisible()
})

test('a paused service shows as paused on the project page', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_web/settings?tab=danger`)
  await page.getByTestId('settings-pause').click()
  await page.getByRole('dialog').getByRole('button', { name: zh.settings.pauseService }).click()
  await expect(page.getByTestId('service-paused')).toBeVisible()
  // In-app navigation keeps the mock's state (a reload would start it afresh).
  await page.evaluate(() => (document.querySelector('a[href="/o/org_harbor/projects/prj_shop"]') as HTMLAnchorElement).click())
  const card = page.getByTestId('service-card').filter({ has: page.getByRole('link', { name: 'web', exact: true }) })
  await expect(card.getByTestId('service-paused')).toHaveText(zh.settings.paused)
  await expect(page.getByTestId('service-paused')).toHaveCount(1)
})
