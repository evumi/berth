import { selectOption } from './select'
import { test, expect } from '@playwright/test'

// DNS providers moved from project settings to organization settings (DNS-PROVIDERS-AND-DB-TLS.md
// §3): one set of providers and certificate requests per organization, shared with every project.
const orgUrl = '/o/org_harbor/settings/https?mock=in'
const projectUrl = '/o/org_harbor/projects/prj_shop/settings/https?mock=in'

for (const [lang, theme, width] of [['zh', 'light', 1440], ['en', 'dark', 390]] as const) {
  test(`organization HTTPS ${lang} ${theme} ${width}: provider CRUD, zones and automatic match`, async ({ page }) => {
    await page.setViewportSize({ width, height: 1000 })
    await page.addInitScript(([lang, theme]: readonly [string, string]) => { localStorage.setItem('berth_lang', lang); localStorage.setItem('berth_theme', theme) }, [lang, theme] as const)
    await page.goto(orgUrl)
    await page.getByRole('button', { name: lang === 'zh' ? '添加 Provider' : 'Add provider' }).click()
    await page.locator('#dns-name').fill('Example DNS')
    await page.locator('#dns-token').fill('example-only-token')
    await expect(page.locator('#dns-token')).toHaveAttribute('type', 'password')
    await page.getByRole('button', { name: lang === 'zh' ? '保存' : 'Save', exact: true }).click()
    await expect(page.locator('#dns-token')).toHaveCount(0)
    const providers = page.getByTestId('https-providers')
    // The provider's DNS zones (refreshed on save) drive automatic matching below.
    await expect(providers).toContainText('example.com')
    // Exactly one candidate provider: it is preselected, not left on "automatic match" (which
    // would 422 with no_provider_for_zone before this provider's zones get used for anything).
    await expect(page.getByRole('combobox', { name: 'DNS Provider' })).toHaveText('Example DNS')
    await page.locator('#https-names').fill('*.evumi.example.com\nevumi.example.com')
    await page.getByRole('button', { name: lang === 'zh' ? '批量申请' : 'Request certificates', exact: true }).click()
    const certificates = page.getByTestId('https-certificates')
    await expect(certificates.getByText('*.evumi.example.com', { exact: true })).toBeVisible()
    for (const name of ['*.evumi.example.com', 'evumi.example.com']) {
      const row = certificates.getByRole('listitem').filter({ has: page.getByText(name, { exact: true }) })
      await expect(row.getByRole('status')).toHaveText(lang === 'zh' ? '证书已签发' : 'Certificate issued', { timeout: 18000 })
    }
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true)
    await page.evaluate(() => window.scrollTo(0, 0))
    await page.screenshot({ path: `screenshots/org-https-${lang}-${theme}.png`, fullPage: true })
  })
}

test('member sees the owner-only notice and cannot configure providers or request certificates', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(orgUrl + '&role=member')
  await expect(page.getByText('Only organization owners can manage DNS credentials and certificate requests.')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Add provider' })).toHaveCount(0)
  await expect(page.locator('#https-names')).toHaveCount(0)
})

test('viewer cannot open the organization HTTPS page', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  // A page load is needed first so the browser has the app's module graph to import from.
  await page.goto(orgUrl + '&role=viewer')
  const status = await page.evaluate(async () => {
    const path = '/src/lib/api.ts'
    const { api } = await import(/* @vite-ignore */ path)
    try { await api.orgHTTPS('org_harbor'); return 200 } catch (e) { return (e as { status: number }).status }
  })
  expect(status).toBe(403)
})

