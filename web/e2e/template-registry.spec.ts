import { expect, test, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'

const PROJECT = '/o/org_harbor/projects/prj_shop'

async function prepare(page: Page, credentials: 'single' | 'multiple' | 'none', role = 'owner') {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.goto(`${PROJECT}/templates?role=${role}`)
  await expect(page.getByRole('button', { name: /Vaultwarden/ })).toBeVisible()
  await page.evaluate(async (count) => {
    const fixtures = await import(/* @vite-ignore */ '/src/mock/fixtures.ts' as string)
    const { api } = await import(/* @vite-ignore */ '/src/lib/api.ts' as string)
    const registryCredentials = api.registryCredentials
    ;(window as any).registryReads = 0
    api.registryCredentials = (...args: any[]) => {
      ;(window as any).registryReads++
      return registryCredentials(...args)
    }
    const tpl = fixtures.templates.find((item: any) => item.id === 'vaultwarden')
    tpl.images = { vaultwarden: 'ghcr.io/acme/private:1' }
    ;(window as any).__berthQueryClient.setQueryData(['templates'], [...fixtures.templates])
    const base = { org_id: 'org_harbor', username: 'owner', password_last4: '1234', created_at: '', updated_at: '' }
    fixtures.registryCredentials.push({ ...base, id: 'rcr_other', name: 'Other registry', server: 'registry.example.com' })
    if (count !== 'none') fixtures.registryCredentials.push({ ...base, id: 'rcr_ghcr', name: 'GHCR primary', server: 'ghcr.io' })
    if (count === 'multiple') fixtures.registryCredentials.push({ ...base, id: 'rcr_second', name: 'GHCR secondary', server: 'ghcr.io' })
  }, credentials)
  await page.getByRole('button', { name: /Vaultwarden/ }).click()
}

async function templateRequests(page: Page) {
  return page.evaluate(() => (window as any).__berthMock.requests.filter((request: any) => request.method === 'POST' && request.path.endsWith('/templates/vaultwarden')).map((request: any) => request.body))
}

test('the unique registry credential is retained through preview and saved on the created service', async ({ page }) => {
  await prepare(page, 'single')
  const dialog = page.getByRole('dialog')
  const credential = dialog.getByLabel('vaultwarden', { exact: true })
  await expect(credential).toContainText('GHCR primary')
  await credential.click()
  await expect(page.getByRole('option', { name: /Other registry/ })).toHaveCount(0)
  await page.getByRole('option', { name: /GHCR primary/ }).click()
  await dialog.getByRole('button', { name: zh.templates.preview, exact: true }).click()
  await expect(dialog.getByRole('button', { name: zh.templates.create, exact: true })).toBeVisible()
  expect((await templateRequests(page))[0].registry_credentials).toEqual({ vaultwarden: 'rcr_ghcr' })
  await dialog.getByRole('button', { name: zh.common.back, exact: true }).click()
  await expect(credential).toContainText('GHCR primary')
  await dialog.getByRole('button', { name: zh.templates.preview, exact: true }).click()
  await expect(dialog.getByRole('button', { name: zh.templates.create, exact: true })).toBeVisible()
  await page.evaluate(() => {
    ;(window as any).__berthQueryClient.setQueryData(['org', 'org_harbor', 'registry-credentials'], {
      items: [{ id: 'rcr_replacement', org_id: 'org_harbor', name: 'Replacement', server: 'ghcr.io' }],
    })
  })
  await dialog.getByRole('button', { name: zh.templates.create, exact: true }).click()
  await expect(dialog).toHaveCount(0)
  expect((await templateRequests(page)).at(-1).registry_credentials).toEqual({ vaultwarden: 'rcr_ghcr' })
  const saved = await page.evaluate(async () => {
    const { services } = await import(/* @vite-ignore */ '/src/mock/fixtures.ts' as string)
    return services.find((service: any) => service.name === 'vaultwarden')?.source.registry_credential_id
  })
  expect(saved).toBe('rcr_ghcr')
})

test('multiple matching credentials require a choice and anonymous is an explicit override', async ({ page }) => {
  await prepare(page, 'multiple')
  const dialog = page.getByRole('dialog')
  const credential = dialog.getByLabel('vaultwarden', { exact: true })
  await expect(credential).toContainText(zh.templates.registryPick)
  await expect(dialog.getByRole('button', { name: zh.templates.preview, exact: true })).toBeDisabled()
  await credential.click()
  await page.getByRole('option', { name: /GHCR secondary/ }).click()
  await dialog.getByRole('button', { name: zh.templates.preview, exact: true }).click()
  await expect(dialog.getByRole('button', { name: zh.templates.create, exact: true })).toBeVisible()
  expect((await templateRequests(page))[0].registry_credentials).toEqual({ vaultwarden: 'rcr_second' })
  await dialog.getByRole('button', { name: zh.common.back, exact: true }).click()
  await expect(credential).toContainText('GHCR secondary')
  await credential.click()
  await page.getByRole('option', { name: zh.remoteBuild.none, exact: true }).click()
  await dialog.getByRole('button', { name: zh.templates.preview, exact: true }).click()
  await expect(dialog.getByRole('button', { name: zh.templates.create, exact: true })).toBeVisible()
  expect((await templateRequests(page)).at(-1).registry_credentials).toEqual({ vaultwarden: '' })
})

test('a registry without saved credentials can use anonymous pulling', async ({ page }) => {
  await prepare(page, 'none')
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByLabel('vaultwarden', { exact: true })).toContainText(zh.remoteBuild.none)
  await dialog.getByRole('button', { name: zh.templates.preview, exact: true }).click()
  await expect(dialog.getByRole('button', { name: zh.templates.create, exact: true })).toBeVisible()
  expect((await templateRequests(page))[0].registry_credentials).toEqual({ vaultwarden: '' })
})

test('members receive the owner requirement without fetching credential metadata', async ({ page }) => {
  await prepare(page, 'single', 'member')
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByText(zh.templates.registryOwner)).toBeVisible()
  await expect(dialog.getByLabel('vaultwarden', { exact: true })).toHaveCount(0)
  await dialog.getByRole('button', { name: zh.templates.preview, exact: true }).click()
  await expect(dialog.getByRole('button', { name: zh.templates.create, exact: true })).toBeVisible()
  expect((await templateRequests(page))[0].registry_credentials).toBeUndefined()
  expect(await page.evaluate(() => (window as any).registryReads)).toBe(0)
})
