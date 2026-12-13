import { expect, test, type Page } from '@playwright/test'
import type { QueryClient } from '@tanstack/react-query'
import { zh } from '../src/i18n/zh'
import type { Me } from '../src/lib/types'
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

async function removeBackupStorage(page: Page) {
  await page.evaluate(async () => {
    const fixtures = await import(/* @vite-ignore */ '/src/mock/fixtures.ts' as string)
    fixtures.setBackupTarget(null)
    // The user changed storage in another tab. Refetch through the browser focus listener.
    document.dispatchEvent(new Event('visibilitychange', { bubbles: true }))
  })
}

async function scheduleWrites(page: Page) {
  return page.evaluate(() => {
    const mock = (window as unknown as { __berthMock: typeof import('../src/mock/server').counters }).__berthMock
    return mock.requests.filter((r) => r.method === 'PUT' && r.path.endsWith('/backup-schedule')).map((r) => r.body)
  })
}

async function openCreatedSchedule(page: Page) {
  const service = page.url().match(/services\/([^/]+)\//)![1]
  await page.locator(`a[href="/o/org_harbor/services/${service}/backups"]`).first().click()
  await page.getByRole('tab', { name: zh.backups.tabs.schedule }).click()
  return service
}

test('a new database starts with backups off even with storage and can opt in on the service page', async ({ page }) => {
  await open(page)
  const toggle = page.getByLabel(zh.backups.sched.enabled)
  await expect(toggle).toBeEnabled()
  await expect(toggle).not.toBeChecked()
  await page.getByRole('button', { name: zh.db.create }).click()
  await expect(page).toHaveURL(/\/services\/svc_[^/]+\/connection/)
  const [body] = await createRequests(page)
  expect(body.backup_schedule).toMatchObject({ enabled: false, frequency: 'daily', hour: 3, minute: 0 })

  await openCreatedSchedule(page)
  await expect(toggle).toBeEnabled()
  await expect(toggle).not.toBeChecked()
  expect(await scheduleWrites(page)).toEqual([])
  await toggle.check()
  const save = page.getByRole('button', { name: zh.backups.sched.save })
  await save.click()
  await expect(save).toBeHidden()
  await expect(toggle).toBeChecked()
  expect(await scheduleWrites(page)).toEqual([{ enabled: true, frequency: 'daily', hour: 3, minute: 0, timezone: 'UTC', retention: {} }])
})

test('a new database can opt in to automatic backups when storage is configured', async ({ page }) => {
  await open(page)
  await page.getByLabel(zh.backups.sched.enabled).check()
  await page.getByRole('button', { name: zh.db.create }).click()
  await expect(page).toHaveURL(/\/connection/)
  const [body] = await createRequests(page)
  expect(body.backup_schedule).toMatchObject({ enabled: true, frequency: 'daily', hour: 3, minute: 0 })
})

test('a project-scoped engineer can enable backups without reading organization storage or previewing schedules', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.goto(`${PROJECT}?view=grid&role=viewer&admin=0`)
  await expect(page.getByTestId('service-card').first()).toBeVisible()
  const add = page.getByRole('button', { name: zh.nav.addNew, exact: true })
  await expect(add).toBeHidden()
  await page.evaluate(() => {
    const qc = (window as unknown as { __berthQueryClient: QueryClient }).__berthQueryClient
    qc.setQueryData<Me>(['me'], (me) => me && ({
      ...me,
      orgs: me.orgs.map((m) => m.org.id === 'org_harbor'
        ? { ...m, role: 'viewer', access_scope: 'selected_projects', project_roles: { prj_shop: 'eng' } }
        : m),
    }))
  })
  await add.click()
  await page.getByRole('menuitem', { name: zh.project.addDatabase }).click()
  const toggle = page.getByLabel(zh.backups.sched.enabled)
  await expect(toggle).not.toBeChecked()
  await toggle.check()
  await page.getByRole('button', { name: zh.db.create }).click()
  await expect(page).toHaveURL(/\/services\/svc_[^/]+\/connection/)
  const [body] = await createRequests(page)
  expect(body.backup_schedule.enabled).toBe(true)

  const service = await openCreatedSchedule(page)
  const save = page.getByRole('button', { name: zh.backups.sched.save })
  await expect(toggle).toBeChecked()
  await toggle.uncheck()
  await save.click()
  await expect(save).toBeHidden()
  await toggle.check()
  await save.click()
  await expect(save).toBeHidden()
  await expect(toggle).toBeChecked()
  expect(await scheduleWrites(page)).toMatchObject([{ enabled: false }, { enabled: true }])
  const paths = await page.evaluate(() => {
    const mock = (window as unknown as { __berthMock: typeof import('../src/mock/server').counters }).__berthMock
    return [...mock.gets, ...mock.requests.map((r) => r.path)].map((p) => p.split('?')[0])
  })
  expect(paths).toContain('/orgs/org_harbor/projects/prj_shop/backup-settings')
  expect(paths).toContain(`/orgs/org_harbor/services/${service}/backup-settings`)
  expect(paths).not.toContain('/orgs/org_harbor/backup-target')
  expect(paths).not.toContain('/orgs/org_harbor/backup-schedule/preview')
})