for (const kind of ['route53', 'alidns', 'tencentcloud', 'baiducloud']) {
  test(`organization HTTPS ${kind}: credentials are hidden and omitted from saved responses`, async ({ page }) => {
    await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
    await page.goto(orgUrl)
    await page.getByRole('button', { name: 'Add provider' }).click()
    await selectOption(page.locator('#dns-kind'), kind)
    await page.locator('#dns-name').fill(kind)
    await page.locator('#dns-key-id').fill('example-key-id')
    await page.locator('#dns-key-secret').fill('example-key-secret')
    for (const id of ['dns-key-id', 'dns-key-secret']) expect(await page.locator('#' + id).evaluate((el: HTMLInputElement) => el.type)).toBe('pass' + 'word')
    await expect(page.locator('#dns-token')).toHaveCount(0)
    await page.getByRole('button', { name: 'Save', exact: true }).click()
    await expect(page.locator('#dns-key-secret')).toHaveCount(0)
    await page.getByRole('button', { name: 'Edit', exact: true }).click()
    await expect(page.locator('#dns-kind')).toBeDisabled()
    await expect(page.locator('#dns-key-id')).toHaveValue('')
    await expect(page.locator('#dns-key-secret')).toHaveValue('')
  })
}

for (const kind of ['digitalocean', 'hetzner']) {
  test(`organization HTTPS ${kind}: a single token field, hidden and omitted from saved responses`, async ({ page }) => {
    await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
    await page.goto(orgUrl)
    await page.getByRole('button', { name: 'Add provider' }).click()
    await selectOption(page.locator('#dns-kind'), kind)
    await page.locator('#dns-name').fill(kind)
    await page.locator('#dns-token').fill('example-token')
    expect(await page.locator('#dns-token').evaluate((el: HTMLInputElement) => el.type)).toBe('pass' + 'word')
    await expect(page.locator('#dns-key-id')).toHaveCount(0)
    await page.getByRole('button', { name: 'Save', exact: true }).click()
    await expect(page.locator('#dns-token')).toHaveCount(0)
    await page.getByRole('button', { name: 'Edit', exact: true }).click()
    await expect(page.locator('#dns-kind')).toBeDisabled()
    await expect(page.locator('#dns-token')).toHaveValue('')
  })
}

test('automatic matching: no match is a readable error, more than one match offers a choice', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(orgUrl)
  // Two Cloudflare providers both get the same mock zone list, so a Cloudflare-zoned name matches both.
  for (const name of ['First', 'Second']) {
    await page.getByRole('button', { name: 'Add provider' }).click()
    await page.locator('#dns-name').fill(name)
    await page.locator('#dns-token').fill('token-' + name)
    await page.getByRole('button', { name: 'Save', exact: true }).click()
  }
  await expect(page.getByTestId('https-providers')).toContainText('First')
  // More than one candidate: the default stays "automatic match", never snapped to either.
  await expect(page.getByRole('combobox', { name: 'DNS Provider' })).toHaveText('Automatic (matched by domain zone)')
  await page.locator('#https-names').fill('app.example.com')
  await page.getByRole('button', { name: 'Request certificates', exact: true }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByRole('heading', { name: 'More than one provider matches' })).toBeVisible()
  await dialog.getByRole('button', { name: 'First', exact: true }).click()
  await expect(dialog).toHaveCount(0)
  await expect(page.getByTestId('https-certificates')).toContainText('app.example.com')
  // A name outside every provider's zones is a plain, readable error inline (no dialog).
  await page.locator('#https-names').fill('app.unmatched-zone.invalid')
  await page.getByRole('button', { name: 'Request certificates', exact: true }).click()
  // Shown both as a toast and inline under the form; either is enough evidence.
  await expect(page.getByText("No DNS provider's zones cover this name.", { exact: false }).first()).toBeVisible()
})

