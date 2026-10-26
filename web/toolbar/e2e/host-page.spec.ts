import { expect, test, type Page } from '@playwright/test'

// Host-page conditions the toolbar survives, its ARIA menu structure, and a reduced toolbar.json.
const pill = (p: Page) => p.locator('berth-toolbar .pill')

async function ready(p: Page) {
  await p.setViewportSize({ width: 800, height: 600 })
  await p.goto('/')
  await expect(pill(p)).toBeVisible()
  await p.waitForTimeout(400)
}

for (const rule of ['body { transform: translateZ(0) }', 'body { filter: saturate(1) }', 'body { contain: paint }']) {
  test(`stays pinned to the viewport when the page sets ${rule}`, async ({ page }) => {
    await ready(page)
    // A long page, then the common GPU / theming tricks on <body>.
    await page.addStyleTag({ content: `main { min-height: 3000px } ${rule}` })
    await page.evaluate(() => window.scrollTo(0, 2000))
    await page.waitForTimeout(200)
    const box = await pill(page).boundingBox()
    expect(box, 'pill has a box').not.toBeNull()
    // Bottom of the viewport, 16 px gap.
    expect(box!.y + box!.height).toBeGreaterThan(600 - 80)
    expect(box!.y + box!.height).toBeLessThanOrEqual(600)
  })
}

test('survives an app that re-renders <body> children', async ({ page }) => {
  await ready(page)
  // e.g. a framework that hydrates into body, or a page that swaps body.innerHTML on navigation.
  await page.evaluate(() => {
    document.body.innerHTML = '<main><h1>after client-side navigation</h1></main>'
  })
  await page.waitForTimeout(200)
  await expect(page.locator('berth-toolbar')).toHaveCount(1)
})

test('the ARIA menu has only menu items and separators as children', async ({ page }) => {
  await ready(page)
  await pill(page).click()
  const bad = await page.evaluate(() => {
    const m = document.querySelector('berth-toolbar')!.shadowRoot!.querySelector('[role=menu]')!
    return Array.from(m.children)
      .filter((c) => !['menuitem', 'separator', 'group', 'none', 'presentation'].includes(c.getAttribute('role') || ''))
      .map((c) => c.className)
  })
  expect(bad).toEqual([])
})

test('survives the whole document being re-rendered', async ({ page }) => {
  await ready(page)
  await page.evaluate(() => {
    document.documentElement.replaceChildren(document.createElement('head'), Object.assign(document.createElement('body'), { innerHTML: '<main>swapped</main>' }))
  })
  await expect(page.locator('berth-toolbar')).toHaveCount(1)
  await expect(pill(page)).toBeVisible()
})

test('renders a reduced toolbar.json (no commit, pull request or panel links)', async ({ page }) => {
  const body = JSON.stringify({ host: 'pr-7.example.test', env: { name: 'pr-7', kind: 'preview' }, status: 'live', protected: false })
  await page.route('**/_berth/toolbar.json', (r) => r.fulfill({ status: 200, contentType: 'application/json', body }))
  await ready(page)
  await expect(pill(page)).toContainText('pr-7')
  await pill(page).click()
  const menu = page.locator('berth-toolbar [role=menu]')
  await expect(menu.getByRole('menuitem')).toHaveCount(1)
  // No commit: no "no commit message" line, just where this is.
  await expect(page.locator('berth-toolbar .msg')).toHaveCount(0)
  await expect(page.locator('berth-toolbar .meta')).toHaveText('pr-7.example.test')
})
