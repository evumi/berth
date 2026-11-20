import { selectOption } from './select'
import { test, expect, type Page } from '@playwright/test'

// Delete-provider, change-certificate-provider and switch-default dialogs of https-settings.tsx.
// Everything is set up through the UI. A full page load resets the in-browser mock, so tests
// move between platform sections with the in-page tab links only.
const orgUrl = '/o/org_harbor/settings/https?mock=in'
const platformUrl = (section: string) => `/o/org_harbor/settings/platform?section=${section}&mock=in`

type Lang = 'zh' | 'en'
const S = {
  zh: { add: '添加 Provider', save: '保存', request: '批量申请', issued: '证书已签发', cancel: '取消', del: '删除', delTitle: (n: string) => `删除 Provider · ${n}`, replacement: '接替的 Provider', change: '更换 Provider' },
  en: { add: 'Add provider', save: 'Save', request: 'Request certificates', issued: 'Certificate issued', cancel: 'Cancel', del: 'Delete', delTitle: (n: string) => `Delete provider · ${n}`, replacement: 'Replacement provider', change: 'Change provider' },
}

async function setup(page: Page, lang: Lang = 'zh', theme = 'light', width = 1280) {
  await page.setViewportSize({ width, height: 1000 })
  await page.addInitScript(([l, th]: readonly [string, string]) => { localStorage.setItem('berth_lang', l); localStorage.setItem('berth_theme', th) }, [lang, theme] as const)
}

async function addProvider(page: Page, name: string, lang: Lang = 'zh') {
  const providers = page.getByTestId('https-providers')
  // The header button only exists once a provider is listed; the empty state has its own.
  await page.getByRole('button', { name: S[lang].add }).first().click()
  await page.locator('#dns-name').fill(name)
  await page.locator('#dns-token').fill('example-only-token')
  await page.getByRole('button', { name: S[lang].save, exact: true }).click()
  await expect(page.locator('#dns-token')).toHaveCount(0)
  await expect(providers).toContainText(name)
}

async function requestCertificate(page: Page, providerName: string, name: string, lang: Lang = 'zh') {
  await selectOption(page.locator('#https-provider'), { label: providerName })
  await page.locator('#https-names').fill(name)
  await page.getByRole('button', { name: S[lang].request, exact: true }).click()
  await expect(certRow(page, name)).toBeVisible()
}

const certRow = (page: Page, name: string) => page.getByTestId('https-certificates').getByRole('listitem').filter({ has: page.getByText(name, { exact: true }) })
const providerRow = (page: Page, name: string) => page.getByTestId('https-providers').getByRole('listitem').filter({ hasText: name })
// The mock issues after ~6.5s; deleting or moving a certificate mid-issuance is refused.
const waitIssued = (page: Page, name: string, lang: Lang = 'zh') => expect(certRow(page, name).getByRole('status')).toHaveText(S[lang].issued, { timeout: 18000 })

test('deleting an unused provider asks for confirmation', async ({ page }) => {
  await setup(page)
  await page.goto(orgUrl)
  await addProvider(page, 'Spare DNS')
  const providers = page.getByTestId('https-providers')
  await providerRow(page, 'Spare DNS').getByTestId('https-provider-delete').click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByRole('heading', { name: '删除 Provider · Spare DNS' })).toBeVisible()
  await dialog.getByRole('button', { name: '取消' }).click()
  await expect(dialog).toHaveCount(0)
  await expect(providers).toContainText('Spare DNS')
  await providerRow(page, 'Spare DNS').getByTestId('https-provider-delete').click()
  await dialog.getByRole('button', { name: '删除', exact: true }).click()
  await expect(dialog).toHaveCount(0)
  await expect(page.getByTestId('https-providers')).toHaveCount(0)
})

async function deleteUsedProviderFlow(page: Page, lang: Lang) {
  const s = S[lang]
  await page.goto(orgUrl)
  await addProvider(page, 'Alpha DNS', lang)
  await addProvider(page, 'Beta DNS', lang)
  await requestCertificate(page, 'Alpha DNS', 'app.example.com', lang)
  await waitIssued(page, 'app.example.com', lang)
  await providerRow(page, 'Alpha DNS').getByTestId('https-provider-delete').click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByRole('heading', { name: s.delTitle('Alpha DNS') })).toBeVisible()
  const confirm = dialog.getByRole('button', { name: s.del, exact: true })
  await expect(dialog.getByText(s.replacement)).toBeVisible()
  await expect(confirm).toBeDisabled()
  await selectOption(dialog.locator('#https-provider-replacement'), { label: 'Beta DNS' })
  await expect(confirm).toBeEnabled()
  await confirm.click()
  await expect(dialog).toHaveCount(0)
  await expect(page.getByTestId('https-providers')).not.toContainText('Alpha DNS')
  await expect(page.getByTestId('https-providers')).toContainText('Beta DNS')
  await expect(certRow(page, 'app.example.com')).toContainText('Beta DNS')
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true)
}

