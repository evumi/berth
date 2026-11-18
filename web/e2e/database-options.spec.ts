import { expect, test, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'
import { expectSelectValue, selectOption } from './select'

const PROJECT = '/o/org_harbor/projects/prj_shop'

async function open(page: Page, role = 'owner') {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.goto(`${PROJECT}/database?role=${role}`)
  await expect(page.getByRole('heading', { name: zh.db.newTitle })).toBeVisible()
}

async function createRequests(page: Page) {
  return page.evaluate(() => (window as any).__berthMock.requests
    .filter((r: any) => r.method === 'POST' && /\/projects\/[^/]+\/services$/.test(r.path)).map((r: any) => r.body))
}

test('picks a PostgreSQL major and a size threshold, and shows the persistence facts', async ({ page }) => {
  await open(page)
  const version = page.getByLabel(zh.db.version, { exact: true })
  await expectSelectValue(version, '17') // the default is unchanged
  await selectOption(version, '18')
  // PostgreSQL 18 keeps its data one level up; the page names the mount it will use.
  await expect(page.getByText(zh.dbOptions.persistentBody('/var/lib/postgresql'))).toBeVisible()
  await expect(page.getByText(zh.dbOptions.notEnforced)).toBeVisible()
  await page.getByLabel(zh.dbOptions.sizeLabel).fill('20')
  await page.getByLabel(zh.wizard.serviceName).fill('pg18')
  await page.getByRole('button', { name: zh.db.create }).click()
  await expect(page).toHaveURL(/\/services\/svc_[^/]+\/connection/)
  const [body] = await createRequests(page)
  expect(body.source).toEqual({ type: 'database', database_kind: 'postgres', database_version: '18' })
  expect(body.volume_size_gb).toBe(20)

  // The storage card on the database's backups page: volume, usage, threshold, grow only.
  const service = page.url().match(/services\/([^/]+)\//)![1]
  // In-app navigation: the mock backend lives in the page, so a reload would forget the database.
  await page.locator(`a[href="/o/org_harbor/services/${service}/backups"]`).first().click()
  const card = page.getByTestId('database-storage')
  await expect(card.getByText('20 GB')).toBeVisible()
  await expect(card.getByText(`berth-org_harbor-${service}-`, { exact: false })).toBeVisible()
  await expect(card.getByText(zh.dbOptions.notEnforced)).toBeVisible()
  await card.getByLabel(zh.dbOptions.sizeLabel).fill('10')
  await expect(card.getByRole('button', { name: zh.dbOptions.grow })).toBeDisabled()
  await card.getByLabel(zh.dbOptions.sizeLabel).fill('40')
  await card.getByRole('button', { name: zh.dbOptions.grow }).click()
  await expect(card.getByText('40 GB')).toBeVisible()
})

test('an invalid size threshold blocks creation', async ({ page }) => {
  await open(page)
  await page.getByLabel(zh.dbOptions.sizeLabel).fill('0')
  await expect(page.getByText(zh.dbOptions.sizeInvalid(1, 16384))).toBeVisible()
  await page.getByRole('button', { name: zh.db.create }).click()
  expect(await createRequests(page)).toEqual([])
})

test('end-of-life versions are not offered for new databases', async ({ page }) => {
  await open(page)
  await page.getByRole('radio', { name: new RegExp(zh.db.kinds.mysql) }).click()
  const version = page.getByLabel(zh.db.version, { exact: true })
  await expectSelectValue(version, '8.4')
  // 8.0 is past its end of life, so 8.4 is the only choice and the select has nothing to open.
  await expect(version).toBeDisabled()
  await expect(page.getByRole('option', { name: /MySQL 8\.0/ })).toHaveCount(0)
  await expect(page.getByTestId('db-version-notes')).toContainText(zh.dbOptions.versionEol('2032-04'))
})

test('a stale credential is not sent after the image moves to another registry', async ({ page }) => {
  await open(page)
  await page.evaluate(async () => {
    const fixtures = await import(/* @vite-ignore */ '/src/mock/fixtures.ts' as string)
    fixtures.registryCredentials.push({ org_id: 'org_harbor', username: 'bot', password_last4: '1234', created_at: '', updated_at: '', id: 'rcr_ghcr2', name: 'GHCR pull', server: 'ghcr.io' })
    await (window as any).__berthQueryClient.invalidateQueries({ queryKey: ['org', 'org_harbor', 'registry-credentials'] })
  })
  await page.getByText(zh.dbOptions.advanced).click()
  await page.getByLabel(zh.dbOptions.customImage).fill('ghcr.io/acme/postgis:17')
  await page.getByLabel(zh.dbOptions.pullCredential).click()
  await page.getByRole('option', { name: /GHCR pull/ }).click()
  await page.getByLabel(zh.dbOptions.customImage).fill('postgis/postgis:17-3.5')
  await page.getByLabel(zh.wizard.serviceName).fill('postgis')
  await page.getByRole('button', { name: zh.db.create }).click()
  await expect(page).toHaveURL(/\/connection/)
  const [body] = await createRequests(page)
  expect(body.source.image).toBe('postgis/postgis:17-3.5')
  expect(body.source.registry_credential_id).toBeUndefined()
})

test('a custom image offers only credentials for its registry and sends them with the version', async ({ page }) => {
  await open(page)
  await page.evaluate(async () => {
    const fixtures = await import(/* @vite-ignore */ '/src/mock/fixtures.ts' as string)
    const base = { org_id: 'org_harbor', username: 'bot', password_last4: '1234', created_at: '', updated_at: '' }
    fixtures.registryCredentials.push({ ...base, id: 'rcr_ghcr', name: 'GHCR pull', server: 'ghcr.io' }, { ...base, id: 'rcr_other', name: 'Other registry', server: 'registry.example.com' })
    await (window as any).__berthQueryClient.invalidateQueries({ queryKey: ['org', 'org_harbor', 'registry-credentials'] })
  })
  await selectOption(page.getByLabel(zh.db.version, { exact: true }), '16')
  await page.getByText(zh.dbOptions.advanced).click()
  await expect(page.getByText(zh.dbOptions.customImageCaveat)).toBeVisible()
  await page.getByLabel(zh.dbOptions.customImage).fill('-bad')
  await expect(page.getByText(zh.dbOptions.imageInvalid)).toBeVisible()
  await page.getByLabel(zh.dbOptions.customImage).fill('ghcr.io/acme/postgis:16-3.5')
  const credential = page.getByLabel(zh.dbOptions.pullCredential)
  await credential.click()
  await expect(page.getByRole('option', { name: /Other registry/ })).toHaveCount(0)
  await page.getByRole('option', { name: /GHCR pull/ }).click()
  await page.getByLabel(zh.wizard.serviceName).fill('postgis')
  await page.getByRole('button', { name: zh.db.create }).click()
  await expect(page).toHaveURL(/\/connection/)
  const [body] = await createRequests(page)
  expect(body.source).toEqual({
    type: 'database', database_kind: 'postgres', database_version: '16',
    database_custom_image: true, image: 'ghcr.io/acme/postgis:16-3.5', registry_credential_id: 'rcr_ghcr',
  })
})

test('a legacy single-label credential is never offered and must be recreated', async ({ page }) => {
  await open(page)
  await page.evaluate(async () => {
    const fixtures = await import(/* @vite-ignore */ '/src/mock/fixtures.ts' as string)
    fixtures.registryCredentials.push({ org_id: 'org_harbor', username: 'bot', password_last4: '1234', created_at: '', updated_at: '', id: 'rcr_acme', name: 'Legacy acme', server: 'acme' })
    await (window as any).__berthQueryClient.invalidateQueries({ queryKey: ['org', 'org_harbor', 'registry-credentials'] })
  })
  await page.getByText(zh.dbOptions.advanced).click()
  // Docker pulls acme/postgres from Docker Hub's acme namespace.
  await page.getByLabel(zh.dbOptions.customImage).fill('acme/postgres:17')
  await page.getByLabel(zh.dbOptions.pullCredential).click()
  await expect(page.getByRole('option', { name: /Legacy acme/ })).toHaveCount(0)
  await page.keyboard.press('Escape')
  await page.getByRole('link', { name: zh.dbOptions.manageCredentials }).click()
  await expect(page.getByText(zh.dbOptions.singleLabelCredential('acme'))).toBeVisible()
  // The delete button is there, so the row rendered; a credential that cannot be used has no edit.
  await expect(page.getByRole('button', { name: new RegExp(`^${zh.remoteBuild.remove} `) })).toHaveCount(1)
  await expect(page.getByRole('button', { name: new RegExp(`^${zh.remoteBuild.edit} `) })).toHaveCount(0)
})

test('members cannot pick a pull credential', async ({ page }) => {
  await open(page, 'member')
  await page.getByText(zh.dbOptions.advanced).click()
  await page.getByLabel(zh.dbOptions.customImage).fill('postgis/postgis:17-3.5')
  await expect(page.getByText(zh.dbOptions.pullCredentialOwner)).toBeVisible()
  await expect(page.getByLabel(zh.dbOptions.pullCredential)).toBeDisabled()
})