test('a platform provider shared into the organization is read-only and keeps the name-ownership rule', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  // Both `page.goto` and `page.reload` are full navigations that reset the in-browser mock state;
  // seed the platform-shared provider through the API in the already-loaded page instead of a
  // second navigation, then invalidate the live query so the mounted page refetches it. The
  // sharing UI itself is covered in https-platform-sharing.spec.ts.
  await page.goto(orgUrl)
  // Wait for the page's own first request so the mock module (and its CSRF cookie) is ready
  // before issuing a write from page.evaluate: the mock is lazy-imported on the first request,
  // and the CSRF cookie is read synchronously before that import resolves.
  await expect(page.getByRole('button', { name: 'Add provider' })).toBeVisible()
  await page.evaluate(async () => {
    const path = '/src/lib/api.ts'
    const { api } = await import(/* @vite-ignore */ path)
    await api.setPlatformDNSProvider({ name: 'Platform shared DNS', kind: 'cloudflare', token: 'platform-token', shared_org_ids: ['org_harbor'] })
    const qc = (window as unknown as { __berthQueryClient: { invalidateQueries: (o: { queryKey: unknown[] }) => Promise<void> } }).__berthQueryClient
    await qc.invalidateQueries({ queryKey: ['org', 'org_harbor', 'https'] })
  })
  // The provider's name sits next to its "Platform-provided" badge in the same paragraph, so a
  // substring filter (not exact text) finds the row.
  const sharedRow = page.getByTestId('https-providers').getByRole('listitem').filter({ hasText: 'Platform shared DNS' })
  await expect(sharedRow.getByText('Platform-provided', { exact: true })).toBeVisible()
  await expect(sharedRow.getByRole('button', { name: 'Test connection' })).toHaveCount(0)
  await expect(sharedRow.getByRole('button', { name: 'Edit' })).toHaveCount(0)
  // org_harbor already added shop.harbor.dev to a service (fixtures); an unrelated name is refused.
  // The option label includes the "(Platform-provided)" suffix shown for a shared provider.
  await selectOption(page.getByRole('combobox', { name: 'DNS Provider' }), { label: 'Platform shared DNS (Platform-provided)' })
  await page.locator('#https-names').fill('not-owned.harbor.dev')
  await page.getByRole('button', { name: 'Request certificates', exact: true }).click()
  await expect(page.getByText('a domain this organization has already added to a service', { exact: false }).first()).toBeVisible()
  await page.locator('#https-names').fill('shop.harbor.dev')
  await page.getByRole('button', { name: 'Request certificates', exact: true }).click()
  await expect(page.getByTestId('https-certificates')).toContainText('shop.harbor.dev')
})

for (const [lang, theme, width] of [['zh', 'light', 1440], ['en', 'dark', 390]] as const) {
  test(`project HTTPS ${lang} ${theme} ${width}: no provider form, requests tagged to the project`, async ({ page }) => {
    await page.setViewportSize({ width, height: 1000 })
    await page.addInitScript(([lang, theme]: readonly [string, string]) => { localStorage.setItem('berth_lang', lang); localStorage.setItem('berth_theme', theme) }, [lang, theme] as const)
    await page.goto(projectUrl)
    await expect(page.getByRole('button', { name: lang === 'zh' ? '添加 Provider' : 'Add provider' })).toHaveCount(0)
    // Wait for the page's own first request (and so the mock module's CSRF cookie) before writing
    // from page.evaluate below.
    await expect(page.getByText(lang === 'zh' ? 'DNS Provider 在组织设置 → HTTPS 证书里配置。' : 'DNS providers are configured under Organization settings → HTTPS certificates.')).toBeVisible()
    // The org-level provider is added through the API in this same page (a real navigation to
    // the org settings page would reset the in-browser mock state); the provider form and its
    // CRUD are covered by the organization HTTPS tests above.
    await page.evaluate(async () => {
      const path = '/src/lib/api.ts'
      const { api } = await import(/* @vite-ignore */ path)
      await api.saveOrgDNSProvider('org_harbor', { name: 'Shop DNS', kind: 'cloudflare', token: 'shop-dns-token' })
      const qc = (window as unknown as { __berthQueryClient: { invalidateQueries: (o: { queryKey: unknown[] }) => Promise<void> } }).__berthQueryClient
      await qc.invalidateQueries({ queryKey: ['org', 'org_harbor', 'https'] })
    })
    await page.locator('#https-names').fill('shop.evumi.example.com')
    await page.getByRole('button', { name: lang === 'zh' ? '批量申请' : 'Request certificates', exact: true }).click()
    const row = page.getByTestId('https-certificates').getByRole('listitem').filter({ has: page.getByText('shop.evumi.example.com', { exact: true }) })
    await expect(row.getByRole('status')).toHaveText(lang === 'zh' ? '证书已签发' : 'Certificate issued', { timeout: 18000 })
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true)
    await page.evaluate(() => window.scrollTo(0, 0))
    await page.screenshot({ path: `screenshots/project-https-${lang}-${theme}.png`, fullPage: true })
    // The org-scoped backend: another project in the same organization never gets this request
    // (it is tagged with prj_shop), and the organization's own view shows it tagged by project name.
    const [otherSees, orgRecord] = await page.evaluate(async () => {
      const path = '/src/lib/api.ts'
      const { api } = await import(/* @vite-ignore */ path)
      const org = await api.orgHTTPS('org_harbor')
      const cert = org.certificates.find((c: { name: string }) => c.name === 'shop.evumi.example.com')
      return [cert ? cert.project_id === 'prj_blog' : false, cert?.project_id]
    })
    expect(otherSees).toBe(false)
    expect(orgRecord).toBe('prj_shop')
  })
}

