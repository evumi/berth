import { test, expect } from '@playwright/test'

// Database external access: the platform wildcard certificate source (DNS-PROVIDERS-AND-DB-
// TLS.md §4.1, §4.5). svc_pg (fixtures) is a Postgres database with external access support.
const url = '/o/org_harbor/services/svc_pg/connection?mock=in'

test('choosing the platform certificate without a platform default provider shows the specific reason', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(url)
  const tls = page.getByTestId('db-external-tls-issuer')
  await tls.getByRole('radio', { name: 'Platform wildcard certificate' }).click()
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await page.getByRole('button', { name: 'Save and recreate' }).click()
  await expect(page.getByTestId('db-external-tls')).toContainText('no platform default DNS provider is set')
  // Not accepted: no host or CA-less state is shown for a rejected switch.
  await expect(page.getByTestId('db-external-platform-hosts')).toHaveCount(0)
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

test('certificate_pending: the platform default provider is set but the wildcard certificate is not issued yet', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(url)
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
  await expect(page.getByTestId('db-external-tls')).toContainText('Waiting for the platform certificate to be issued')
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