test('removing backup storage clears a pending opt-in without blocking database creation', async ({ page }) => {
  await open(page)
  const toggle = page.getByLabel(zh.backups.sched.enabled)
  await toggle.check()
  await page.getByRole('radio', { name: zh.backups.sched.freq.cron }).click()
  const cron = page.getByLabel(zh.backups.sched.cron)
  await cron.fill('invalid')
  await expect(cron).toHaveAttribute('aria-invalid', 'true')
  await removeBackupStorage(page)
  await expect(page.getByText(zh.backups.backupStorage.missing, { exact: true })).toBeVisible()
  await expect(toggle).toBeDisabled()
  await expect(toggle).not.toBeChecked()
  await page.getByRole('button', { name: zh.db.create }).click()
  await expect(page).toHaveURL(/\/connection/)
  const [body] = await createRequests(page)
  expect(body.backup_schedule).toEqual({ enabled: false, frequency: 'daily', hour: 3, minute: 0, timezone: '', retention: {} })
})

async function openServiceSchedule(page: Page, enabled: boolean) {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.goto('/o/org_harbor/services/svc_pg/backups')
  await expect(page.getByRole('button', { name: zh.backups.runNow })).toBeEnabled()
  if (!enabled) {
    await page.evaluate(async () => {
      const fixtures = await import(/* @vite-ignore */ '/src/mock/fixtures.ts' as string)
      fixtures.backupHours.svc_pg = -1
    })
  }
  await page.getByRole('tab', { name: zh.backups.tabs.schedule }).click()
  const toggle = page.getByLabel(zh.backups.sched.enabled)
  await expect(toggle).toBeEnabled()
  await expect(toggle).toBeChecked({ checked: enabled })
  return toggle
}

test('removing storage cancels an unsaved opt-in on the service page', async ({ page }) => {
  const toggle = await openServiceSchedule(page, false)
  await toggle.check()
  const save = page.getByRole('button', { name: zh.backups.sched.save })
  await expect(save).toBeVisible()
  await removeBackupStorage(page)
  await expect(page.getByText(zh.backups.noTargetTitle)).toBeVisible()
  await expect(toggle).not.toBeChecked()
  await expect(toggle).toBeDisabled()
  await expect(save).toBeHidden()
  expect(await scheduleWrites(page)).toEqual([])
})

test('an existing plan without storage can be switched off but cannot be re-enabled', async ({ page }) => {
  const toggle = await openServiceSchedule(page, true)
  const time = page.getByLabel(zh.backups.sched.time, { exact: true })
  await selectOption(time, '05:00')
  await expectSelectValue(time, '05:00')
  await removeBackupStorage(page)
  await expect(page.getByText(zh.backups.noTargetTitle)).toBeVisible()
  await expect(toggle).toBeChecked()
  const summary = zh.backups.sched.summary
  await expect(page.getByText(summary.withTz(summary.daily('03:00'), 'UTC'), { exact: true })).toBeVisible()
  await expect(time).toBeHidden()
  await expect(page.getByRole('button', { name: zh.backups.sched.save })).toBeHidden()
  expect(await scheduleWrites(page)).toEqual([])
  await toggle.uncheck()
  await page.getByRole('button', { name: zh.backups.sched.save }).click()
  await expect(page.getByText(zh.backups.scheduleOff)).toBeVisible()
  await expect(toggle).not.toBeChecked()
  await expect(toggle).toBeDisabled()
  expect(await scheduleWrites(page)).toEqual([{ enabled: false, frequency: 'daily', hour: 3, minute: 0, timezone: 'UTC', retention: {} }])
  await page.getByTestId('backup-tab-backups').click()
  await expect(page.getByRole('button', { name: zh.backups.runNow })).toBeDisabled()
})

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