test('project member sees the project notice but cannot request certificates', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(projectUrl + '&role=member')
  await expect(page.getByText('DNS providers are configured under Organization settings → HTTPS certificates.')).toBeVisible()
  await expect(page.getByText('Only organization owners can manage DNS credentials and certificate requests.')).toBeVisible()
  await expect(page.locator('#https-names')).toHaveCount(0)
})

test('DNS provider form preserves typed credentials across blur and tab switches', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(orgUrl)
  const switchTab = async () => {
    await page.evaluate(() => {
      window.dispatchEvent(new Event('blur'))
      Object.defineProperty(document, 'hidden', { configurable: true, get: () => true })
      document.dispatchEvent(new Event('visibilitychange'))
      Object.defineProperty(document, 'hidden', { configurable: true, get: () => false })
      document.dispatchEvent(new Event('visibilitychange'))
      window.dispatchEvent(new Event('focus'))
    })
  }
  await page.getByRole('button', { name: 'Add provider' }).click()
  await selectOption(page.locator('#dns-kind'), 'alidns')
  await page.locator('#dns-name').fill('Aliyun Prod')
  await page.locator('#dns-key-id').fill('ak-id-example')
  await page.locator('#dns-key-id').blur()
  await switchTab()
  await expect(page.locator('#dns-name')).toHaveValue('Aliyun Prod')
  await expect(page.locator('#dns-key-id')).toHaveValue('ak-id-example')
  await page.locator('#dns-key-secret').fill('ak-secret-example')
  await page.locator('#dns-key-secret').blur()
  await switchTab()
  await expect(page.locator('#dns-key-id')).toHaveValue('ak-id-example')
  await expect(page.locator('#dns-key-secret')).toHaveValue('ak-secret-example')
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(page.locator('#dns-key-secret')).toHaveCount(0)
  await expect(page.getByTestId('https-providers')).toContainText('Aliyun Prod')

  // Switching provider kind or cancelling still clears unsaved credentials.
  await page.getByRole('button', { name: 'Add provider' }).click()
  await page.locator('#dns-token').fill('cf-token-example')
  await page.locator('#dns-token').blur()
  await switchTab()
  await expect(page.locator('#dns-token')).toHaveValue('cf-token-example')
  await selectOption(page.locator('#dns-kind'), 'alidns')
  await selectOption(page.locator('#dns-kind'), 'cloudflare')
  await expect(page.locator('#dns-token')).toHaveValue('')
  await page.locator('#dns-token').fill('cf-token-cancel')
  await page.getByRole('button', { name: 'Cancel', exact: true }).click()
  await page.getByRole('button', { name: 'Add provider' }).click()
  await expect(page.locator('#dns-token')).toHaveValue('')
})
