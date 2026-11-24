import { test, expect } from '@playwright/test'
import { expectSelectValue, selectOption } from './select'
for (const lang of ['zh', 'en'] as const) {
  test(`geographic plugin settings ${lang}`, async ({ page }) => {
    await page.addInitScript(
      (lang) => localStorage.setItem('berth_lang', lang),
      lang,
    )
    await page.setViewportSize({
      width: lang === 'zh' ? 1440 : 390,
      height: 1000,
    })
    await page.goto('/o/org_harbor/plugins?plugin=geo&mock=in')
    await expect(page.locator('#geo-enabled')).toBeVisible()
    if (lang === 'en')
      await page.getByRole('button', { name: 'Menu', exact: true }).click()
    await expect(
      page.getByRole('link', {
        name: lang === 'zh' ? '插件' : 'Plugins',
        exact: true,
      }),
    ).toBeVisible()
    if (lang === 'en')
      await page.getByRole('link', { name: 'Plugins', exact: true }).click()
    await page.locator('#geo-enabled').click()
    await page
      .getByRole('button', {
        name: lang === 'zh' ? '添加地域规则' : 'Add region rule',
        exact: true,
      })
      .click()
    await page.locator('#geo-country-0').fill('US')
    await page.locator('#geo-regions-0').fill('us-west,sg')
    await page
      .getByRole('button', {
        name: lang === 'zh' ? '保存' : 'Save',
        exact: true,
      })
      .click()
    await expect(
      page.getByText(lang === 'zh' ? '已启用' : 'Active', { exact: true }),
    ).toBeVisible({ timeout: 15000 })
    await expect(page.locator('#geo-regions-0')).toHaveValue('us-west,sg')
    expect(
      await page.evaluate(
        () => document.documentElement.scrollWidth <= window.innerWidth,
      ),
    ).toBe(true)
    await page.screenshot({
      path: `screenshots/geo-plugin-${lang}.png`,
      fullPage: true,
    })
    await page.locator('#geo-enabled').click()
    await page
      .getByRole('button', {
        name: lang === 'zh' ? '保存' : 'Save',
        exact: true,
      })
      .click()
    await expect(
      page
        .getByText(lang === 'zh' ? '未启用' : 'Disabled', { exact: true })
        .first(),
    ).toBeVisible()
  })
}
// City-level location headers: off by default, switched on by the admin, and the node rows
// then show the City Lite release they serve.
for (const lang of ['zh', 'en'] as const) {
  test(`city location headers setting ${lang}`, async ({ page }) => {
    await page.addInitScript(
      (lang) => localStorage.setItem('berth_lang', lang),
      lang,
    )
    await page.setViewportSize({ width: lang === 'zh' ? 1440 : 390, height: 1000 })
    await page.goto('/o/org_harbor/plugins?plugin=geo&mock=in')
    const city = page.locator('#geo-city')
    await expect(city).toHaveAttribute('aria-checked', 'false')
    await expect(page.getByText('X-Berth-Client-City', { exact: false })).toBeVisible()
    await city.click()
    await page
      .getByRole('button', { name: lang === 'zh' ? '保存' : 'Save', exact: true })
      .click()
    await expect(city).toHaveAttribute('aria-checked', 'true')
    await expect(
      page.getByText(/130\.0 MiB · dbip-city-lite-\d{4}-\d{2}/).first(),
    ).toBeVisible({ timeout: 15000 })
    expect(
      await page.evaluate(
        () => document.documentElement.scrollWidth <= window.innerWidth,
      ),
    ).toBe(true)
    await page.screenshot({ path: `screenshots/geo-city-${lang}.png`, fullPage: true })
    await city.click()
    await page
      .getByRole('button', { name: lang === 'zh' ? '保存' : 'Save', exact: true })
      .click()
    await expect(page.getByText(/dbip-city-lite/)).toHaveCount(0, { timeout: 15000 })
  })
}
// Issue #104: an auto-picked default node shows as Automatic, so choosing the control node
// pins it explicitly, and choosing Automatic again returns to the automatic pick.
test('default fallback node switches between automatic and explicit', async ({
  page,
}) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.setViewportSize({ width: 1440, height: 1000 })
  await page.goto('/o/org_harbor/plugins?plugin=geo&mock=in')
  const node = page.getByRole('combobox', { name: 'Default fallback node' })
  const save = page.getByRole('button', { name: 'Save', exact: true })
  await page.locator('#geo-enabled').click()
  await save.click()
  await expect(page.getByText('Active', { exact: true })).toBeVisible({
    timeout: 15000,
  })
  // Saved empty: the mock, like the server, stores the control node with default_node_auto,
  // and the form shows it as Automatic.
  await expectSelectValue(node, '')
  const saved = page.getByText('Settings saved', { exact: true })
  const saveAndWait = async () => {
    const before = await saved.count()
    await save.click()
    await expect.poll(() => saved.count()).toBeGreaterThan(before)
    await expect(save).not.toHaveAttribute('aria-busy', 'true')
  }
  await selectOption(node, 'node_tokyo1')
  await saveAndWait()
  await expectSelectValue(node, 'node_tokyo1')
  await selectOption(node, '')
  await saveAndWait()
  await expectSelectValue(node, '')
})
test('legacy firewall entry keeps automatic and custom proxy choices', async ({
  page,
}) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/settings/system?section=waf&mock=in')
  await expect(page).toHaveURL(/\/plugins\?plugin=waf/)
  const source = page.getByRole('combobox', { name: 'Visitor IP source' })
  await expect(source).toHaveText('Direct / Cloudflare (automatic)')
  await selectOption(source, 'custom')
  await expect(page.locator('#waf-cidrs')).toBeVisible()
  await selectOption(source, 'cloudflare')
  await expect(page.locator('#waf-cidrs')).toHaveCount(0)
})
// The firewall overview's flow (?waf=live: the plugin is on and the mock's counters grow every
// poll). The first sample gives no rate, so the canvas idles until the second poll makes it live.
test('firewall overview flow idles on the first sample, then runs at the inspection rate', async ({
  page,
}) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/plugins?plugin=waf&mock=in&waf=live')
  const canvas = page.getByTestId('waf-flow-canvas')
  await expect(canvas).toHaveAttribute('data-flow-state', 'idle')
  await expect(page.getByTestId('waf-flow-caption')).toHaveText('Waiting for the next sample')
  await expect(canvas).toHaveAttribute('data-flow-state', 'live', { timeout: 20_000 })
  await expect(page.getByTestId('waf-flow-caption')).toHaveText(/^≈ [\d.k]+ req\/s · \d+% blocked$/)
  const toggle = page.getByTestId('waf-flow-toggle')
  await toggle.click()
  await expect(canvas).toHaveAttribute('data-flow-state', 'paused')
  await toggle.click()
  await expect(canvas).toHaveAttribute('data-flow-state', 'live')
})
test('firewall overview flow is static under reduced motion', async ({ page }) => {
  await page.emulateMedia({ reducedMotion: 'reduce' })
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.goto('/o/org_harbor/plugins?plugin=waf&mock=in&waf=live')
  await expect(page.getByTestId('waf-flow-canvas')).toHaveAttribute('data-flow-state', 'reduced')
  await expect(page.locator('.waf-overview')).toContainText('已按系统设置关闭动画')
})
test('a failed ingress node shows the failure badge and message', async ({
  page,
}) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/plugins?plugin=geo&mock=in&geo=failed')
  await page.locator('#geo-enabled').click()
  await page
    .getByRole('button', { name: 'Save', exact: true })
    .click()
  await expect(page.getByText('Failed', { exact: true }).first()).toBeVisible({
    timeout: 15000,
  })
  await expect(
    page.getByText(
      'Agent could not apply GeoIP settings; check its version, connectivity and data directory permissions',
    ),
  ).toBeVisible()
})
test('node region and service opt-in persist independently', async ({
  page,
}) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/nodes?mock=in')
  await page
    .getByRole('button', { name: /Actions/ })
    .first()
    .click()
  await page.getByRole('menuitem', { name: 'Configure region' }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByRole('textbox', { name: 'Node region' }).fill('us-west')
  await dialog.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(
    dialog.getByRole('button', { name: 'Save', exact: true }),
  ).toBeDisabled()
  await page.goto('/o/org_harbor/services/svc_web/settings?mock=in&tab=networking')
  await page.locator('#geo-production').click()
  await page
    .locator('#geo-production')
    .locator('xpath=ancestor::form')
    .getByRole('button', { name: 'Save', exact: true })
    .click()
  await expect(page.locator('#geo-production')).toHaveAttribute(
    'aria-checked',
    'true',
  )
  await expect(page.locator('#geo-previews')).toHaveAttribute(
    'aria-checked',
    'false',
  )
})
