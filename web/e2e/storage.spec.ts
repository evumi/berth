import { test, expect, type Page } from '@playwright/test'
import { mkdtemp, mkdir, writeFile, rm } from 'node:fs/promises'
import { join } from 'node:path'
import { tmpdir } from 'node:os'
import { zh } from '../src/i18n/zh'
import { en } from '../src/i18n/en'

const PAGE = '/o/org_harbor/projects/prj_shop/storage'
const S = zh.storage
type Request = { method: string; path: string; body: any }
async function requests(page: Page): Promise<Request[]> { return page.evaluate(() => (window as unknown as { __berthMock: { requests: Request[] } }).__berthMock.requests) }
async function lastRequest(page: Page, method: string, suffix: RegExp): Promise<Request> {
  let result: Request | undefined
  await expect.poll(async () => { result = (await requests(page)).filter((r) => r.method === method && suffix.test(r.path)).at(-1); return !!result }).toBe(true)
  return result!
}
async function fit(page: Page) { expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(0) }

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => { localStorage.setItem('berth_theme', 'light'); localStorage.setItem('berth_lang', 'zh') })
})

test('storage is opt-in, attaches only with explicit credentials, and disable keeps bucket data', async ({ page }) => {
  await page.goto(`${PAGE}?storage=off`)
  await expect(page.getByText(S.setupHint)).toBeVisible()
  expect((await requests(page)).filter((r) => r.method === 'PUT' && r.path.endsWith('/storage'))).toHaveLength(0)
  await page.getByLabel(S.mode).selectOption('attached')
  await page.getByRole('combobox', { name: S.service, exact: true }).selectOption('svc_vaults3')
  await page.getByLabel(S.accessKey).fill('example-admin-key')
  await page.getByLabel(S.secretKey).fill('example-test-secret')
  await page.getByRole('button', { name: S.enable }).click()
  const setup = await lastRequest(page, 'PUT', /\/storage$/)
  expect(setup.body).toEqual({ enabled: true, mode: 'attached', service_id: 'svc_vaults3', access_key: 'example-admin-key', secret_key: 'example-test-secret' })
  await page.getByRole('button', { name: S.createBucket }).click()
  await page.getByLabel(S.bucketName).fill('project-files')
  await page.getByRole('dialog').getByRole('button', { name: zh.common.create }).click()
  await expect(page.getByRole('combobox', { name: S.bucket, exact: true })).toHaveText(/project-files/)
  await page.getByRole('button', { name: S.disable }).click()
  await expect(page.getByRole('dialog')).toContainText(S.retained)
  await page.getByRole('dialog').getByRole('button', { name: S.disable }).click()
  await expect(page.getByText(S.status.disabled)).toBeVisible()
  await expect(page.getByLabel(S.accessKey)).toHaveValue('')
  await expect(page.getByLabel(S.secretKey)).toHaveValue('')
  await page.getByLabel(S.accessKey).fill('replacement-admin-key')
  await expect(page.getByLabel(S.secretKey)).toHaveAttribute('required', '')
  await page.getByLabel(S.secretKey).fill('replacement-admin-secret')
  await page.getByRole('button', { name: S.retry }).click()
  await expect(page.getByRole('combobox', { name: S.bucket, exact: true })).toHaveText(/project-files/)
  expect((await lastRequest(page, 'PUT', /\/storage$/)).body).toEqual({ enabled: true, access_key: 'replacement-admin-key', secret_key: 'replacement-admin-secret' })
  await expect(page.getByLabel(S.secretKey)).toHaveCount(0)
  await page.getByRole('button', { name: S.disable }).click()
  await page.getByRole('dialog').getByRole('button', { name: S.disable }).click()
  await page.getByRole('button', { name: S.retry }).click()
  await expect(page.getByRole('combobox', { name: S.bucket, exact: true })).toHaveText(/project-files/)
  expect((await lastRequest(page, 'PUT', /\/storage$/)).body).toEqual({ enabled: true })
})

