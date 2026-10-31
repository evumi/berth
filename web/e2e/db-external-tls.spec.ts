import { test, expect } from '@playwright/test'

// Database external access: the platform wildcard certificate source (DNS-PROVIDERS-AND-DB-
// TLS.md §4.1, §4.5). svc_pg (fixtures) is a Postgres database with external access support.
const url = '/o/org_harbor/services/svc_pg/connection?mock=in'

async function choosePlatform(page: import('@playwright/test').Page) {
  await page.getByTestId('db-external-tls-issuer').getByRole('radio', { name: 'Platform wildcard certificate' }).click()
}

test('no platform default provider: the blocker is shown before saving and Save stays disabled', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(url)
  await choosePlatform(page)
  const blocked = page.getByTestId('db-external-platform-blocked')
  await expect(blocked).toHaveAttribute('data-status', 'off')
  await expect(blocked).toContainText('No platform default DNS provider is set')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  await expect(page.getByTestId('db-external-platform-hosts')).toHaveCount(0)
})

test('certificate not enabled: a platform admin is sent to Settings → Platform → DNS Provider', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(url + '&dbprovider=1')
  await choosePlatform(page)
  const blocked = page.getByTestId('db-external-platform-blocked')
  await expect(blocked).toContainText('The platform database certificate is not enabled')
  await expect(blocked).toContainText('redeploying will not help')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  const link = blocked.getByRole('link', { name: 'Settings → Platform → DNS Provider → Enable the database certificate' })
  await expect(link).toHaveAttribute('href', /\/settings\/platform\?section=providers/)
})

test('certificate not enabled, non-admin member: told to contact a platform admin, no platform link', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(url + '&admin=0&dbprovider=1')
  await choosePlatform(page)
  const blocked = page.getByTestId('db-external-platform-blocked')
  await expect(blocked).toContainText('Ask a platform admin to enable the database certificate')
  await expect(blocked.getByRole('link')).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
})

test('certificate pending: issuing is shown and the save is held back', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(url + '&dbcert=pending&admin=0')
  await choosePlatform(page)
  const blocked = page.getByTestId('db-external-platform-blocked')
  await expect(blocked).toHaveAttribute('data-status', 'pending')
  await expect(blocked).toContainText('is being issued')
  await expect(blocked.getByRole('link')).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
})

test('certificate failed: the failure is shown, members are pointed at an admin', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(url + '&dbcert=failed&admin=0')
  await choosePlatform(page)
  const blocked = page.getByTestId('db-external-platform-blocked')
  await expect(blocked).toHaveAttribute('data-status', 'failed')
  await expect(blocked).toContainText('Issuing the platform database certificate failed')
  await expect(blocked).toContainText('Ask a platform admin')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
})

test('with the platform certificate ready: shows the platform host, DNS check, and no CA download', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(url + '&dbcert=issued')
  // Seed a platform default DNS provider in this same page (a navigation would reset the mock).
  await expect(page.getByTestId('db-external-tls')).toBeVisible()
  await page.evaluate(async () => {
    const path = '/src/lib/api.ts'
    const { api } = await import(/* @vite-ignore */ path)
    const saved = await api.setPlatformDNSProvider({ name: 'Default DNS', kind: 'cloudflare', token: 'default-token' })
    await api.setPlatformDefaultDNSProvider(saved.providers[0]!.id)
  })
  const tls = page.getByTestId('db-external-tls-issuer')
  await tls.getByRole('radio', { name: 'Platform wildcard certificate' }).click()
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await page.getByRole('button', { name: 'Save and recreate' }).click()
  const hosts = page.getByTestId('db-external-platform-hosts')
  await expect(hosts).toContainText('.db.preview.berth.example.com')
  await expect(page.getByTestId('db-external-ca')).toHaveCount(0)
  await hosts.getByRole('button', { name: 'Check DNS' }).click()
  const check = page.getByTestId('db-external-dns-check')
  await expect(check.getByRole('status')).toContainText('DNS points at the database node')
  await expect(check).toContainText('203.0.113.1')
})

test('switching back to self-signed restores the CA download', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(url + '&dbcert=issued')
  await expect(page.getByTestId('db-external-tls')).toBeVisible()
  await page.evaluate(async () => {
    const path = '/src/lib/api.ts'
    const { api } = await import(/* @vite-ignore */ path)
    const saved = await api.setPlatformDNSProvider({ name: 'Default DNS', kind: 'cloudflare', token: 'default-token' })
    await api.setPlatformDefaultDNSProvider(saved.providers[0]!.id)
  })
  const tls = page.getByTestId('db-external-tls-issuer')
  await tls.getByRole('radio', { name: 'Platform wildcard certificate' }).click()
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await page.getByRole('button', { name: 'Save and recreate' }).click()
  await expect(page.getByTestId('db-external-ca')).toHaveCount(0)
  // Switching back restores the self-signed certificate and its CA download.
  await tls.getByRole('radio', { name: 'Self-signed (default)' }).click()
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await page.getByRole('button', { name: 'Save and recreate' }).click()
  await expect(page.getByTestId('db-external-ca')).toBeVisible()
})

test('a legacy plaintext-publishing container shows a standing warning', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(url + '&legacyports=1')
  await expect(page.getByTestId('db-external-legacy-plaintext')).toContainText('still publishes port 5432 in plaintext')
})
