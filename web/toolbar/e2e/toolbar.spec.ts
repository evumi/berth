import { expect, test, type Page } from '@playwright/test'

// Toolbar behaviour and screenshots, against a page served through the edge proxy (see
// playwright.toolbar.config.ts). Locators pierce the toolbar's open shadow root.
const shots = new URL('../../screenshots/', import.meta.url).pathname

const pill = (p: Page) => p.locator('berth-toolbar .pill')
const menu = (p: Page) => p.locator('berth-toolbar .menu')
const handle = (p: Page) => p.locator('berth-toolbar .handle')

async function info(p: Page) {
  const res = await p.request.get('/_berth/toolbar.json')
  expect(res.ok()).toBeTruthy()
  return (await res.json()) as {
    host: string
    env: { name: string }
    branch: string
    commit: { sha: string; message: string }
    protected: boolean
    links: Record<string, string>
  }
}

async function ready(p: Page, path = '/') {
  await p.goto(path)
  await expect(pill(p)).toBeVisible()
  // Entry animation is 220 ms; let it settle before measuring or capturing.
  await p.waitForTimeout(400)
}

const desktop = { width: 1280, height: 800 }
const mobile = { width: 360, height: 740 }

for (const [name, viewport] of [
  ['desktop', desktop],
  ['mobile', mobile],
] as const) {
  for (const scheme of ['light', 'dark'] as const) {
    test(`pill ${name} ${scheme}`, async ({ page }) => {
      await page.setViewportSize(viewport)
      await page.emulateMedia({ colorScheme: scheme, reducedMotion: 'reduce' })
      const i = await info(page)
      await ready(page)
      await expect(pill(page)).toContainText(i.env.name)
      await expect(pill(page)).toContainText(i.commit.sha.slice(0, 7))
      const box = (await pill(page).boundingBox())!
      // Bottom center, inside the 16 px gutters.
      expect(box.x).toBeGreaterThanOrEqual(16)
      expect(box.x + box.width).toBeLessThanOrEqual(viewport.width - 16)
      expect(Math.abs(box.x + box.width / 2 - viewport.width / 2)).toBeLessThanOrEqual(1)
      expect(viewport.height - (box.y + box.height)).toBeCloseTo(16, 0)
      await page.screenshot({ path: `${shots}toolbar-${name}${scheme === 'dark' ? '-dark' : ''}.png` })
      if (name === 'desktop') {
        await pill(page).click()
        await expect(menu(page)).toBeVisible()
        await expect(menu(page)).toContainText(i.commit.message.split('\n')[0]!.slice(0, 20))
        await page.waitForTimeout(250)
        await page.screenshot({ path: `${shots}toolbar-menu-desktop${scheme === 'dark' ? '-dark' : ''}.png` })
      }
    })
  }
}

test('menu items, link targets and locale (zh)', async ({ page }) => {
  const i = await info(page)
  await ready(page)
  await pill(page).click()
  const items = menu(page).getByRole('menuitem')
  await expect(items.first()).toHaveText('在 Berth 中打开')
  await expect(menu(page).getByRole('menuitem', { name: '查看部署日志' })).toHaveAttribute('href', i.links.logs!)
  const open = menu(page).getByRole('menuitem', { name: '在 Berth 中打开' })
  await expect(open).toHaveAttribute('target', '_blank')
  await expect(open).toHaveAttribute('rel', 'noopener noreferrer')
  await expect(menu(page).getByRole('menuitem', { name: '隐藏工具栏' })).toBeVisible()
  // Signing out is a POST (a button), not a link a third-party page could load.
  if (i.protected) await expect(menu(page).getByRole('menuitem', { name: '退出预览登录' })).not.toHaveAttribute('href', /.*/)
})

test.describe('english', () => {
  test.use({ locale: 'en-US' })
  test('locale (en)', async ({ page }) => {
    await ready(page)
    await pill(page).click()
    await expect(menu(page).getByRole('menuitem').first()).toHaveText('Open in Berth')
    await expect(menu(page).getByRole('menuitem', { name: 'Hide toolbar' })).toBeVisible()
  })
})

