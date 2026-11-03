import { test, expect, type Page } from '@playwright/test'

// Opens tokyo-2's ingress dialog and runs the promotion through to "ready" (the mock finishes
// 2.5 s after "Prepare ingress").
async function readyDialog(page: Page, lang: 'zh' | 'en', query = '') {
  await page.addInitScript((l) => localStorage.setItem('berth_lang', l), lang)
  await page.setViewportSize({ width: 1440, height: 1000 })
  await page.goto('/o/org_harbor/nodes?mock=in' + query)
  const actions = lang === 'zh' ? 'tokyo-2 的操作' : 'Actions for tokyo-2'
  const promote = lang === 'zh' ? '升级为入口节点' : 'Promote to ingress'
  const prepare = lang === 'zh' ? '准备入口' : 'Prepare ingress'
  await page.getByRole('button', { name: actions, exact: true }).click()
  await page.getByRole('menuitem', { name: promote, exact: true }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByRole('button', { name: prepare, exact: true }).click()
  return dialog
}

test('worker promotion gates DNS instructions and checks the selected ingress', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.setViewportSize({ width: 1440, height: 1000 })
  await page.goto('/o/org_harbor/nodes?mock=in')
  await page.getByRole('button', { name: 'tokyo-2 的操作', exact: true }).click()
  await page.getByRole('menuitem', { name: '升级为入口节点', exact: true }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByRole('button', { name: '检测 DNS', exact: true })).toHaveCount(0)
  await dialog.getByRole('button', { name: '准备入口', exact: true }).click()
  await expect(dialog.getByRole('button', { name: '进行中', exact: true })).toBeDisabled()
  await expect(dialog.getByRole('status')).toContainText('准备在后台继续')
  await expect(dialog.locator('li[aria-current=step]')).toContainText('安装内部 Traefik')
  await dialog.screenshot({ path: 'screenshots/node-ingress-loading.png', animations: 'disabled' })
  await expect(dialog.getByRole('button', { name: '检测 DNS', exact: true })).toBeVisible({ timeout: 15000 })
  // Ready copy: how many hostnames can be switched, how many cannot yet.
  await expect(dialog.getByText('入口已就绪：5 个域名可以切换，4 个暂时不能。')).toBeVisible()
  await expect(dialog.getByText('shop.example.com', { exact: true })).toBeVisible()
  await expect(dialog.getByRole('status')).toHaveCount(0)
  await expect(dialog.getByRole('list', { name: '入口准备进度' }).getByText('已完成', { exact: true })).toHaveCount(7)
  await dialog.getByRole('button', { name: '检测 DNS', exact: true }).click()
  await expect(dialog.getByText('包含此节点', { exact: true }).first()).toBeVisible()
  await expect(dialog.getByText('Cloudflare 代理 · 源站待核对', { exact: true })).toBeVisible()
  await expect(dialog.getByTestId('ingress-dns-record')).toHaveCount(4)
  const wildcard = dialog.getByTestId('ingress-dns-record').filter({ hasText: '*.harbor.preview.example.com' })
  await expect(wildcard.getByText('包含此节点', { exact: true })).toBeVisible()
  await expect(wildcard.getByText('部分域名未解析到此节点，请展开核对；仅在计划切换这些域名时修改 DNS。')).toBeVisible()
  await wildcard.getByText('可由此泛域名覆盖的域名 · 1', { exact: true }).click()
  await expect(wildcard.getByText('evumi-production.harbor.preview.example.com', { exact: true })).toBeVisible()
  await expect(wildcard.getByText('指向其他地址', { exact: true })).toBeVisible()
  await page.waitForTimeout(2300)
  await expect(wildcard.getByText('指向其他地址', { exact: true })).toBeVisible()
  await wildcard.screenshot({ path: 'screenshots/node-ingress-dns-grouped.png', animations: 'disabled' })
  await dialog.getByText('查看 DNS 命令', { exact: true }).first().click()
  await expect(dialog.locator('pre').first()).toContainText('dig +short')
  await dialog.screenshot({ path: 'screenshots/node-ingress-ready.png', animations: 'disabled' })
  await dialog.getByRole('button', { name: '关闭', exact: true }).click()
  await page.getByRole('button', { name: 'tokyo-2 的操作', exact: true }).click()
  await expect(page.getByRole('menuitem', { name: '入口与 DNS', exact: true })).toBeVisible()
})

