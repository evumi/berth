import { test, expect, type Page } from '@playwright/test'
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
  await expect(page.getByLabel(S.bucket, { exact: true })).toHaveText(/project-files/)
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
  await expect(page.getByLabel(S.bucket, { exact: true })).toHaveText(/project-files/)
  expect((await lastRequest(page, 'PUT', /\/storage$/)).body).toEqual({ enabled: true, access_key: 'replacement-admin-key', secret_key: 'replacement-admin-secret' })
  await expect(page.getByLabel(S.secretKey)).toHaveCount(0)
  await page.getByRole('button', { name: S.disable }).click()
  await page.getByRole('dialog').getByRole('button', { name: S.disable }).click()
  await page.getByRole('button', { name: S.retry }).click()
  await expect(page.getByLabel(S.bucket, { exact: true })).toHaveText(/project-files/)
  expect((await lastRequest(page, 'PUT', /\/storage$/)).body).toEqual({ enabled: true })
})

test('files preserve keys, paginate by prefix, upload, preview and delete with confirmation', async ({ page }) => {
  await page.route('https://storage.mock/**', (route) => route.fulfill({ contentType: 'image/png', body: Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a/1sAAAAASUVORK5CYII=', 'base64') }))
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
  await page.getByLabel(S.file, { exact: true }).setInputFiles({ name: 'a + #?.txt', mimeType: 'text/plain', buffer: Buffer.from('test') })
  await page.getByRole('dialog').getByRole('button', { name: S.upload }).click()
  await expect(page.getByText('a + #?.txt', { exact: true })).toBeVisible()
  const signed = await lastRequest(page, 'POST', /\/presign$/)
  expect(signed.body.key).toBe('a + #?.txt')
  expect(signed.body.method).toBe('PUT')
  await page.getByRole('button', { name: `${zh.common.delete} a + #?.txt`, exact: true }).click()
  await page.getByRole('dialog').getByRole('button', { name: zh.common.delete }).click()
  expect((await lastRequest(page, 'POST', /\/objects\/delete$/)).body).toEqual({ keys: ['a + #?.txt'] })
  await expect(page.getByText('a + #?.txt', { exact: true })).toHaveCount(0)
  await page.getByRole('tab', { name: /PR #42/ }).click()
  await expect(page.getByText(S.noBuckets)).toBeVisible()
})

test('CORS includes exposed headers, public access is explicit and API domains cannot be deleted', async ({ page }) => {
  await page.goto(PAGE)
  await page.getByRole('radio', { name: S.tabs.settings, exact: true }).click()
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
  await page.getByRole('radio', { name: S.tabs.connect }).click()
  await page.getByRole('combobox', { name: S.service, exact: true }).selectOption('svc_api')
  await expect(page.getByLabel(S.permission)).toHaveValue('read')
  await page.getByLabel(S.permission).selectOption('write')
  await page.getByRole('button', { name: S.bind, exact: true }).click()
  expect((await lastRequest(page, 'POST', /\/bindings$/)).body).toMatchObject({ service_id: 'svc_api', permission: 'write', bucket: 'bucket_env_shop_prod' })
  await expect(page.getByTestId('storage-connections')).toContainText(S.redeploy)
  await expect(page.getByTestId('storage-snippet')).toContainText('forcePathStyle: true')
  for (const name of ['Bun', 'Python', 'Go', 'Browser']) {
    await page.getByRole('radio', { name, exact: true }).click()
    await expect(page.getByTestId('storage-snippet')).toContainText('BERTH_S3_ENDPOINT')
  }
  await expect(page.getByTestId('storage-snippet')).toContainText('getSignedUrl')
})

test('sync selects another node, filters source prefix and retains target data on removal', async ({ page }) => {
  await page.goto(PAGE)
  await page.getByRole('radio', { name: S.tabs.replicas }).click()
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
  await page.getByRole('radio', { name: S.tabs.settings, exact: true }).click()
  await expect(page.getByRole('switch', { name: S.public })).toBeDisabled()
  await expect(page.getByRole('button', { name: zh.common.save, exact: true })).toHaveCount(0)
})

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
      await page.getByRole('radio', { name: copy.tabs[tab], exact: true }).click()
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