test('keyboard: Tab to the pill, Enter opens, arrows move, Escape closes', async ({ page }) => {
  await ready(page)
  let onPill = false
  for (let n = 0; n < 30 && !onPill; n++) {
    await page.keyboard.press('Tab')
    onPill = await page.evaluate(() => document.querySelector('berth-toolbar')?.shadowRoot?.activeElement?.classList.contains('pill') ?? false)
  }
  expect(onPill).toBe(true)
  await expect(pill(page)).toHaveAttribute('aria-expanded', 'false')
  await page.keyboard.press('Enter')
  await expect(menu(page)).toBeVisible()
  await expect(pill(page)).toHaveAttribute('aria-expanded', 'true')
  const items = menu(page).getByRole('menuitem')
  await expect(items.nth(0)).toBeFocused()
  await page.keyboard.press('ArrowDown')
  await expect(items.nth(1)).toBeFocused()
  await page.keyboard.press('ArrowUp')
  await page.keyboard.press('ArrowUp')
  await expect(items.last()).toBeFocused()
  await page.keyboard.press('Escape')
  await expect(menu(page)).toBeHidden()
  await expect(pill(page)).toBeFocused()
  // ArrowUp on the pill opens on the last item.
  await page.keyboard.press('ArrowUp')
  await expect(items.last()).toBeFocused()
  await page.keyboard.press('Escape')
})

test('hide persists per host across reloads; the handle restores it', async ({ page }) => {
  await page.setViewportSize(desktop)
  await ready(page)
  await pill(page).click()
  await menu(page).getByRole('menuitem', { name: '隐藏工具栏' }).click()
  await expect(pill(page)).toBeHidden()
  await expect(handle(page)).toBeVisible()
  await page.mouse.move(0, 0)
  await page.waitForTimeout(250)
  await page.screenshot({ path: `${shots}toolbar-hidden-desktop.png` })
  await page.reload()
  await expect(handle(page)).toBeVisible()
  await expect(pill(page)).toBeHidden()
  await handle(page).click()
  await expect(pill(page)).toBeVisible()
  await page.reload()
  await expect(pill(page)).toBeVisible()
  await expect(handle(page)).toBeHidden()
})

test('outside click closes the menu', async ({ page }) => {
  await ready(page)
  await pill(page).click()
  await expect(menu(page)).toBeVisible()
  await page.mouse.click(40, 200)
  await expect(menu(page)).toBeHidden()
})

test('makes no request outside its own origin', async ({ page, baseURL }) => {
  const origin = new URL(baseURL!).origin
  const urls: string[] = []
  page.on('request', (r) => urls.push(r.url()))
  await ready(page)
  await pill(page).click()
  await page.waitForTimeout(300)
  expect(urls.length).toBeGreaterThan(0)
  expect(urls.filter((u) => new URL(u).origin !== origin)).toEqual([])
  expect(urls.some((u) => u.endsWith('/_berth/toolbar.json'))).toBe(true)
})

test('app CSS cannot restyle the toolbar', async ({ page }) => {
  const evil = '<style>* { color: red !important; font-size: 40px !important; font-family: serif !important; display: inline !important; position: static !important; }</style>'
  await page.route('**/*', async (route) => {
    if (route.request().resourceType() !== 'document') return route.continue()
    const res = await route.fetch()
    const body = (await res.text()).replace(/<\/head>/i, `${evil}</head>`)
    await route.fulfill({ response: res, body, headers: { ...res.headers(), 'content-length': String(Buffer.byteLength(body)) } })
  })
  await ready(page)
  const s = await pill(page).evaluate((el) => {
    const c = getComputedStyle(el)
    const env = getComputedStyle(el.querySelector('.env')!)
    return { color: env.color, fontSize: env.fontSize, display: c.display, height: el.getBoundingClientRect().height }
  })
  expect(s.color).not.toBe('rgb(255, 0, 0)')
  expect(s.fontSize).toBe('12px')
  expect(s.display).toBe('flex')
  expect(s.height).toBe(40)
  const host = await page.locator('berth-toolbar').evaluate((el) => getComputedStyle(el).position)
  expect(host).toBe('fixed')
})

test('toolbar styles do not leak into the page', async ({ page }) => {
  const probe = () =>
    page.evaluate(() => {
      const pick = (el: Element | null) => {
        if (!el) return null
        const c = getComputedStyle(el)
        return [c.color, c.fontSize, c.fontFamily, c.margin, c.padding, c.boxSizing, c.display].join('|')
      }
      return {
        body: pick(document.body),
        first: pick(document.body.firstElementChild),
        sheets: Array.from(document.styleSheets).map((s) => s.href ?? 'inline'),
      }
    })
  await page.route('**/_berth/toolbar.js', (r) => r.abort())
  await page.goto('/')
  const without = await probe()
  await page.unroute('**/_berth/toolbar.js')
  await ready(page)
  const withBar = await probe()
  expect(withBar.body).toBe(without.body)
  expect(withBar.first).toBe(without.first)
  expect(withBar.sheets.some((h) => h.includes('toolbar.css'))).toBe(false)
})