// Served, partial and unserved hostnames: the switchable list carries a backend badge per
// service hostname (partial with its warning), the blocked list names the reason and the
// concrete hint per instance, and a blocked wildcard lists its blocking members without a
// record suggestion.
test('backend verification sorts hostnames into switchable and blocked', async ({ page }) => {
  const dialog = await readyDialog(page, 'en')
  await expect(dialog.getByText('Ingress ready: 5 hostnames can be switched, 4 cannot yet.')).toBeVisible({ timeout: 15000 })
  const shop = dialog.getByTestId('ingress-dns-record').filter({ hasText: 'shop.example.com' })
  await expect(shop.getByText('Backends reachable', { exact: true })).toBeVisible()
  const api = dialog.getByTestId('ingress-dns-record').filter({ hasText: 'api.example.com' })
  await expect(api.getByText('Some backends reachable', { exact: true })).toBeVisible()
  await expect(api.getByText('Only some instances are reachable from this node', { exact: false })).toBeVisible()
  await expect(api.getByText('This node could not connect to the instance', { exact: true })).toBeVisible()
  await expect(api.getByText('dial tcp 100.64.0.3:32011: i/o timeout', { exact: true })).toBeVisible()
  await expect(api.getByText('Check the mesh policy and the firewall on node home-nas, then re-check.')).toBeVisible()
  // No migration offered for an unreachable mesh backend.
  await expect(api.getByRole('button', { name: /^Migrate/ })).toHaveCount(0)

  const blocked = dialog.getByRole('region', { name: 'Hostnames that cannot be switched yet' })
  await expect(blocked.getByTestId('ingress-blocked-record')).toHaveCount(3)
  const legacy = blocked.getByTestId('ingress-blocked-record').filter({ hasText: 'legacy.example.com' })
  await expect(legacy.getByText('Backends unreachable', { exact: true })).toBeVisible()
  await expect(legacy.getByText('The instance is published on 127.0.0.1 of another node, which only that node can reach', { exact: true })).toHaveCount(2)
  await expect(legacy.getByText('Migrate api: the instance is recreated on node tokyo-1 with the mesh address while the other instances keep serving.').first()).toBeVisible()
  await expect(legacy.getByRole('button', { name: 'Migrate api', exact: true })).toHaveCount(1)
  const files = blocked.getByTestId('ingress-blocked-record').filter({ hasText: 'files.example.com' })
  await expect(files.getByText('Migrate site: its single copy is recreated on node tokyo-1. The service stops once during the restart.')).toBeVisible()
  // A blocked wildcard: members, no record, no commands.
  const acme = blocked.getByTestId('ingress-blocked-record').filter({ hasText: '*.acme.preview.example.com' })
  await expect(acme.getByText('Hostnames blocking this wildcard', { exact: true })).toBeVisible()
  await expect(acme.getByText('web-pr-7.acme.preview.example.com', { exact: true })).toBeVisible()
  await expect(acme.getByText('The wildcard record is suggested once these hostnames can be switched.')).toBeVisible()
  await expect(acme.getByText('A → 203.0.113.20')).toHaveCount(0)
  await expect(acme.getByText('DNS commands', { exact: true })).toHaveCount(0)
  // The blocking member is folded into the wildcard group, so its instances and the migrate
  // action for its service show there; nowhere else does the operator get at them.
  await expect(acme.getByText('127.0.0.1:32040 · tokyo-1', { exact: true })).toBeVisible()
  await expect(acme.getByText('Migrate web: the instance is recreated on node tokyo-1 with the mesh address while the other instances keep serving.')).toBeVisible()
  await expect(acme.getByRole('button', { name: 'Migrate web', exact: true })).toHaveCount(1)
  await expect(blocked.getByTestId('ingress-blocked-record').filter({ hasText: 'web-pr-7.acme.preview.example.com' })).toHaveCount(1)
  await expect(dialog.getByTestId('ingress-replicas-note')).toContainText('do not give cross-node high availability')
  await blocked.screenshot({ path: 'screenshots/node-ingress-blocked.png', animations: 'disabled' })
})

test('re-check backends shows a loading state and a new check time', async ({ page }) => {
  const dialog = await readyDialog(page, 'en')
  const recheck = dialog.getByRole('button', { name: 'Re-check backends', exact: true })
  await expect(recheck).toBeVisible({ timeout: 15000 })
  const before = await dialog.getByTestId('ingress-checked-at').textContent()
  expect(before).toMatch(/^Backends checked at /)
  await page.route('**/api/v1/nodes/node_tokyo2/ingress/recheck', async (route) => {
    await new Promise((r) => setTimeout(r, 600))
    await route.continue()
  })
  await recheck.click()
  await expect(dialog.getByRole('button', { name: 'Checking backends…', exact: true })).toBeDisabled()
  await expect(dialog.getByRole('button', { name: 'Re-check backends', exact: true })).toBeEnabled({ timeout: 5000 })
  const after = await dialog.getByTestId('ingress-checked-at').textContent()
  expect(after).toMatch(/^Backends checked at /)
  expect(after).not.toBe(before)
})

