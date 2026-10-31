import { selectOption } from './select'
import { test, expect } from '@playwright/test'
import { zh } from '../src/i18n/zh'
import { en } from '../src/i18n/en'

const platform = '/o/org_harbor/settings/platform?mock=in&section=certificates'
const project = '/o/org_harbor/projects/prj_shop/settings/https?mock=in'

for (const [lang, theme, width] of [['zh', 'light', 1440], ['en', 'dark', 1440], ['zh', 'dark', 390], ['en', 'light', 390]] as const) {
  test(`certificate records ${lang} ${theme} ${width}: grouped scopes, filters, validity and public details`, async ({ page }, testInfo) => {
    const t = lang === 'zh' ? zh : en
    const h = t.certificateRecords
    await page.setViewportSize({ width, height: 1000 })
    await page.addInitScript(({ lang, theme }) => { localStorage.setItem('berth_lang', lang); localStorage.setItem('berth_theme', theme) }, { lang, theme })
    await page.goto(platform)
    const records = page.getByTestId('certificate-records')
    await expect(records.getByTestId('certificate-record-group')).toHaveCount(3, { timeout: 15_000 })
    await expect(records.getByRole('listitem')).toHaveCount(6, { timeout: 15_000 })
    await expect(records).toContainText(`${h.organization}: 港湾科技`)
    await expect(records).not.toContainText('org_harbor')
    await expect(records.getByTestId('certificate-record-record-panel')).toContainText(h.usages.platform)
    await expect(records.getByTestId('certificate-record-record-blog-pending').getByRole('status')).toHaveText(t.certStatus.pending)
    await expect(records.getByTestId('certificate-record-record-unbound')).toContainText(h.unbound)
    const wildcard = records.getByTestId('certificate-record-record-preview')
    await expect(wildcard.getByText('*.preview.harbor.example.com', { exact: true })).toHaveCount(1)
    await wildcard.getByText(h.details, { exact: true }).click()
    await expect(wildcard).toContainText('web.preview.harbor.example.com, s3.preview.harbor.example.com')
    await expect(wildcard).toContainText(t.projectHTTPS.renew)
    await expect(wildcard).toContainText("Let's Encrypt")

    await selectOption(records.getByLabel(h.scope, { exact: true }), 'project')
    await expect(records.getByRole('listitem')).toHaveCount(4)
    await expect(records.getByTestId('certificate-record-record-panel')).toHaveCount(0)
    await selectOption(records.getByLabel(h.status, { exact: true }), 'failed')
    await expect(records.getByRole('listitem')).toHaveCount(1)
    const renewal = records.getByTestId('certificate-record-record-shop-renewal')
    await expect(renewal).toContainText(t.projectHTTPS.valid)
    await expect(renewal).toContainText(t.projectHTTPS.retryAt)
    await expect(renewal).toContainText('DNS provider rejected the renewal request.')
    await selectOption(records.getByLabel(h.status, { exact: true }), '')
    await records.getByLabel(h.search, { exact: true }).fill('Project DNS')
    await expect(records.getByRole('listitem')).toHaveCount(2)
    await records.getByLabel(h.search, { exact: true }).fill('no-certificate.invalid')
    await expect(records.getByText(h.noMatches, { exact: true })).toBeVisible()
    await records.getByLabel(h.search, { exact: true }).fill('')
    await selectOption(records.getByLabel(h.scope, { exact: true }), '')
    await selectOption(records.getByLabel(h.usage, { exact: true }), 'storage')
    await expect(records.getByRole('listitem')).toHaveCount(2)
    await expect(records.getByTestId('certificate-record-group')).toHaveCount(2)
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    await page.evaluate(() => window.scrollTo(0, 0))
    await page.screenshot({ path: testInfo.outputPath('records.png'), fullPage: true })
    const publicOnly = await page.evaluate(() => {
      const data = (window as unknown as { __berthQueryClient: { getQueryData(key: string[]): { items: Record<string, unknown>[] } } }).__berthQueryClient.getQueryData(['platform', 'https', 'records'])
      return data.items.every(item => Object.keys(item).every(key => !/private_key|token|key_secret|credentials/.test(key)))
    })
    expect(publicOnly).toBe(true)
  })
}

test('project owners retain scoped certificate requests without fetching global records', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(project + '&admin=0')
  // DNS providers moved to organization settings; the project page never shows the provider form.
  await expect(page.getByRole('button', { name: en.projectHTTPS.addProvider, exact: true })).toHaveCount(0)
  await expect(page.getByText(en.projectHTTPS.projectNotice, { exact: true })).toBeVisible()
  await expect(page.getByRole('link', { name: en.projectHTTPS.projectNoticeLink, exact: true })).toHaveCount(1)
  // Without an org-level provider the request form is replaced by a pointer to add one first.
  await expect(page.getByText(en.projectHTTPS.projectNeedProvider, { exact: true })).toBeVisible()
  await expect(page.getByText(en.projectHTTPS.recordsNotice, { exact: true })).toBeVisible()
  await expect(page.getByRole('link', { name: en.projectHTTPS.recordsLink, exact: true })).toHaveCount(0)
  await expect(page.getByTestId('certificate-records')).toHaveCount(0)
  let reads = await page.evaluate(() => (window as unknown as { __berthMock: { gets: string[] } }).__berthMock.gets)
  expect(reads.some(url => url.startsWith('/platform/https/records'))).toBe(false)
  await page.goto(platform + '&admin=0')
  await expect(page.getByText(en.panelDomain.adminOnlyTitle, { exact: true })).toBeVisible()
  await expect(page.getByTestId('certificate-records')).toHaveCount(0)
  reads = await page.evaluate(() => (window as unknown as { __berthMock: { gets: string[] } }).__berthMock.gets)
  expect(reads.some(url => url.startsWith('/platform/https/records'))).toBe(false)
  // The mock preserves the backend's permission boundary even for an explicit API call.
  const status = await page.evaluate(async () => {
    const path = '/src/lib/api.ts'
    const { api } = await import(/* @vite-ignore */ path)
    try { await api.certificateRecords(); return 200 } catch (e) { return (e as { status: number }).status }
  })
  expect(status).toBe(403)
})
