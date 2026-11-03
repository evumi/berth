import { test, expect } from '@playwright/test'

test('worker promotion gates DNS instructions and checks the selected ingress', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.setViewportSize({ width: 1440, height: 1000 })
  await page.goto('/o/org_harbor/nodes?mock=in')
  await page.getByRole('button', { name: 'tokyo-2 的操作', exact: true }).click()
  await page.getByRole('menuitem', { name: '升级为入口节点', exact: true }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByRole('button', { name: '检测 DNS', exact: true })).toHaveCount(0)
  await dialog.getByRole('button', { name: '准备入口', exact: true }).click()
  await expect(dialog.getByRole('button', { name: '准备入口', exact: true })).toBeDisabled()
  await expect(dialog.getByRole('button', { name: '检测 DNS', exact: true })).toBeVisible({ timeout: 15000 })
  await expect(dialog.getByText('shop.example.com', { exact: true })).toBeVisible()
  await dialog.getByRole('button', { name: '检测 DNS', exact: true }).click()
  await expect(dialog.getByText('包含此节点', { exact: true })).toBeVisible()
  await expect(dialog.getByText('Cloudflare 代理 · 源站待核对', { exact: true })).toBeVisible()
  await expect(dialog.getByText('指向其他地址', { exact: true })).toBeVisible()
  await dialog.getByText('查看 DNS 命令', { exact: true }).first().click()
  await expect(dialog.locator('pre').first()).toContainText('dig +short')
  await dialog.screenshot({ path: 'screenshots/node-ingress-ready.png', animations: 'disabled' })
  await dialog.getByRole('button', { name: '关闭', exact: true }).click()
  await page.getByRole('button', { name: 'tokyo-2 的操作', exact: true }).click()
  await expect(page.getByRole('menuitem', { name: '入口与 DNS', exact: true })).toBeVisible()
})

test('promotion dialog fits mobile and English', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto('/o/org_harbor/nodes?mock=in')
  await page.getByRole('button', { name: 'Actions for tokyo-2', exact: true }).click()
  await page.getByRole('menuitem', { name: 'Promote to ingress', exact: true }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByRole('button', { name: 'Prepare ingress', exact: true })).toBeVisible()
  expect(await dialog.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true)
  await dialog.screenshot({ path: 'screenshots/node-ingress-mobile.png', animations: 'disabled' })
})

// A transient activation error (still retrying) is informational, not the danger callout: the
// node is not failed, so the UI must not read as if promotion gave up.
test('a retrying activation error shows as an informational note, not a failure', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.setViewportSize({ width: 1440, height: 1000 })
  await page.goto('/o/org_harbor/nodes?mock=in&ingress=activating-error')
  await page.getByRole('button', { name: 'Actions for tokyo-2', exact: true }).click()
  await page.getByRole('menuitem', { name: 'Promote to ingress', exact: true }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByRole('button', { name: 'Prepare ingress', exact: true }).click()
  await expect(
    dialog.getByText('Retrying: agent: commit acknowledgement timed out; retrying'),
  ).toBeVisible({ timeout: 15000 })
  await expect(dialog.getByText('Preparation failed', { exact: false })).toHaveCount(0)
  // Still retrying: the node already carries the admin-owned ingress flag (set on entering
  // "activating"), so there is no start/retry button to show yet.
  await expect(dialog.getByRole('button', { name: 'Prepare ingress', exact: true })).toHaveCount(0)
  await expect(dialog.getByRole('button', { name: 'Retry preparation', exact: true })).toHaveCount(0)
})

// A terminal failure shows the danger callout and offers a retry.
test('a failed promotion shows the danger callout and offers a retry', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.setViewportSize({ width: 1440, height: 1000 })
  await page.goto('/o/org_harbor/nodes?mock=in&ingress=failed')
  await page.getByRole('button', { name: 'Actions for tokyo-2', exact: true }).click()
  await page.getByRole('menuitem', { name: 'Promote to ingress', exact: true }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByRole('button', { name: 'Prepare ingress', exact: true }).click()
  await expect(
    dialog.getByText('Preparation failed: public Traefik has not confirmed routes; retry'),
  ).toBeVisible({ timeout: 15000 })
  await expect(dialog.getByRole('button', { name: 'Retry preparation', exact: true })).toBeEnabled()
  // A failed node gets the "Promote to ingress" menu label again, not "Ingress and DNS": it
  // never became an ingress member, and the dialog itself already says "retry".
  // Two "Close" buttons share that English accessible name here (the dialog's icon close
  // button is always sr-only "Close", unlike the footer button's localized label elsewhere):
  // the footer one is last in the DOM.
  await dialog.getByRole('button', { name: 'Close', exact: true }).last().click()
  await page.getByRole('button', { name: 'Actions for tokyo-2', exact: true }).click()
  await expect(page.getByRole('menuitem', { name: 'Promote to ingress', exact: true })).toBeVisible()
})
