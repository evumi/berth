import { expect, test } from '@playwright/test'
import { zh } from '../src/i18n/zh'

test('custom domain lists its DNS records, rechecks DNS and only then issues a certificate', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.goto('/o/org_harbor/services/svc_web/domains')
  const host = 'sluice.example.com'
  await page.getByRole('textbox', { name: zh.domains.hostname, exact: true }).fill(host)
  await page.getByRole('button', { name: zh.domains.add, exact: true }).click()
  const row = page.locator('li').filter({ has: page.getByRole('link', { name: host, exact: true }) })
  const records = row.getByRole('table', { name: zh.domains.dnsRecordsLabel(host) })
  await expect(records.getByRole('columnheader')).toHaveText([zh.domains.colType, zh.domains.colName, zh.domains.colValue])
  await expect(records.getByRole('cell', { name: 'CNAME', exact: true })).toBeVisible()
  await expect(records.getByText('ingress.berth.example.com', { exact: true })).toBeVisible()
  await expect(records.getByText('203.0.113.10', { exact: true })).toBeVisible()
  await expect(records.getByText('203.0.113.20', { exact: true })).toBeVisible()
  await expect(records.getByRole('button', { name: zh.domains.copyValue('203.0.113.10') })).toBeVisible()

  const refresh = row.getByRole('button', { name: zh.domains.refreshLabel(host) })
  await refresh.click()
  await expect(row.getByText(zh.domains.states.pending_dns, { exact: true })).toBeVisible()
  await expect(row.getByText(zh.domains.dnsReason.nxdomain, { exact: true })).toBeVisible()
  // Nothing resolved: the reason and its next step stand alone, with no empty "found" list.
  await expect(row.getByText(zh.domains.dnsReasonHelp.nxdomain, { exact: true })).toBeVisible()
  await expect(row.getByRole('list', { name: zh.domains.found })).toHaveCount(0)
  await expect(row.getByText(zh.domains.states.issuing_certificate, { exact: true })).toHaveCount(0)

  await refresh.click()
  await expect(row.getByText(zh.domains.states.certificate_active, { exact: true })).toBeVisible({ timeout: 15_000 })
  await expect(row.getByText(zh.domains.checked)).toBeVisible()
})

test('apex domains get A records only and failing fixtures show what was found', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.goto('/o/org_harbor/services/svc_web/domains')
  const www = page.locator('li').filter({ has: page.getByRole('link', { name: 'www.harbor-shop.cn', exact: true }) })
  await expect(www.getByText(zh.domains.states.pending_dns, { exact: true })).toBeVisible()

  await page.getByRole('textbox', { name: zh.domains.hostname, exact: true }).fill('harbor-apex.dev')
  await page.getByRole('button', { name: zh.domains.add, exact: true }).click()
  const apex = page.locator('li').filter({ has: page.getByRole('link', { name: 'harbor-apex.dev', exact: true }) })
  await expect(apex.getByText(zh.domains.apexHint, { exact: true })).toBeVisible()
  await expect(apex.getByRole('cell', { name: 'CNAME', exact: true })).toHaveCount(0)
  await expect(apex.getByRole('cell', { name: '@', exact: true })).toHaveCount(2)

  await page.goto('/o/org_harbor/services/svc_api/domains')
  const api = page.locator('li').filter({ has: page.getByRole('link', { name: 'api.harbor.dev', exact: true }) })
  await expect(api.getByText(zh.domains.states.error, { exact: true })).toBeVisible()
  await expect(api.getByRole('list', { name: zh.domains.found }).getByText('203.0.113.9', { exact: true })).toBeVisible()
})