test('renders nothing when toolbar.json is missing or invalid', async ({ page }) => {
  for (const body of ['{not json', '{}', '[]']) {
    await page.route('**/_berth/toolbar.json', (r) => r.fulfill({ status: 200, contentType: 'application/json', body }))
    await page.goto('/')
    await page.waitForTimeout(400)
    await expect(page.locator('berth-toolbar')).toHaveCount(0)
    await page.unroute('**/_berth/toolbar.json')
  }
  await page.route('**/_berth/toolbar.json', (r) => r.fulfill({ status: 404, body: 'no' }))
  await page.goto('/')
  await page.waitForTimeout(400)
  await expect(page.locator('berth-toolbar')).toHaveCount(0)
})

test('drops unsafe links and hides empty ones', async ({ page }) => {
  const i = await info(page)
  const doctored = {
    ...i,
    protected: false,
    pr: null,
    links: { open: 'javascript:alert(1)', logs: i.links.logs, share: '', pr: '' },
    logout: '//evil.example/x',
  }
  await page.route('**/_berth/toolbar.json', (r) => r.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(doctored) }))
  await ready(page)
  await pill(page).click()
  const names = await menu(page).getByRole('menuitem').allTextContents()
  expect(names).toEqual(['查看部署日志', '隐藏工具栏'])
  await expect(menu(page).locator('a[href^="javascript:"]')).toHaveCount(0)
})

test('the script tag is injected by the server, once, before </body>', async ({ request }) => {
  const res = await request.get('/', { headers: { Accept: 'text/html' } })
  const html = await res.text()
  const tags = html.match(/<script src="\/_berth\/toolbar\.js" defer data-berth-toolbar><\/script>/g) ?? []
  expect(tags).toHaveLength(1)
  expect(html.indexOf(tags[0]!)).toBeLessThan(html.lastIndexOf('</body>'))
  expect(Number(res.headers()['content-length'] ?? Buffer.byteLength(html))).toBe(Buffer.byteLength(html))
})

test('renders the reduced metadata of an unprotected host', async ({ page }) => {
  const reduced = { env: { kind: 'preview' }, status: 'live', protected: false, reduced: true }
  await page.route('**/_berth/toolbar.json', (r) => r.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(reduced) }))
  await ready(page)
  await expect(pill(page).locator('.env')).toHaveText('preview')
  await pill(page).click()
  expect(await menu(page).getByRole('menuitem').allTextContents()).toEqual(['隐藏工具栏'])
})

test('mounts once even when the script runs twice', async ({ page }) => {
  await ready(page)
  await page.addScriptTag({ url: '/_berth/toolbar.js' })
  await page.waitForTimeout(400)
  await expect(page.locator('berth-toolbar')).toHaveCount(1)
})

test('follows the deployment on an open page, and waits while the menu is open', async ({ page }) => {
  const base = await info(page)
  let body = { ...base, status: 'switching', commit: { sha: '9f7f8be53e15fe7d17b9066c6baf9f6feba00e68', message: 'old' } }
  await page.route('**/_berth/toolbar.json', (r) => r.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(body) }))
  await page.clock.install()
  await ready(page)
  await expect(pill(page).locator('.slabel')).toHaveText('切换中')
  await expect(pill(page).locator('.sha')).toHaveText('9f7f8be')

  body = { ...base, status: 'live', commit: { sha: '1c0679b4a022b6cff7b7622c073ed5f592db89f8', message: 'new' } }
  await pill(page).click()
  await page.clock.runFor(6_000)
  // The visitor is in the menu: no re-render under them.
  await expect(menu(page)).toBeVisible()
  await expect(pill(page).locator('.sha')).toHaveText('9f7f8be')

  await page.keyboard.press('Escape')
  await pill(page).blur()
  await page.clock.runFor(31_000)
  await expect(pill(page).locator('.slabel')).toHaveText('运行中')
  await expect(pill(page).locator('.sha')).toHaveText('1c0679b')
  await expect(page.locator('berth-toolbar')).toHaveCount(1)
})