// A stateless service migrates without a confirmation; when its deployment finishes the
// backends are re-checked and the hostname moves to the switchable list.
test('migrating a stateless service needs no confirmation and unblocks its hostname', async ({ page }) => {
  const dialog = await readyDialog(page, 'en')
  const blocked = dialog.getByRole('region', { name: 'Hostnames that cannot be switched yet' })
  const legacy = blocked.getByTestId('ingress-blocked-record').filter({ hasText: 'legacy.example.com' })
  await legacy.getByRole('button', { name: 'Migrate api', exact: true }).click({ timeout: 15000 })
  await expect(page.getByRole('alertdialog')).toHaveCount(0)
  await expect(dialog.getByText('Migration of api started. Backends are re-checked when it finishes.')).toBeVisible()
  await expect(legacy.getByRole('button', { name: 'Migrating api…', exact: true })).toBeDisabled()
  await expect(dialog.getByText('api migrated. Re-checking backends.')).toBeVisible({ timeout: 10000 })
  await expect(dialog.getByTestId('ingress-dns-record').filter({ hasText: 'legacy.example.com' })).toHaveCount(1, { timeout: 10000 })
  await expect(dialog.getByText('Ingress ready: 6 hostnames can be switched, 3 cannot yet.')).toBeVisible()
  await expect(blocked.getByTestId('ingress-blocked-record').filter({ hasText: 'legacy.example.com' })).toHaveCount(0)
})

// A single-copy stateful service stops once: the migration asks first.
test('migrating a stateful service asks for confirmation that it stops once', async ({ page }) => {
  const dialog = await readyDialog(page, 'zh')
  const blocked = dialog.getByRole('region', { name: '暂时不能切换的域名' })
  const files = blocked.getByTestId('ingress-blocked-record').filter({ hasText: 'files.example.com' })
  const migrateSite = files.getByRole('button', { name: '迁移 site', exact: true })
  await migrateSite.click({ timeout: 15000 })
  const confirm = page.getByRole('dialog').filter({ hasText: '迁移 site？' })
  await expect(confirm.getByText('site 只运行一个副本并使用数据卷。迁移会先停止它，再用网状网络地址重建。重启期间服务不可用。')).toBeVisible()
  await confirm.screenshot({ path: 'screenshots/node-ingress-migrate-confirm.png', animations: 'disabled' })
  // Cancelling starts nothing: no migration notice, the button stays as it was.
  await confirm.getByRole('button', { name: '取消', exact: true }).click()
  await expect(confirm).toHaveCount(0)
  await expect(dialog.getByText('已开始迁移 site。完成后会自动重新检测后端。')).toHaveCount(0)
  await expect(migrateSite).toBeEnabled()
  await migrateSite.click()
  await expect(confirm.getByText('迁移 site？')).toBeVisible()
  await confirm.getByRole('button', { name: '停止并迁移', exact: true }).click()
  await expect(dialog.getByText('已开始迁移 site。完成后会自动重新检测后端。')).toBeVisible()
  await expect(files.getByRole('button', { name: '正在迁移 site…', exact: true })).toBeDisabled()
  await expect(dialog.getByText('site 迁移完成，正在重新检测后端。')).toBeVisible({ timeout: 10000 })
  await expect(dialog.getByTestId('ingress-dns-record').filter({ hasText: 'files.example.com' })).toHaveCount(1, { timeout: 10000 })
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
  await dialog.getByRole('button', { name: 'Prepare ingress', exact: true }).click()
  await expect(dialog.getByRole('button', { name: 'Check DNS', exact: true })).toBeVisible({ timeout: 15000 })
  await dialog.getByText('Hostnames this wildcard can cover · 1', { exact: true }).click()
  expect(await dialog.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true)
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
  await expect(dialog.getByRole('list').getByText('Completed', { exact: true })).toHaveCount(5)
  await expect(dialog.getByRole('status')).toContainText('6 / 7')
  // Still retrying: the node is not an ingress member until the agent acknowledges the
  // commit, so the footer keeps the disabled "In progress" button rather than a retry.
  await expect(dialog.getByRole('button', { name: 'In progress', exact: true })).toBeDisabled()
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
  await expect(dialog.getByRole('status')).toHaveCount(0)
  await expect(dialog.getByRole('list', { name: 'Ingress preparation progress' })).toHaveCount(0)
  // A failed node gets the "Promote to ingress" menu label again, not "Ingress and DNS": it
  // never became an ingress member, and the dialog itself already says "retry".
  // Two "Close" buttons share that English accessible name here (the dialog's icon close
  // button is always sr-only "Close", unlike the footer button's localized label elsewhere):
  // the footer one is last in the DOM.
  await dialog.getByRole('button', { name: 'Close', exact: true }).last().click()
  await page.getByRole('button', { name: 'Actions for tokyo-2', exact: true }).click()
  await expect(page.getByRole('menuitem', { name: 'Promote to ingress', exact: true })).toBeVisible()
})
