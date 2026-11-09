import { expect, test } from '@playwright/test'
import { zh } from '../src/i18n/zh'

test('custom domain shows all ingress targets and rechecks DNS without pretending to issue', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.goto('/o/org_harbor/services/svc_web/domains')
  await page.getByRole('textbox', { name: zh.domains.hostname, exact: true }).fill('sluice.example.com')
  await page.getByRole('button', { name: zh.domains.add, exact: true }).click()
  const row = page.locator('li').filter({ has: page.getByRole('link', { name: 'sluice.example.com', exact: true }) })
  await expect(row.getByText(zh.certStatus.waiting_dns, { exact: true })).toBeVisible()
  await expect(row.getByText('203.0.113.10', { exact: true })).toBeVisible()
  await expect(row.getByText('203.0.113.20', { exact: true })).toBeVisible()
  await row.getByRole('button', { name: zh.domains.dnsRecheck }).click()
  await expect(row.getByText(zh.domains.dnsStatuses.not_found, { exact: true })).toBeVisible()
  await expect(row.getByText(zh.certStatus.issuing, { exact: true })).toHaveCount(0)
  await page.evaluate(async () => {
    const { api } = await import(/* @vite-ignore */ '/src/lib/api.ts' as string)
    api.recheckDomainDNS = async () => ({ status: 'ok', resolved: ['203.0.113.10'], expected: [{ type: 'A', value: '203.0.113.10', node: 'US' }, { type: 'A', value: '203.0.113.20', node: 'HK' }], message: '' })
  })
  await row.getByRole('button', { name: zh.domains.dnsRecheck }).click()
  await expect(row.getByText(zh.domains.dnsVerified, { exact: true })).toBeVisible()
  await page.evaluate(async () => {
    const { api } = await import(/* @vite-ignore */ '/src/lib/api.ts' as string)
    api.recheckDomainDNS = async () => ({ status: 'ok', verification: 'cloudflare_proxy', resolved: ['104.21.59.205'], expected: [{ type: 'A', value: '203.0.113.10', node: 'US' }], message: '' })
  })
  await row.getByRole('button', { name: zh.domains.dnsRecheck }).click()
  await expect(row.getByText(zh.domains.proxyVerified, { exact: true })).toBeVisible()
})
