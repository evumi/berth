import { test, expect } from '@playwright/test'

const ORG = '/o/org_harbor'
const PROJECT = `${ORG}/projects/prj_shop`
const NEW = `${PROJECT}/new`
const FUNCTIONS = new RegExp(`${PROJECT}/functions$`)

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth_lang', 'en')
  })
})

test('a blank cloud function opens the workspace', async ({ page }) => {
  await page.goto(NEW)
  await page.getByRole('radio', { name: /New cloud function/ }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByRole('radio', { name: /Blank cloud function/ })).toHaveAttribute('aria-checked', 'true')
  await dialog.getByRole('button', { name: 'Create', exact: true }).click()
  await expect(page).toHaveURL(FUNCTIONS)
  await expect(page.getByRole('navigation', { name: 'functions', exact: true }).getByRole('link', { name: 'Functions', exact: true })).toHaveAttribute('aria-current', 'page')
})

test('a git template explains the copy, production deploy, D2 and variables before it creates', async ({ page }) => {
  await page.goto(NEW)
  await page.getByRole('radio', { name: /New cloud function/ }).click()
  await page.getByRole('dialog').getByRole('radio', { name: /^Blog/ }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Next', exact: true }).click()

  const confirm = page.getByRole('dialog')
  await expect(confirm.getByText('Create from Blog', { exact: true })).toBeVisible()
  await expect(confirm.getByText(/Copies the template's full source/)).toBeVisible()
  await expect(confirm.getByText(/Deploys it to production right away/)).toBeVisible()
  await expect(confirm.getByText(/Also turns on D2 and binds it to the Worker/)).toBeVisible()
  await expect(confirm.getByText(/berth-template-blog/)).toHaveCount(0)
  await expect(confirm.getByText('ADMIN_EMAILS', { exact: true })).toBeVisible()
  const install = confirm.getByRole('button', { name: 'Create', exact: true })
  await expect(install).toBeDisabled()

  await confirm.locator('#tv-ADMIN_EMAILS').fill('admin@example.com')
  await expect(install).toBeEnabled()
  await install.click()
  await expect(page).toHaveURL(FUNCTIONS)
})

test('a project with a cloud function cannot add another', async ({ page }) => {
  await page.goto(`${NEW}?worker=ready`)
  await expect(page.getByRole('radio', { name: /New cloud function/ })).toBeDisabled()
  await expect(page.getByText('This project already has a cloud function', { exact: true })).toBeVisible()
  await page.getByRole('link', { name: 'Open cloud function', exact: true }).click()
  await expect(page).toHaveURL(FUNCTIONS)
})

test('templates list no git templates', async ({ page }) => {
  await page.goto(`${PROJECT}/templates`)
  await expect(page.getByRole('button', { name: /Uptime Kuma/ }).first()).toBeVisible()
  for (const name of ['Umami', 'Gitea', 'n8n', 'Ghost', 'Metabase']) {
    await expect(page.getByRole('button', { name: new RegExp(name) })).toHaveCount(0)
  }
  await expect(page.getByRole('button', { name: /Blog/ })).toHaveCount(0)
  await expect(page.getByRole('button', { name: /Image generation/ })).toHaveCount(0)
})