test('deleting a provider that certificates use requires a replacement', async ({ page }) => {
  await setup(page)
  await deleteUsedProviderFlow(page, 'zh')
})

test('deleting the only provider while a certificate uses it is blocked', async ({ page }) => {
  await setup(page)
  await page.goto(orgUrl)
  await addProvider(page, 'Solo DNS')
  await requestCertificate(page, 'Solo DNS', 'solo.example.com')
  await providerRow(page, 'Solo DNS').getByTestId('https-provider-delete').click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByRole('heading', { name: '删除 Provider · Solo DNS' })).toBeVisible()
  await expect(dialog.getByText('仍有 1 张证书通过它续期，先添加接替的 Provider。')).toBeVisible()
  await expect(dialog.locator('#https-provider-replacement')).toHaveCount(0)
  await expect(dialog.getByRole('button', { name: '删除', exact: true })).toBeDisabled()
})

test('changing one certificate\'s provider keeps its status', async ({ page }) => {
  await setup(page)
  await page.goto(orgUrl)
  await addProvider(page, 'Alpha DNS')
  await addProvider(page, 'Beta DNS')
  await requestCertificate(page, 'Alpha DNS', 'app.example.com')
  await waitIssued(page, 'app.example.com')
  await expect(certRow(page, 'app.example.com')).toContainText('Alpha DNS')
  await certRow(page, 'app.example.com').getByTestId('https-certificate-change-provider').click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByRole('heading', { name: '更换 Provider' })).toBeVisible()
  await expect(dialog.getByText('app.example.com', { exact: true })).toBeVisible()
  const select = dialog.locator('#https-certificate-provider')
  await expect(select).toBeVisible()
  // Only the other provider is offered.
  await select.click()
  await expect(page.getByRole('option')).toHaveText(['Beta DNS'])
  await page.getByRole('option', { name: 'Beta DNS', exact: true }).click()
  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect(dialog).toHaveCount(0)
  const row = certRow(page, 'app.example.com')
  await expect(row).toContainText('Beta DNS')
  await expect(row).not.toContainText('Alpha DNS')
  await expect(row.getByRole('status')).toHaveText('证书已签发')
})

test('switching the platform default provider offers to rebind its certificates', async ({ page }) => {
  await setup(page)
  await page.goto(platformUrl('providers'))
  await addProvider(page, 'Alpha DNS')
  await addProvider(page, 'Beta DNS')
  await page.getByRole('link', { name: 'Preview HTTPS' }).click()
  const dialog = page.getByRole('dialog')
  const def = page.locator('#https-default-provider')
  await selectOption(def, { label: 'Alpha DNS' })
  // Nothing renews through a previous default yet, so no confirmation.
  await expect(dialog).toHaveCount(0)
  await expect(def).toHaveText('Alpha DNS')
  await page.getByRole('link', { name: '证书', exact: true }).click()
  await requestCertificate(page, 'Alpha DNS', '*.acme.preview.berth.example.com')
  await waitIssued(page, '*.acme.preview.berth.example.com')
  await page.getByRole('link', { name: 'Preview HTTPS' }).click()
  await selectOption(def, { label: 'Beta DNS' })
  await expect(dialog.getByRole('heading', { name: '切换默认 Provider' })).toBeVisible()
  const rebind = dialog.getByRole('switch')
  await expect(rebind).toBeChecked()
  await dialog.getByRole('button', { name: '确认' }).click()
  await expect(dialog).toHaveCount(0)
  await expect(def).toHaveText('Beta DNS')
  await page.getByRole('link', { name: '证书', exact: true }).click()
  await expect(certRow(page, '*.acme.preview.berth.example.com')).toContainText('Beta DNS')
})

test('deleting a used provider at phone width, English, dark', async ({ page }) => {
  await setup(page, 'en', 'dark', 390)
  await deleteUsedProviderFlow(page, 'en')
})