test('files preserve keys, paginate by prefix, upload, preview and delete with confirmation', async ({ page }) => {
  await page.route('**/objects/content?**', (route) => route.fulfill({ contentType: 'image/png', body: Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a/1sAAAAASUVORK5CYII=', 'base64') }))
  await page.goto(PAGE)
  await page.getByRole('button', { name: 'reports/', exact: true }).click()
  await expect(page.getByText('reports/report-100.txt', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: S.more }).click()
  await expect(page.getByText('reports/report-105.txt', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: S.up }).click()
  await page.getByRole('button', { name: `${S.preview} photo.png`, exact: true }).click()
  await expect(page.getByRole('dialog').getByRole('img')).toBeVisible()
  await page.keyboard.press('Escape')
  await page.getByRole('button', { name: S.upload, exact: true }).click()
  await page.getByRole('dialog').getByLabel(S.file, { exact: true }).setInputFiles({ name: 'a + #?.txt', mimeType: 'text/plain', buffer: Buffer.from('test') })
  await page.getByRole('dialog').getByRole('button', { name: S.upload }).click()
  await expect(page.getByText('a + #?.txt', { exact: true })).toBeVisible()
  const uploaded = await lastRequest(page, 'PUT', /\/objects\/content$/)
  expect(uploaded.body).toEqual({ key: 'a + #?.txt', size: 4, type: 'text/plain', overwrite: false })
  expect((await requests(page)).filter((r) => r.path.endsWith('/presign'))).toHaveLength(0)
  await page.getByRole('button', { name: `${zh.common.delete} a + #?.txt`, exact: true }).click()
  await page.getByRole('dialog').getByRole('button', { name: zh.common.delete }).click()
  expect((await lastRequest(page, 'POST', /\/objects\/delete$/)).body).toEqual({ keys: ['a + #?.txt'] })
  await expect(page.getByText('a + #?.txt', { exact: true })).toHaveCount(0)
  await page.getByRole('combobox', { name: /环境|Environment/, exact: true }).selectOption('env_shop_pr42')
  await expect(page.getByText(S.noBuckets)).toBeVisible()
})

test('CORS includes exposed headers, public access is explicit and API domains cannot be deleted', async ({ page }) => {
  await page.goto(PAGE)
  await page.getByRole('tab', { name: S.tabs.settings, exact: true }).click()
  await expect(page.getByText(S.defaultDomain, { exact: true })).toBeVisible()
  await expect(page.getByRole('button', { name: `${zh.common.delete} s3-shop.example.com` })).toHaveCount(0)
  await page.getByRole('button', { name: S.corsPreset }).click()
  await page.getByRole('button', { name: zh.common.save, exact: true }).click()
  const saved = await lastRequest(page, 'PATCH', /\/buckets\/[^/]+$/)
  expect(saved.body.cors[0].ExposeHeaders).toEqual(['ETag'])
  expect(saved.body.cors[0].AllowedMethods).toContain('PUT')
  await page.getByRole('switch', { name: S.public }).click()
  await expect(page.getByRole('dialog', { name: S.publicTitle })).toBeVisible()
  await page.getByRole('dialog').getByRole('button', { name: S.publicConfirm }).click()
  await expect(page.getByRole('switch', { name: S.public })).toBeChecked()
  await page.getByLabel(S.domain, { exact: true }).fill('files.example.com')
  await page.getByRole('button', { name: S.addDomain }).click()
  await expect(page.getByText('files.example.com', { exact: true })).toBeVisible()
})

test('application binding uses scoped permissions and standard S3 examples', async ({ page }) => {
  await page.goto(PAGE)
  await page.getByRole('tab', { name: S.tabs.connect }).click()
  await page.getByRole('combobox', { name: S.service, exact: true }).selectOption('svc_api')
  await expect(page.getByLabel(S.permission)).toHaveValue('read')
  await page.getByLabel(S.permission).selectOption('write')
  await page.getByRole('button', { name: S.bind, exact: true }).click()
  expect((await lastRequest(page, 'POST', /\/bindings$/)).body).toMatchObject({ service_id: 'svc_api', permission: 'write', bucket: 'bucket_env_shop_prod' })
  await expect(page.getByTestId('storage-connections')).toContainText(S.redeploy)
  await page.getByRole('tab', { name: '文档', exact: true }).click()
  await expect(page.getByTestId('storage-snippet')).toContainText('forcePathStyle: true')
  await expect(page.locator('[data-code-block="bash"]').filter({ has: page.getByTestId('storage-install') })).toHaveCount(1)
  await expect(page.getByTestId('storage-install').locator('span[style]')).not.toHaveCount(0)
  for (const name of ['Bun', 'Python', 'Go', 'Browser']) {
    await page.getByRole('radio', { name, exact: true }).click()
    await expect(page.getByTestId('storage-snippet')).toContainText('BERTH_S3_ENDPOINT')
  }
  await expect(page.getByTestId('storage-snippet')).toContainText('getSignedUrl')
})

test('sync selects another node, filters source prefix and retains target data on removal', async ({ page }) => {
  await page.goto(PAGE)
  await page.getByRole('tab', { name: S.tabs.replicas }).click()
  await page.getByRole('button', { name: S.addReplica }).click()
  await expect(page.getByLabel(S.node, { exact: true }).locator('option[value="node_tokyo1"]')).toHaveCount(0)
  await page.getByLabel(S.target, { exact: true }).selectOption('s3')
  await page.getByLabel(S.endpoint).fill('https://account.r2.cloudflarestorage.com')
  await page.getByLabel(S.targetBucket).fill('berth-backup')
  await page.getByLabel(S.targetPrefix).fill('uploads/')
  await page.getByLabel(S.accessKey).fill('target-key')
  await page.getByLabel(S.secretKey).fill('target-secret')
  await page.getByRole('dialog').getByRole('button', { name: zh.common.create }).click()
  const target = await lastRequest(page, 'POST', /\/replicas$/)
  expect(target.body).toMatchObject({ mode: 's3', prefix: 'uploads/', bucket: 'berth-backup', interval_seconds: 300 })
  expect(target.body).not.toHaveProperty('delete')
  await page.getByRole('button', { name: S.sync, exact: true }).click()
  await lastRequest(page, 'POST', /\/sync$/)
  await page.getByTestId('storage-replicas').getByRole('button', { name: zh.common.delete, exact: true }).click()
  await expect(page.getByRole('dialog')).toContainText(S.removeReplicaHint)
  await page.getByRole('dialog').getByRole('button', { name: zh.common.delete }).click()
  await expect(page.getByText(S.noReplicas)).toBeVisible()
})

test('viewers see metadata without file contents or mutation controls', async ({ page }) => {
  await page.goto(`${PAGE}?role=viewer`)
  await expect(page.getByText('hello.txt', { exact: true })).toBeVisible()
  await expect(page.getByText(S.readonly)).toBeVisible()
  await expect(page.getByRole('button', { name: S.upload })).toHaveCount(0)
  await expect(page.getByRole('button', { name: /下载 hello/ })).toHaveCount(0)
  await page.getByRole('button', { name: S.manageEndpointDomains, exact: true }).click()
  const domains = page.getByTestId('storage-endpoint-domains')
  await expect(domains.getByText('s3.harbor.preview.example.com', { exact: true })).toBeVisible()
  await expect(domains.getByRole('button', { name: S.addDomain })).toHaveCount(0)
  await expect(domains.getByRole('button', { name: zh.panelDomain.checkDns })).toHaveCount(0)
  await expect(domains.getByRole('button', { name: S.useEndpoint })).toHaveCount(0)
  await page.keyboard.press('Escape')
  await page.getByRole('tab', { name: S.tabs.settings, exact: true }).click()
  await expect(page.getByRole('switch', { name: S.public })).toBeDisabled()
  await expect(page.getByRole('button', { name: zh.common.save, exact: true })).toHaveCount(0)
})

for (const scenario of [
  { lang: 'zh', theme: 'light', width: 1440 },
  { lang: 'en', theme: 'dark', width: 1440 },
  { lang: 'zh', theme: 'dark', width: 390 },
  { lang: 'en', theme: 'light', width: 390 },
] as const) {
  test(`S3 endpoint domains ${scenario.lang} ${scenario.theme} ${scenario.width}: certificate polling, DNS, primary selection and safe removal`, async ({ page }, testInfo) => {
    const { lang, theme, width } = scenario
    const t = lang === 'zh' ? zh : en
    const copy = t.storage
    const hostname = 's3-files-production.custom-application.example.com'
    const defaultHost = 's3.harbor.preview.example.com'
    await page.setViewportSize({ width, height: 1000 })
    await page.addInitScript(({ lang, theme }) => { localStorage.setItem('berth_lang', lang); localStorage.setItem('berth_theme', theme) }, { lang, theme })
    await page.goto(PAGE)
    const toggle = page.getByRole('button', { name: copy.manageEndpointDomains, exact: true })
    await expect(toggle).toHaveAttribute('aria-expanded', 'false')
    await toggle.click()
    await expect(page.getByRole('dialog', { name: copy.endpointDomains, exact: true })).toBeVisible()
    const domains = page.getByTestId('storage-endpoint-domains')
    const defaultRow = domains.getByRole('listitem').filter({ has: page.getByText(defaultHost, { exact: true }) })
    await expect(defaultRow.getByText(copy.primaryEndpoint, { exact: true })).toBeVisible()
    await expect(defaultRow.getByRole('button', { name: `${t.common.delete} ${defaultHost}`, exact: true })).toHaveCount(0)
    await expect(domains.getByRole('link', { name: t.projectHTTPS.title, exact: true })).toHaveAttribute('href', '/o/org_harbor/projects/prj_shop/settings/https')

    await domains.getByLabel(copy.domain, { exact: true }).fill('not a hostname')
    await expect(domains.getByRole('button', { name: copy.addDomain, exact: true })).toBeDisabled()
    await domains.getByLabel(copy.domain, { exact: true }).fill(hostname.toUpperCase())
    await domains.getByRole('button', { name: copy.addDomain, exact: true }).click()
    expect((await lastRequest(page, 'POST', /\/storage\/domains$/)).body).toEqual({ hostname, kind: 'endpoint' })
    const customRow = domains.getByRole('listitem').filter({ has: page.getByText(hostname, { exact: true }) })
    await expect(customRow.getByText(t.certStatus.pending, { exact: true })).toBeVisible()
    const select = customRow.getByRole('button', { name: copy.useEndpoint, exact: true })
    await expect(select).toBeDisabled()
    await customRow.getByRole('button', { name: t.panelDomain.checkDns, exact: true }).click()
    const dns = await lastRequest(page, 'POST', /\/storage\/domains\/[^/]+\/dns-check$/)
    const domainID = dns.path.split('/').at(-2)!
    await expect(customRow.getByText('DNS points to the ingress.', { exact: true })).toBeVisible()
    await expect(customRow.getByText('203.0.113.10', { exact: true })).toHaveCount(2)
    // The mock issues the certificate asynchronously. No reload or manual refetch is used.
    await expect(select).toBeEnabled({ timeout: 10_000 })
    await expect(customRow.getByText(t.certStatus.issued, { exact: true })).toBeVisible()
    await select.click()
    expect((await lastRequest(page, 'PUT', /\/storage\/endpoint$/)).body).toEqual({ domain_id: domainID })
    await expect(customRow.getByText(copy.primaryEndpoint, { exact: true })).toBeVisible()
    await expect(customRow.getByRole('button', { name: `${t.common.delete} ${hostname}`, exact: true })).toHaveCount(0)
    await expect(defaultRow.getByRole('button', { name: `${t.common.delete} ${defaultHost}`, exact: true })).toHaveCount(0)
    await fit(page)
    for (const button of await domains.getByRole('button').all()) {
      const box = await button.boundingBox()
      if (box) expect(box.x >= 0 && box.x + box.width <= width).toBe(true)
    }
    await domains.screenshot({ path: testInfo.outputPath('endpoint-domains.png') })

    await page.keyboard.press('Escape')
    await expect(toggle).toBeFocused()
    await page.getByRole('tab', { name: copy.tabs.connect, exact: true }).click()
    await expect(page.getByTestId('storage-connections').getByText(`https://${hostname}`, { exact: true })).toBeVisible()
    await page.getByRole('tab', { name: lang === 'zh' ? '文档' : 'Documentation', exact: true }).click()
    await page.getByRole('radio', { name: 'Bun', exact: true }).click()
    await expect(page.getByTestId('storage-snippet')).toContainText("import { S3Client } from 'bun'")
    await expect(page.getByTestId('storage-snippet')).toContainText('virtualHostedStyle: false')
    await expect(page.getByText(/(?:npm install|bun add) @aws-sdk/)).toHaveCount(0)

    await toggle.click()
    await defaultRow.getByRole('button', { name: copy.useEndpoint, exact: true }).click()
    await expect(defaultRow.getByText(copy.primaryEndpoint, { exact: true })).toBeVisible()
    const remove = customRow.getByRole('button', { name: `${t.common.delete} ${hostname}`, exact: true })
    await remove.click()
    await expect(page.getByRole('dialog').last()).toContainText(copy.endpointRemoveHint)
    await page.keyboard.press('Escape')
    expect((await requests(page)).filter((r) => r.method === 'DELETE' && r.path.endsWith(`/domains/${domainID}`))).toHaveLength(0)
    await remove.click()
    await page.getByRole('dialog').last().getByRole('button', { name: t.common.delete, exact: true }).click()
    await expect(customRow).toHaveCount(0)
    expect((await lastRequest(page, 'DELETE', /\/storage\/domains\/[^/]+$/)).path.endsWith(`/domains/${domainID}`)).toBe(true)
    await page.keyboard.press('Escape')
    await page.getByRole('tab', { name: copy.tabs.files, exact: true }).click()
    await expect(page.getByText('hello.txt', { exact: true })).toBeVisible()
    await expect(domains).toHaveCount(0)
    await fit(page)
  })
}

for (const lang of ['zh', 'en'] as const) for (const theme of ['light', 'dark'] as const) {
  test(`phone ${lang} ${theme}: all storage views fit and controls remain keyboard accessible`, async ({ page }, testInfo) => {
    await page.setViewportSize({ width: 390, height: 844 })
    await page.addInitScript(({ lang, theme }) => { localStorage.setItem('berth_lang', lang); localStorage.setItem('berth_theme', theme) }, { lang, theme })
    const copy = lang === 'zh' ? zh.storage : en.storage
    await page.goto(PAGE)
    await expect(page.getByTestId('storage-files')).toBeVisible()
    await fit(page)
    await page.screenshot({ path: testInfo.outputPath('files.png'), fullPage: true })
    for (const tab of ['connect', 'settings', 'replicas'] as const) {
      await page.getByRole('tab', { name: copy.tabs[tab], exact: true }).click()
      await fit(page)
      if (tab === 'settings') await page.screenshot({ path: testInfo.outputPath('settings.png'), fullPage: true })
    }
    await page.getByRole('button', { name: copy.addReplica }).focus()
    await page.keyboard.press('Enter')
    await expect(page.getByRole('dialog')).toBeVisible()
    await page.keyboard.press('Escape')
    await expect(page.getByRole('button', { name: copy.addReplica })).toBeFocused()
  })
}


test('creates an empty folder and uploads a directory with its relative paths under strict CSP', async ({ page }, testInfo) => {
  const root = await mkdtemp(join(tmpdir(), 'berth-storage-folder-'))
  const directory = join(root, '素材')
  const violations: string[] = []
  page.on('console', (message) => {
    if (message.type() !== 'error' || !message.text().includes('Content Security Policy')) return
    // The dev server's HMR socket is outside connect-src 'self'; keep the policy strict
    // and ignore only that Vite diagnostic, never an application's CSP violation.
    if (new URL(message.location().url || 'about:blank').pathname === '/@vite/client'
      && /^Connecting to 'wss?:\/\/(?:localhost|127\.0\.0\.1):\d+\/\?token=/.test(message.text())) return
    violations.push(message.text())
  })
  await page.route('**/o/org_harbor/projects/prj_shop/storage', async (route) => {
    const response = await route.fetch()
    await route.fulfill({ response, headers: { ...response.headers(), 'content-security-policy': "connect-src 'self'; img-src 'self' data:" } })
  })
  try {
    await mkdir(join(directory, '子目录'), { recursive: true })
    await writeFile(join(directory, '中文 + #?.svg'), '<svg />')
    await writeFile(join(directory, '子目录', 'notes.txt'), 'nested')
    await page.goto(PAGE)
    await page.getByRole('button', { name: S.createFolder, exact: true }).click()
    await page.getByLabel(S.folderName).fill('资料 + #')
    await page.getByRole('dialog').getByRole('button', { name: zh.common.create, exact: true }).click()
    await expect(page.getByRole('dialog')).toHaveCount(0)
    expect((await lastRequest(page, 'PUT', /\/objects\/content$/)).body).toMatchObject({ key: '资料 + #/', size: 0 })
    await expect(page.getByText(S.empty, { exact: true })).toBeVisible()
    await page.getByRole('button', { name: S.uploadFolder, exact: true }).click()
    await page.getByRole('dialog').getByLabel(S.file, { exact: true }).setInputFiles(directory)
    await expect(page.getByRole('dialog')).toContainText('资料 + #/素材/子目录/notes.txt')
    await page.screenshot({ path: testInfo.outputPath('folder-upload-desktop.png'), animations: 'disabled' })
    await page.setViewportSize({ width: 390, height: 844 })
    await fit(page)
    await page.screenshot({ path: testInfo.outputPath('folder-upload-mobile.png'), animations: 'disabled' })
    await page.setViewportSize({ width: 1440, height: 1000 })
    await page.getByRole('dialog').getByRole('button', { name: S.upload, exact: true }).click()
    await expect(page.getByRole('dialog')).toHaveCount(0)
    const uploads = (await requests(page)).filter((r) => r.method === 'PUT' && r.path.endsWith('/objects/content'))
    expect(uploads.map((r) => r.body.key).sort()).toEqual(['资料 + #/', '资料 + #/素材/中文 + #?.svg', '资料 + #/素材/子目录/notes.txt'].sort())
    await page.getByRole('button', { name: '资料 + #/素材/', exact: true }).click()
    await expect(page.getByText('资料 + #/素材/中文 + #?.svg', { exact: true })).toBeVisible()
    await fit(page)
    expect(violations).toEqual([])
  } finally { await rm(root, { recursive: true, force: true }) }
})

test('batch retry skips successful objects and overwrite requires explicit choice', async ({ page }) => {
  await page.goto(`${PAGE}?upload=partial`)
  await page.getByRole('button', { name: S.upload, exact: true }).click()
  await page.getByRole('dialog').getByLabel(S.file, { exact: true }).setInputFiles([
    { name: 'ok.txt', mimeType: 'text/plain', buffer: Buffer.from('ok') },
    { name: 'fail.txt', mimeType: 'text/plain', buffer: Buffer.from('fail') },
  ])
  const dialog = page.getByRole('dialog')
  await dialog.getByRole('button', { name: S.upload, exact: true }).click()
  await expect(dialog).toContainText(S.uploadProgress(1, 2))
  await dialog.getByRole('button', { name: S.retryFailed, exact: true }).click()
  await expect(dialog.getByRole('button', { name: S.retryFailed, exact: true })).toBeEnabled()
  let uploads = (await requests(page)).filter((r) => r.method === 'PUT' && r.path.endsWith('/objects/content'))
  expect(uploads.filter((r) => r.body.key === 'ok.txt')).toHaveLength(1)
  expect(uploads.filter((r) => r.body.key === 'fail.txt')).toHaveLength(2)
  await dialog.getByRole('button', { name: zh.common.cancel, exact: true }).click()
  await page.getByRole('button', { name: S.upload, exact: true }).click()
  await page.getByRole('dialog').getByLabel(S.file, { exact: true }).setInputFiles({ name: 'hello.txt', mimeType: 'text/plain', buffer: Buffer.from('replace') })
  await dialog.getByRole('button', { name: S.upload, exact: true }).click()
  await expect(dialog.getByRole('button', { name: S.retryFailed, exact: true })).toBeEnabled()
  await dialog.getByLabel(S.overwrite, { exact: true }).check()
  await dialog.getByRole('button', { name: S.retryFailed, exact: true }).click()
  await expect(dialog).toHaveCount(0)
  uploads = (await requests(page)).filter((r) => r.method === 'PUT' && r.path.endsWith('/objects/content') && r.body.key === 'hello.txt')
  expect(uploads.map((r) => r.body.overwrite)).toEqual([false, true])
})
