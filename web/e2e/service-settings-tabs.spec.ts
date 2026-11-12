import { test, expect, type Page } from '@playwright/test'
import { selectOption } from './select'
import { zh } from '../src/i18n/zh'

// The service settings page is split into sections; `?tab=` names the open one.

const ORG = '/o/org_harbor'
const SETTINGS = `${ORG}/services/svc_blog/settings`
const WEB = `${ORG}/services/svc_web/settings`
const patches = (page: Page, service: string) =>
  page.evaluate((svc) => (window as unknown as { __berthMock: { requests: { method: string; path: string }[] } }).__berthMock.requests.filter((r) => r.method === 'PATCH' && r.path.endsWith(`/services/${svc}`)).length, service)
const tab = (page: Page, name: keyof typeof zh.settings.tabs) => page.getByRole('tab', { name: zh.settings.tabs[name] })

test('?tab= deep links open a section; unknown and missing values open general', async ({ page }) => {
  await page.goto(`${SETTINGS}?tab=resources`)
  await expect(tab(page, 'resources')).toHaveAttribute('aria-selected', 'true')
  await expect(page.getByRole('tabpanel')).toHaveCount(1)
  await expect(page.getByRole('tabpanel')).toHaveAttribute('id', 'svc-settings-panel-resources')
  await expect(page.locator('#s-replicas')).toBeVisible()
  await expect(page.locator('#s-port')).toBeHidden()

  await page.goto(`${SETTINGS}?tab=danger`)
  await expect(page.getByRole('heading', { name: zh.settings.deleteService })).toBeVisible()

  // The issue's own example: variables and domains open the sections that link to those pages.
  await page.goto(`${SETTINGS}?tab=variables`)
  await expect(tab(page, 'deploy')).toHaveAttribute('aria-selected', 'true')
  await page.goto(`${SETTINGS}?tab=domains`)
  await expect(tab(page, 'networking')).toHaveAttribute('aria-selected', 'true')

  for (const url of [`${SETTINGS}?tab=nope`, SETTINGS]) {
    await page.goto(url)
    await expect(tab(page, 'general')).toHaveAttribute('aria-selected', 'true')
    await expect(page.getByRole('heading', { name: zh.settings.source })).toBeVisible()
  }
})

test('tabs update the URL, and back/forward move between sections', async ({ page }) => {
  await page.goto(SETTINGS)
  await tab(page, 'networking').click()
  await expect(page).toHaveURL(/[?&]tab=networking/)
  await expect(page.locator('#s-port')).toBeVisible()
  await tab(page, 'general').click()
  await expect(page).not.toHaveURL(/tab=/)
  await page.goBack()
  await expect(page).toHaveURL(/[?&]tab=networking/)
  await expect(tab(page, 'networking')).toHaveAttribute('aria-selected', 'true')
  await page.goForward()
  await expect(tab(page, 'general')).toHaveAttribute('aria-selected', 'true')

  // Arrow keys move along the strip (roving focus) and replace the history entry.
  await tab(page, 'general').focus()
  await page.keyboard.press('ArrowRight')
  await expect(tab(page, 'deploy')).toBeFocused()
  await expect(page).toHaveURL(/[?&]tab=deploy/)
  await page.keyboard.press('End')
  await expect(page).toHaveURL(/[?&]tab=danger/)
  await page.goBack()
  await expect(page).toHaveURL(/[?&]tab=networking/)
})

test('switching environment keeps the open section', async ({ page }) => {
  await page.goto(`${WEB}?tab=resources`)
  await expect(tab(page, 'resources')).toHaveAttribute('aria-selected', 'true')
  await selectOption(page.getByRole('combobox', { name: zh.service.environment, exact: true }), 'env_shop_pr42')
  await expect(page).toHaveURL(/env=env_shop_pr42/)
  await expect(page).toHaveURL(/[?&]tab=resources/)
  await expect(tab(page, 'resources')).toHaveAttribute('aria-selected', 'true')
})

test('edits survive switching sections and save together', async ({ page }) => {
  await page.goto(`${SETTINGS}?tab=networking`)
  await page.locator('#s-port').fill('8181')
  await tab(page, 'resources').click()
  // The edited section carries a marker and the save bar names it.
  await expect(tab(page, 'networking')).toContainText(zh.settings.unsaved)
  await expect(page.getByTestId('settings-save-bar')).toContainText(zh.settings.unsavedIn(zh.settings.tabs.networking))
  await page.locator('#s-memoryMb').fill('768')
  await tab(page, 'networking').click()
  await expect(page.locator('#s-port')).toHaveValue('8181')
  await page.getByRole('button', { name: zh.common.save, exact: true }).click()
  await expect(page.getByText(zh.settings.saveOk)).toBeVisible()
  const body = await page.evaluate(() => {
    const rs = (window as unknown as { __berthMock: { requests: { method: string; path: string; body: any }[] } }).__berthMock.requests
    return rs.filter((r) => r.method === 'PATCH' && r.path.endsWith('/services/svc_blog')).at(-1)?.body
  })
  expect(body).toMatchObject({ port: 8181, resources: { memory_mb: 768 } })
  await expect(tab(page, 'networking')).not.toContainText(zh.settings.unsaved)
})

test('an invalid field in another section opens it instead of saving', async ({ page }) => {
  await page.goto(`${SETTINGS}?tab=resources`)
  await page.locator('#s-cpu').fill('1')
  await page.locator('#s-cpuRequest').fill('5000')
  await tab(page, 'networking').click()
  await page.getByRole('button', { name: zh.common.save, exact: true }).click()
  await expect(page).toHaveURL(/[?&]tab=resources/)
  await expect(page.locator('#s-cpuRequest')).toBeVisible()
  expect(await patches(page, 'svc_blog')).toBe(0)
})

test('a field the form itself rejects in another section opens it instead of saving', async ({ page }) => {
  await page.goto(WEB)
  await page.locator('#s-repoUrl').fill('not a url')
  await expect(page.getByText(zh.wizard.repoUrlInvalid)).toBeVisible()
  await tab(page, 'networking').click()
  await page.locator('#s-port').fill('3001')
  // Networking also holds the geo card's own Save; the service form's is in the save bar.
  await page.getByTestId('settings-save-bar').getByRole('button', { name: zh.common.save, exact: true }).click()
  await expect(page).not.toHaveURL(/tab=/)
  await expect(tab(page, 'general')).toHaveAttribute('aria-selected', 'true')
  await expect(page.locator('#s-repoUrl')).toBeFocused()
  expect(await patches(page, 'svc_web')).toBe(0)
})

test('viewers get no danger zone, and ?tab=danger falls back to general', async ({ page }) => {
  await page.goto(`${SETTINGS}?tab=danger&role=viewer`)
  await expect(tab(page, 'general')).toHaveAttribute('aria-selected', 'true')
  await expect(tab(page, 'danger')).toHaveCount(0)
  await expect(page.getByTestId('settings-save-bar')).toHaveCount(0)
})
