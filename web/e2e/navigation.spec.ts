import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'
import { en } from '../src/i18n/en'
import { selectOption } from './select'

// Navigation, keyboard and small-screen layout checks against the mock backend (no screenshots).

const ORG = '/o/org_harbor'
const phone = { width: 390, height: 844 }

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth_lang', 'zh')
  })
})

const cmdInput = (page: Page) => page.getByRole('combobox', { name: zh.nav.searchLabel })

/** No element pushes the page wider than the viewport. */
async function expectNoHorizontalOverflow(page: Page) {
  const { scroll, client } = await page.evaluate(() => ({
    scroll: document.documentElement.scrollWidth,
    client: document.documentElement.clientWidth,
  }))
  expect(scroll, 'page scrolls sideways').toBeLessThanOrEqual(client)
}

for (const width of [1440, phone.width]) {
  test(`public navigation from the signed-in console at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 })
    await page.goto(ORG)
    const mobile = width === phone.width
    const publicLink = async (name: string) => {
      const header = page.getByRole('banner')
      if (mobile) {
        await header.getByRole('button', { name: zh.nav.menu }).click()
        return page.getByRole('dialog').getByRole('link', { name, exact: true })
      }
      await header.getByRole('button', { name: new RegExp(zh.nav.account) }).click()
      return page.getByRole('menuitem', { name, exact: true })
    }

    await (await publicLink('文档')).click()
    await expect(page).toHaveURL(/\/docs\/cli\/install$/)
    await page.getByRole('link', { name: '控制台', exact: true }).click()
    await expect(page).toHaveURL(new RegExp(ORG + '$'))

    await (await publicLink('Berth 首页')).click()
    await expect(page).toHaveURL(/\/$/)
    await expect(page.getByRole('navigation', { name: '主导航' })).toBeVisible()
    await page.reload()
    await expect(page.getByRole('navigation', { name: '主导航' })).toBeVisible()
    await page.getByRole('link', { name: '控制台', exact: true }).click()
    await expect(page).toHaveURL(new RegExp(ORG + '$'))
  })
}

test('public navigation for a signed-out visitor and a fresh install', async ({ page }) => {
  await page.goto('/?mock=loggedout')
  await expect(page.getByRole('navigation', { name: '主导航' })).toBeVisible()
  await page.getByRole('link', { name: '控制台', exact: true }).click()
  await expect(page).toHaveURL(/\/login$/)
  await page.goto('/?mock=fresh')
  await expect(page).toHaveURL(/\/setup$/)
})

test('team settings submenu expands and preserves the selected child', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto(`${ORG}/settings`)
  const sidebar = page.locator('aside.app-sidebar')
  const toggle = sidebar.getByRole('button', { name: zh.nav.settings, exact: true })
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  await expect(sidebar.locator('.scope-link[aria-current="page"]')).toHaveText(zh.orgSettings.tabs.general)
  await toggle.click()
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await expect(sidebar.getByRole('link', { name: zh.orgSettings.tabs.notifications, exact: true })).toHaveCount(0)
  await toggle.click()
  await sidebar.getByRole('link', { name: zh.orgSettings.tabs.notifications, exact: true }).click()
  await expect(page).toHaveURL(/settings\/notifications$/)
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  await expect(sidebar.locator('.scope-link[aria-current="page"]')).toHaveText(zh.orgSettings.tabs.notifications)
  await expectNoHorizontalOverflow(page)
})

test('team switching belongs to the sidebar and mobile drawer, with no header scopes', async ({ page }) => {
  for (const width of [1440, 900, 390]) {
    await page.setViewportSize({ width, height: 900 })
    for (const path of [ORG, `${ORG}/settings`, `${ORG}/projects/prj_shop`, `${ORG}/services/svc_web`]) {
      await page.goto(path)
      const header = page.getByRole('banner')
      for (const name of [zh.nav.scope, zh.nav.switchOrg]) {
        await expect(header.getByRole('button', { name: new RegExp(name), includeHidden: true })).toHaveCount(0)
      }
      await expect(header.getByRole('link', { name: '港湾科技', includeHidden: true })).toHaveCount(0)
      // Service pages keep project and sibling services one click away in a header breadcrumb
      // (from md up); no other page puts a project or service scope in the header.
      const crumbs = header.getByRole('navigation', { name: zh.nav.breadcrumb, includeHidden: true })
      const onService = path.includes('/services/')
      for (const name of [zh.nav.switchProject, zh.nav.switchService]) {
        await expect(header.getByRole('button', { name: new RegExp(name), includeHidden: true })).toHaveCount(onService ? 1 : 0)
        await expect(crumbs.getByRole('button', { name: new RegExp(name), includeHidden: true })).toHaveCount(onService ? 1 : 0)
      }
      await expect(header.getByRole('link', { name: /在线商城|web/, includeHidden: true })).toHaveCount(onService ? 2 : 0)
      if (onService) await (width >= 768 ? expect(crumbs).toBeVisible() : expect(crumbs).toBeHidden())
      if (width < 640) {
        await page.getByRole('button', { name: zh.nav.menu }).click()
        const teams = page.getByRole('dialog').getByRole('region', { name: zh.nav.switchOrg })
        await expect(teams.getByRole('link', { name: '港湾科技', exact: true })).toHaveAttribute('aria-current', 'page')
        await teams.getByRole('link', { name: 'Side Projects', exact: true }).click()
        await expect(page).toHaveURL(/\/o\/org_side$/)
        await expect(page.getByRole('dialog')).toHaveCount(0)
      } else {
        const sidebar = page.locator('aside.app-sidebar')
        const switcher = sidebar.getByRole('button', { name: zh.nav.scope, exact: true })
        await expect(switcher).toHaveCount(1)
        await expect(switcher).toBeVisible()
        await expect(sidebar.getByRole('link', { name: zh.nav.allProjects, exact: true })).toHaveCount(0)
        for (const compact of [false, true]) {
          if (compact) await sidebar.getByRole('button', { name: zh.nav.collapseSidebar, exact: true }).click()
          await expect(switcher).toBeVisible()
          await switcher.click()
          const popover = page.getByRole('dialog', { name: zh.nav.scope, exact: true })
          await expect(popover.getByRole('link', { name: zh.nav.allProjects, exact: true })).toBeVisible()
          const teams = popover.getByRole('list', { name: zh.nav.switchOrg })
          await expect(teams.getByRole('button', { name: '港湾科技', exact: true })).toHaveAttribute('aria-current', 'true')
          // The project pane opens beside the sidebar, not over it.
          const [panel, side] = await Promise.all([popover.boundingBox(), sidebar.boundingBox()])
          // Sub-pixel layout differs between machines; allow 2px.
          expect(panel!.x).toBeGreaterThanOrEqual(side!.x + side!.width - 2)
          await page.keyboard.press('Escape')
          await expect(popover).toHaveCount(0)
          await expect(switcher).toBeFocused()
        }
        await sidebar.getByRole('button', { name: zh.nav.expandSidebar, exact: true }).click()
      }
    }
  }
})

test('scope team selection loads only that team without navigating and recovers from a failed fetch', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto(`${ORG}/services/svc_web/logs`)
  await expect(page.locator('aside.app-sidebar').getByRole('button', { name: zh.nav.scope, exact: true })).toBeVisible()
  await page.evaluate(async () => {
    const { api } = await import(/* @vite-ignore */ '/src/lib/api.ts' as string)
    const { projects } = await import(/* @vite-ignore */ '/src/mock/fixtures.ts' as string)
    projects.push({ ...projects[0], id: 'prj_side_scope', org_id: 'org_side', name: 'Side scope project' })
    const original = api.projects
    let release!: () => void
    const held = new Promise<void>((resolve) => { release = resolve })
    const state = { release, fail: true, calls: [] as string[] }
    Object.assign(window, { scopeProbe: state })
    api.projects = async (org: string) => {
      state.calls.push(org)
      if (org === 'org_side') {
        await held
        if (state.fail) throw new Error('Scope projects unavailable')
      }
      return original(org)
    }
  })
  const trigger = page.locator('aside.app-sidebar').getByRole('button', { name: zh.nav.scope, exact: true })
  await trigger.click()
  const popover = page.getByRole('dialog', { name: zh.nav.scope, exact: true })
  const team = popover.getByRole('list', { name: zh.nav.switchOrg }).getByRole('button', { name: 'Side Projects', exact: true })
  await team.click()
  await expect(page).toHaveURL(new RegExp(`${ORG}/services/svc_web/logs$`))
  await expect(team).toHaveAttribute('aria-current', 'true')
  // Loading is a skeleton list announced as a status, not visible text.
  await expect(popover.getByRole('status', { name: zh.common.loading, exact: true })).toBeVisible()
  await expect(popover.getByRole('link', { name: '在线商城', exact: true })).toHaveCount(0)
  await expect(popover.getByRole('link', { name: 'web', exact: true })).toHaveCount(0)
  await expect(popover.getByRole('link', { name: zh.nav.allProjects, exact: true })).toHaveAttribute('href', '/o/org_side')
  await page.evaluate(() => (window as any).scopeProbe.release())
  await expect(popover.getByRole('button', { name: zh.common.retry, exact: true })).toBeVisible({ timeout: 15000 })
  await page.evaluate(() => { (window as any).scopeProbe.fail = false })
  await popover.getByRole('button', { name: zh.common.retry, exact: true }).click()
  const project = popover.getByRole('link', { name: 'Side scope project', exact: true })
  await expect(project).toHaveAttribute('href', '/o/org_side/projects/prj_side_scope')
  await expect(project).not.toHaveAttribute('aria-current', 'page')
  expect(await page.evaluate(() => (window as any).scopeProbe.calls)).toContain('org_side')
  await project.click()
  await expect(page).toHaveURL(/\/o\/org_side\/projects\/prj_side_scope$/)
  await expect(trigger).toContainText('Side scope project')
  await trigger.click()
  await expect(popover.getByRole('link', { name: 'Side scope project', exact: true })).toHaveAttribute('aria-current', 'page')
})

test.describe('cold route chunks keep the sidebar visible', () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  for (const target of [
    { start: `${ORG}/services/svc_web`, path: '/services/svc_web/logs', module: 'o.$org.services.$service.logs.tsx' },
    { start: ORG, path: '/audit', module: 'o.$org.audit.tsx' },
  ]) test(target.module, async ({ page }) => {
    let release!: () => void
    const held = new Promise<void>((resolve) => { release = resolve })
    let requested = false
    // Hold the actual first component import, before hover/intent preload can warm it.
    await page.route((url) => decodeURIComponent(url.pathname).endsWith(target.module) && url.search.includes('tsr-split'), async (route) => {
      requested = true
      await held
      await route.continue()
    })
    try {
      await page.goto(target.start)
      const sidebar = page.locator('aside.app-sidebar')
      const link = sidebar.locator(`a[href$="${target.path}"]`).first()
      await expect(link).toBeVisible()
      await page.evaluate(() => {
        const aside = document.querySelector('aside.app-sidebar')!
        const nav = aside.querySelector('nav')!
        const state = { aside, nav, failed: false, frames: 0, running: true }
        Object.assign(window, { __sidebarProbe: state })
        const sample = () => {
          if (!state.running) return
          state.frames++
          for (const el of [aside, nav]) {
            if (!el.isConnected || el.getBoundingClientRect().width === 0 || el.getBoundingClientRect().height === 0 || getComputedStyle(el).visibility === 'hidden') state.failed = true
          }
          requestAnimationFrame(sample)
        }
        requestAnimationFrame(sample)
      })
      // DOM click avoids Playwright's hover starting an intent preload first.
      await link.evaluate((el: HTMLAnchorElement) => el.click())
      await expect.poll(() => requested).toBe(true)
      // Outlast the router's normal pending threshold with the import still unresolved.
      await page.waitForTimeout(1600)
      release()
      await expect(page).toHaveURL(new RegExp(`${target.path}$`))
      await expect(page.locator('main .animate-skeleton')).toHaveCount(0)
      const result = await page.evaluate(() => {
        const state = (window as unknown as { __sidebarProbe: { aside: Element; nav: Element; failed: boolean; frames: number; running: boolean } }).__sidebarProbe
        state.running = false
        return { failed: state.failed, frames: state.frames, same: state.aside === document.querySelector('aside.app-sidebar') && state.nav === document.querySelector('aside.app-sidebar nav') }
      })
      expect(result.frames).toBeGreaterThan(1)
      expect(result.failed).toBe(false)
      expect(result.same).toBe(true)
      await expect(sidebar.locator('nav [aria-current="page"]')).toHaveCount(1)
    } finally {
      release()
    }
  })
})

test.describe('phone: the way back from a service', () => {
  test.use({ viewport: phone })

  test('the service header links back to its project', async ({ page }) => {
    await page.goto(`${ORG}/services/svc_web/logs`)
    const back = page.getByRole('link', { name: zh.nav.backTo('在线商城') })
    await expect(back).toBeVisible()
    await back.click()
    await expect(page).toHaveURL(/\/projects\/prj_shop$/)
    await expect(page.getByRole('heading', { name: '在线商城', level: 1 })).toBeVisible()
  })

  test('the menu shows team → project → service, each with its siblings', async ({ page }) => {
    await page.goto(`${ORG}/services/svc_web`)
    await page.getByRole('button', { name: zh.nav.menu }).click()
    const scope = page.getByRole('dialog').getByRole('navigation', { name: zh.nav.scope })
    const level = (name: string) => scope.getByRole('region', { name })
    await expect(level(zh.nav.switchOrg).getByRole('link', { name: '港湾科技' })).toHaveAttribute('aria-current', 'page')
    await expect(level(zh.nav.switchProject).getByRole('link', { name: '在线商城' })).toHaveAttribute('aria-current', 'page')
    await expect(level(zh.nav.switchProject).getByRole('link', { name: '技术博客' })).toBeVisible()
    await expect(level(zh.nav.switchService).getByRole('link', { name: 'web', exact: true })).toHaveAttribute('aria-current', 'page')
    // A sibling service is one tap away, and the menu closes behind it.
    await level(zh.nav.switchService).getByRole('link', { name: 'api', exact: true }).click()
    await expect(page).toHaveURL(/\/services\/svc_api$/)
    await expect(page.getByRole('dialog')).toHaveCount(0)
    await expect(page.getByRole('heading', { name: 'api', level: 1 })).toBeVisible()
  })

  test('a project page menu has the team and project levels, no service level', async ({ page }) => {
    await page.goto(`${ORG}/projects/prj_shop`)
    await page.getByRole('button', { name: zh.nav.menu }).click()
    const scope = page.getByRole('dialog').getByRole('navigation', { name: zh.nav.scope })
    await expect(scope.getByRole('region', { name: zh.nav.switchProject })).toBeVisible()
    await expect(scope.getByRole('region', { name: zh.nav.switchService })).toHaveCount(0)
    await scope.getByRole('link', { name: '技术博客' }).click()
    await expect(page).toHaveURL(/\/projects\/prj_blog$/)
  })
})

test('one sidebar selector switches services and projects without header breadcrumbs', async ({ page }) => {
  for (const width of [700, 1024, 1440]) {
    await page.setViewportSize({ width, height: 900 })
    await page.goto(`${ORG}/services/svc_web`)
    const sidebar = page.locator('aside.app-sidebar')
    const switcher = sidebar.getByRole('button', { name: zh.nav.scope, exact: true })
    await expect(switcher).toHaveCount(1)
    await expect(switcher).toContainText('港湾科技')
    await expect(switcher).toContainText('在线商城')
    await expect(page.getByRole('banner').getByRole('button', { name: zh.nav.scope, exact: true })).toHaveCount(0)
    await switcher.click()
    const popover = page.getByRole('dialog', { name: zh.nav.scope, exact: true })
    // Like Vercel's switcher it scopes team and project only; services stay in the page nav.
    await expect(popover.getByRole('link', { name: 'web', exact: true })).toHaveCount(0)
    await expect(popover.getByRole('link', { name: '在线商城', exact: true })).toHaveAttribute('aria-current', 'page')
    await popover.getByRole('link', { name: '在线商城', exact: true }).click()
    await expect(page).toHaveURL(/\/projects\/prj_shop$/)
    await switcher.click()
    await expect(popover.getByRole('link', { name: 'api', exact: true })).toHaveCount(0)
    await popover.getByRole('link', { name: '技术博客', exact: true }).click()
    await expect(page).toHaveURL(/\/projects\/prj_blog$/)
    await switcher.click()
    await popover.getByRole('link', { name: zh.nav.allProjects, exact: true }).click()
    await expect(page).toHaveURL(new RegExp(`${ORG}$`))
  }
})

test.describe('phone: forms stay inside the screen', () => {
  test.use({ viewport: phone })

  // English labels are the longer ones: the scope select and the build switch overflowed there.
  for (const [lang, m] of [['zh', zh], ['en', en]] as const)
  test(`a draft variable row fits its editing region (${lang})`, async ({ page }) => {
    await page.addInitScript((l) => localStorage.setItem('berth_lang', l), lang)
    await page.goto(`${ORG}/services/svc_web/variables`)
    await page.getByRole('button', { name: m.variables.add }).first().click()
    const key = page.getByPlaceholder('DATABASE_URL')
    await expect(key).toBeVisible()
    await key.fill('A_VERY_LONG_VARIABLE_NAME_THAT_WOULD_PUSH_THE_ROW_WIDER_THAN_THE_CARD')
    const main = page.getByRole('main')
    const row = main.locator('div').filter({ has: key }).filter({ has: page.getByRole('button', { name: m.common.remove, exact: true }) }).last()
    // The editing region contains the draft and its Save action, regardless of surface styling.
    const region = main.locator('div').filter({ has: key }).filter({ has: page.getByRole('button', { name: m.common.save, exact: true }) }).last()
    const rowBounds = await row.boundingBox()
    const regionBounds = await region.boundingBox()
    expect(rowBounds).not.toBeNull()
    expect(regionBounds).not.toBeNull()
    expect(rowBounds!.x + rowBounds!.width).toBeLessThanOrEqual(regionBounds!.x + regionBounds!.width + 0.5)
    expect(rowBounds!.x).toBeGreaterThanOrEqual(regionBounds!.x - 0.5)
    await expect(page.getByRole('main').getByRole('combobox', { name: m.variables.scope }).first()).toBeInViewport({ ratio: 1 })
    await expect(page.getByRole('main').getByRole('button', { name: m.common.remove }).first()).toBeInViewport({ ratio: 1 })
    await expectNoHorizontalOverflow(page)
  })

  for (const [what, path] of [
    ['service settings', `${ORG}/services/svc_worker/settings`],
    ['domains', `${ORG}/services/svc_web/domains`],
    ['team settings', `${ORG}/settings`],
    ['notifications', `${ORG}/settings/notifications`],
    ['backup storage', `${ORG}/settings/backups`],
    ['new service wizard', `${ORG}/projects/prj_shop/new?gh=none`],
    ['add a database', `${ORG}/projects/prj_shop/database`],
    ['compose import', `${ORG}/projects/prj_shop/compose`],
    ['members', `${ORG}/members`],
    ['audit', `${ORG}/audit`],
  ] as const)
  for (const lang of ['zh', 'en'] as const) {
    test(`${what} does not scroll sideways (${lang})`, async ({ page }) => {
      await page.addInitScript((l) => localStorage.setItem('berth_lang', l), lang)
      await page.goto(path)
      await expect(page.getByRole('main')).toBeVisible()
      await page.waitForLoadState('networkidle')
      await expectNoHorizontalOverflow(page)
    })
  }
})

test.describe('command menu', () => {
  test.use({ viewport: { width: 1440, height: 520 } })

  test('the keyboard selection scrolls into view and stays the active descendant', async ({ page }) => {
    await page.goto(`${ORG}`)
    await expect(page.getByRole('heading', { name: '项目', exact: true })).toBeVisible()
    await page.keyboard.press('Control+k')
    const input = cmdInput(page)
    await expect(input).toBeFocused()
    const list = page.locator('#cmd-list')
    const options = list.getByRole('option')
    const n = await options.count()
    expect(n).toBeGreaterThan(6)
    // The list is shorter than its content at this height.
    expect(await list.evaluate((el) => el.scrollHeight > el.clientHeight)).toBe(true)
    for (let i = 0; i < n - 1; i++) await input.press('ArrowDown')
    const last = options.last()
    await expect(last).toHaveAttribute('aria-selected', 'true')
    await expect(input).toHaveAttribute('aria-activedescendant', (await last.getAttribute('id'))!)
    const inList = async (o: typeof last) => {
      const [lb, ob] = [await list.boundingBox(), await o.boundingBox()]
      return ob!.y >= lb!.y - 1 && ob!.y + ob!.height <= lb!.y + lb!.height + 1
    }
    expect(await inList(last)).toBe(true)
    // And back up to the first one.
    for (let i = 0; i < n - 1; i++) await input.press('ArrowUp')
    await expect(options.first()).toHaveAttribute('aria-selected', 'true')
    expect(await inList(options.first())).toBe(true)
    // Every id the input points at exists.
    const id = await input.getAttribute('aria-activedescendant')
    await expect(page.locator(`[id="${id}"]`)).toHaveAttribute('role', 'option')
  })

  test('each page is listed once', async ({ page }) => {
    await page.goto(`${ORG}`)
    await expect(page.getByRole('heading', { name: '项目', exact: true })).toBeVisible()
    await page.keyboard.press('Control+k')
    const input = cmdInput(page)
    const options = page.locator('#cmd-list').getByRole('option')
    const ids = await options.evaluateAll((elements) => elements.map((element) => element.id))
    expect(new Set(ids).size).toBe(ids.length)
    await input.fill(zh.nav.settings)
    await expect(page.getByRole('option', { name: zh.nav.settings, exact: true })).toHaveCount(1)
  })

  test('Ctrl+K does nothing while another dialog or menu is open', async ({ page }) => {
    await page.goto(`${ORG}/members`)
    await page.getByRole('button', { name: zh.common.remove, exact: true }).first().click()
    await expect(page.getByRole('dialog')).toBeVisible()
    await page.keyboard.press('Control+k')
    await expect(cmdInput(page)).toHaveCount(0)
    await page.keyboard.press('Escape')
    await expect(page.getByRole('dialog')).toHaveCount(0)

    await page.getByRole('button', { name: zh.nav.help }).click()
    await expect(page.getByRole('menu')).toBeVisible()
    await page.keyboard.press('Control+k')
    await expect(cmdInput(page)).toHaveCount(0)
    await page.keyboard.press('Escape')

    // With nothing else open it toggles.
    await page.keyboard.press('Control+k')
    await expect(cmdInput(page)).toBeVisible()
    await page.keyboard.press('Control+k')
    await expect(cmdInput(page)).toHaveCount(0)
  })

  test('Ctrl+K another handler already took is left alone', async ({ page }) => {
    await page.goto(`${ORG}`)
    await expect(page.getByRole('heading', { name: '项目', exact: true })).toBeVisible()
    await page.evaluate(() =>
      document.addEventListener('keydown', (e) => {
        if (e.key === 'k') e.preventDefault()
      }),
    )
    await page.keyboard.press('Control+k')
    await page.waitForTimeout(200)
    await expect(cmdInput(page)).toHaveCount(0)
  })

  test('the shortcut hint says Ctrl K off Apple devices', async ({ page }) => {
    await page.addInitScript(() => {
      Object.defineProperty(navigator, 'platform', { configurable: true, value: 'Linux x86_64' })
      Object.defineProperty(navigator, 'userAgentData', { configurable: true, value: { platform: 'Linux' } })
    })
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto(`${ORG}`)
    const search = page.getByRole('banner').getByRole('button', { name: zh.nav.searchLabel }).first()
    await expect(search).toContainText('Ctrl K')
    await expect(search).not.toContainText('⌘')
    await page.getByRole('button', { name: zh.nav.help }).click()
    await expect(page.getByRole('menuitem', { name: new RegExp(zh.nav.commandMenu) })).toContainText('Ctrl K')
  })
})

test.describe('project tabs follow the URL', () => {
  test.use({ viewport: { width: 1440, height: 900 } })
  const tabs = (page: Page) => page.getByRole('navigation', { name: zh.nav.services })
  // A modal dialog hides the rest of the page from the accessibility tree.
  const current = (page: Page) => page.getByRole('navigation', { name: zh.nav.services, includeHidden: true }).locator('[aria-current="page"]')
  const sections = (page: Page) => tabs(page).locator('.settings-submenu')

  test('Services, Previews and Settings each become current', async ({ page }) => {
    await page.goto(`${ORG}/projects/prj_shop`)
    await expect(current(page)).toHaveText(zh.nav.services)

    await tabs(page).getByRole('link', { name: zh.nav.previews }).click()
    await expect(page).toHaveURL(/#previews$/)
    await expect(current(page)).toHaveText(zh.nav.previews)
    await expect(page.locator('#previews')).toBeInViewport()

    // Settings expands in the sidebar; only the selected section is current.
    await tabs(page).getByRole('button', { name: zh.nav.settings, exact: true }).click()
    await sections(page).getByRole('link', { name: zh.projectSettings.nav.general, exact: true }).click()
    await expect(page).toHaveURL(/\/projects\/prj_shop\/settings$/)
    await expect(page.getByRole('heading', { name: zh.projectSettings.title, level: 1 })).toBeVisible()
    await expect(current(page)).toHaveText(zh.projectSettings.nav.general)
    await expect(sections(page).locator('[aria-current="page"]')).toHaveText(zh.projectSettings.nav.general)
    for (const [key, path] of [
      ['previews', '/settings/previews'],
      ['config', '/settings/config'],
      ['capabilities', '/settings/capabilities'],
      ['advanced', '/settings/advanced'],
    ] as const) {
      await sections(page).getByRole('link', { name: zh.projectSettings.nav[key] }).click()
      await expect(page).toHaveURL(new RegExp(`/projects/prj_shop${path}$`))
      await expect(sections(page).locator('[aria-current="page"]')).toHaveText(zh.projectSettings.nav[key])
      await expect(current(page)).toHaveText(zh.projectSettings.nav[key])
    }

    await tabs(page).getByRole('link', { name: zh.nav.services }).click()
    await expect(current(page)).toHaveText(zh.nav.services)

    // The header's gear goes to the settings page too.
    await page.getByRole('link', { name: zh.project.settings }).click()
    await expect(page).toHaveURL(/\/projects\/prj_shop\/settings$/)
  })

  test('old ?settings=1 links land on the settings page, and Back skips them', async ({ page }) => {
    await page.goto(`${ORG}`)
    await page.goto(`${ORG}/projects/prj_shop?settings=1`)
    await expect(page).toHaveURL(/\/projects\/prj_shop\/settings$/)
    await expect(page.getByRole('heading', { name: zh.projectSettings.title, level: 1 })).toBeVisible()
    await expect(current(page)).toHaveText(zh.projectSettings.nav.general)
    await expect(page.getByRole('dialog')).toHaveCount(0)
    await page.goBack()
    await expect(page).toHaveURL(new RegExp(`${ORG}$`))
  })

  test('Previews on a project without them explains how to turn them on', async ({ page }) => {
    await page.goto(`${ORG}/projects/prj_blog`)
    await expect(page.getByText(zh.project.previewsOffTitle)).toHaveCount(0)
    await tabs(page).getByRole('link', { name: zh.nav.previews }).click()
    await expect(current(page)).toHaveText(zh.nav.previews)
    await expect(page.getByText(zh.project.previewsOffTitle)).toBeInViewport()
    await expect(page.getByText(zh.project.previewsOffBody)).toBeVisible()
    await page.getByRole('link', { name: zh.project.previewsOffAction }).click()
    await expect(page).toHaveURL(/\/projects\/prj_blog\/settings\/previews$/)
    await expect(page.getByRole('switch', { name: zh.project.previewsEnabled })).toBeVisible()
  })

  test('capability tabs follow the capabilities, in order', async ({ page }) => {
    const names = async () => (await tabs(page).locator(':scope > a.scope-link, :scope > div > button.scope-link').allTextContents()).map((s) => s.trim())
    // prj_shop: KV, queues and alarms, storage and analytics.
    await page.goto(`${ORG}/projects/prj_shop`)
    await expect(tabs(page).getByRole('link', { name: zh.nav.kv })).toBeVisible()
    expect(await names()).toEqual([zh.nav.services, zh.nav.previews, zh.nav.config, zh.nav.kv, zh.nav.queues, zh.nav.storage, zh.nav.analytics, zh.nav.settings])

    // Turning on alarms alone adds Queues (which hosts them).
    await page.goto(`${ORG}/projects/prj_internal/settings/capabilities`)
    await expect(tabs(page).getByRole('link', { name: zh.nav.queues })).toHaveCount(0)
    await page.getByRole('switch', { name: zh.caps.names.alarms }).click()
    await expect(tabs(page).getByRole('link', { name: zh.nav.queues })).toBeVisible()

    // Cron goes before KV.
    await page.goto(`${ORG}/projects/prj_shop/settings/capabilities`)
    await page.getByRole('switch', { name: zh.caps.names.cron }).click()
    await expect(tabs(page).getByRole('link', { name: zh.nav.cron })).toBeVisible()
    expect(await names()).toEqual([zh.nav.services, zh.nav.previews, zh.nav.config, zh.nav.cron, zh.nav.kv, zh.nav.queues, zh.nav.storage, zh.nav.analytics, zh.nav.settings])

    // Off again: the tab goes, the route stays and explains how to turn it on.
    await page.getByRole('switch', { name: zh.caps.names.cron }).click()
    await expect(tabs(page).getByRole('link', { name: zh.nav.cron })).toHaveCount(0)
    await page.goto(`${ORG}/projects/prj_shop/cron`)
    await expect(page.getByTestId('capability-empty')).toBeVisible()
    await expect(current(page)).toHaveCount(0)
  })

  test('a capability page turns its capability on from the empty state', async ({ page }) => {
    await page.goto(`${ORG}/projects/prj_blog/kv`)
    await expect(page.getByRole('heading', { name: zh.capPage.kv.pitch })).toBeVisible()
    await expect(tabs(page).getByRole('link', { name: zh.nav.kv })).toHaveCount(0)
    await page.getByRole('button', { name: zh.capPage.kv.enable }).click()
    await expect(tabs(page).getByRole('link', { name: zh.nav.kv })).toBeVisible()
    await expect(current(page)).toHaveText(zh.nav.kv)
    await expect(page.getByTestId('capability-empty')).toHaveCount(0)
    // The new instance is being created; the page says so, then shows the (empty) keys.
    await expect(page.getByText(zh.kv.provisioning)).toBeVisible()
    await expect(page.getByText(zh.kv.empty)).toBeVisible({ timeout: 15_000 })
  })

  test('turning off the last Valkey capability asks for the project name', async ({ page }) => {
    await page.goto(`${ORG}/projects/prj_shop/settings/capabilities`)
    // Queues and alarms go first without asking; KV is then the last one.
    for (const n of ['alarms', 'queues'] as const) {
      await page.getByRole('switch', { name: zh.caps.names[n] }).click()
      await expect(page.getByRole('switch', { name: zh.caps.names[n] })).not.toBeChecked()
    }
    await expect(page.getByRole('dialog')).toHaveCount(0)
    await page.getByRole('switch', { name: zh.caps.names.kv }).click()
    const dialog = page.getByRole('dialog', { name: zh.caps.confirmTitle })
    await expect(dialog).toBeVisible()
    const go = dialog.getByRole('button', { name: zh.caps.confirmAction })
    await expect(go).toBeDisabled()
    await dialog.getByRole('textbox').fill('在线')
    await expect(go).toBeDisabled()
    await dialog.getByRole('textbox').fill('在线商城')
    await go.click()
    await expect(dialog).toHaveCount(0)
    await expect(page.getByRole('switch', { name: zh.caps.names.kv })).not.toBeChecked()
    await expect(page.getByTestId('valkey-status')).toHaveText(new RegExp(`${zh.caps.valkeyStatus.deleting}|${zh.caps.valkeyStatus.none}`))
    await expect(page.getByTestId('valkey-status')).toHaveText(zh.caps.valkeyStatus.none, { timeout: 15_000 })
    await expect(tabs(page).getByRole('link', { name: zh.nav.kv })).toHaveCount(0)
  })

  test('with another Valkey capability on, turning one off needs no confirm', async ({ page }) => {
    await page.goto(`${ORG}/projects/prj_shop/settings/capabilities`)
    await expect(page.getByRole('switch', { name: zh.caps.names.queues })).toBeChecked()
    await page.getByRole('switch', { name: zh.caps.names.kv }).click()
    await expect(page.getByRole('dialog')).toHaveCount(0)
    await expect(page.getByRole('switch', { name: zh.caps.names.kv })).not.toBeChecked()
    await expect(page.getByTestId('valkey-status')).toHaveText(zh.caps.valkeyStatus.ready)
  })

  test('viewers see capabilities and KV read-only', async ({ page }) => {
    await page.goto(`${ORG}/projects/prj_shop/settings/capabilities?role=viewer`)
    await expect(page.getByText(zh.caps.readonly)).toBeVisible()
    for (const n of ['cron', 'kv', 'queues', 'alarms'] as const) await expect(page.getByRole('switch', { name: zh.caps.names[n] })).toBeDisabled()
    await page.goto(`${ORG}/projects/prj_shop/kv`)
    await expect(page.getByText(zh.kv.viewerHint)).toBeVisible()
    await expect(page.getByText('greeting', { exact: true })).toBeVisible()
    await expect(page.getByRole('button', { name: zh.kv.add })).toHaveCount(0)
    await expect(page.getByRole('button', { name: `${zh.kv.edit} greeting` })).toHaveCount(0)
    await page.goto(`${ORG}/projects/prj_blog/cron`)
    await expect(page.getByTestId('capability-empty')).toBeVisible()
    await expect(page.getByRole('button', { name: zh.capPage.cron.enable })).toHaveCount(0)
    await expect(page.getByText(zh.capPage.memberOnly)).toBeVisible()
  })
})

test.describe('KV page', () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test('browse by prefix, page through, add, edit and delete a key', async ({ page }) => {
    await page.goto(`${ORG}/projects/prj_shop/kv`)
    const keys = page.getByTestId('kv-keys')
    await expect(keys.getByText('cache:product:1001')).toBeVisible()
    // 78 keys, 50 a page.
    await expect(keys.getByRole('row')).toHaveCount(51)
    await keys.getByRole('button', { name: zh.common.pagination.next }).click()
    await expect(keys.getByText(zh.common.pagination.page(2), { exact: true })).toBeVisible()
    await expect(keys.getByRole('row')).toHaveCount(29)
    await expect(keys.getByText('cache:product:1001')).toHaveCount(0)

    await page.getByRole('textbox', { name: zh.kv.search }).fill('rate:')
    await expect(keys.getByRole('row')).toHaveCount(2) // header + one key
    await expect(keys.getByText('rate:ip:203.0.113.7')).toBeVisible()
    await page.getByRole('textbox', { name: zh.kv.search }).fill('nothing-here:')
    await expect(keys.getByText(zh.kv.noMatch('nothing-here:'))).toBeVisible()
    await page.getByRole('textbox', { name: zh.kv.search }).fill('')

    // Add: base64 is checked before it is sent.
    await page.getByRole('button', { name: zh.kv.add }).click()
    let dialog = page.getByRole('dialog', { name: zh.kv.addTitle })
    await dialog.getByLabel(zh.kv.key).fill('feature:dark-mode')
    await dialog.getByLabel(zh.kv.value).fill('on')
    await dialog.getByLabel(zh.kv.ttl).fill('3600')
    await dialog.getByRole('button', { name: zh.common.save }).click()
    await expect(dialog).toHaveCount(0)
    await expect(keys.getByText('feature:dark-mode')).toBeVisible()

    // Adding an existing key does not overwrite it.
    await page.getByRole('button', { name: zh.kv.add }).click()
    dialog = page.getByRole('dialog', { name: zh.kv.addTitle })
    await dialog.getByLabel(zh.kv.key).fill('greeting')
    await dialog.getByLabel(zh.kv.value).fill('x')
    await dialog.getByRole('button', { name: zh.common.save }).click()
    await expect(dialog.getByText(zh.kv.keyExists)).toBeVisible()
    await page.keyboard.press('Escape')

    // Edit: the value loads, switching to base64 converts it.
    await keys.getByRole('button', { name: `${zh.kv.edit} greeting` }).click()
    dialog = page.getByRole('dialog', { name: zh.kv.editTitle('greeting') })
    await expect(dialog.getByLabel(zh.kv.value)).toHaveValue('你好，Berth')
    await dialog.getByRole('radio', { name: zh.kv.base64 }).click()
    await expect(dialog.getByLabel(zh.kv.value)).toHaveValue('5L2g5aW977yMQmVydGg=')
    await dialog.getByLabel(zh.kv.value).fill('not base64!')
    await dialog.getByRole('button', { name: zh.common.save }).click()
    await expect(dialog.getByText(zh.kv.badBase64)).toBeVisible()
    await dialog.getByLabel(zh.kv.value).fill('aGk=')
    await dialog.getByRole('button', { name: zh.common.save }).click()
    await expect(dialog).toHaveCount(0)
    const put = await page.evaluate(() =>
      (window as unknown as { __berthMock: { requests: { method: string; path: string; body: unknown }[] } }).__berthMock.requests.filter((r) => r.method === 'PUT' && r.path.endsWith('/kv/greeting')),
    )
    expect(put.at(-1)!.body).toEqual({ value: 'aGk=', encoding: 'base64', ttl_seconds: 0 })

    // A hash can be looked at, not written.
    await keys.getByText('cart:usr_8812').click()
    dialog = page.getByRole('dialog', { name: zh.kv.viewTitle('cart:usr_8812') })
    await expect(dialog.getByText(zh.kv.notString('hash'))).toBeVisible()
    await expect(dialog.getByRole('button', { name: zh.common.save })).toHaveCount(0)
    await page.keyboard.press('Escape')

    await keys.getByRole('button', { name: `${zh.common.delete} feature:dark-mode` }).click()
    await page.getByRole('dialog', { name: zh.kv.deleteTitle('feature:dark-mode') }).getByRole('button', { name: zh.common.delete }).click()
    await expect(keys.getByText('feature:dark-mode')).toHaveCount(0)
  })

  test('each environment has its own keys, and the snippets switch', async ({ page }) => {
    await page.goto(`${ORG}/projects/prj_shop/kv`)
    // Capability data has two scopes, production and the previews' shared one.
    await page.getByRole('radiogroup', { name: '能力资源环境' }).getByRole('radio', { name: '预览环境', exact: true }).click()
    await expect(page).toHaveURL(/env=preview/)
    await expect(page.getByTestId('kv-keys').getByText('session:pr42a')).toBeVisible()
    await expect(page.getByTestId('kv-keys').getByText('cache:product:1001')).toHaveCount(0)
    await page.getByRole('tab', { name: '连接', exact: true }).click()
    const snippet = page.getByTestId('kv-snippet')
    await expect(snippet).toContainText("createClient({ url: process.env.BERTH_KV_URL })")
    await page.getByTestId('kv-connect').getByRole('radio', { name: 'ioredis' }).click()
    await expect(snippet).toContainText('keyPrefix: process.env.BERTH_KV_PREFIX')
    await page.getByTestId('kv-connect').getByRole('radio', { name: 'go-redis' }).click()
    await expect(snippet).toContainText('redis.ParseURL(os.Getenv("BERTH_KV_URL"))')
    await page.getByTestId('kv-connect').getByRole('radio', { name: 'Python' }).click()
    await expect(snippet).toContainText('redis.from_url(os.environ["BERTH_KV_URL"]')
  })

  test('a Valkey still being created or failed is explained', async ({ page }) => {
    await page.goto(`${ORG}/projects/prj_shop/kv?valkey=provisioning`)
    await expect(page.getByText(zh.kv.provisioning)).toBeVisible()
    await expect(page.getByTestId('kv-keys')).toHaveCount(0)
  })
})

test('the overview finds the live deployment behind 35 newer failures', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto(`${ORG}/services/svc_web?faildeps=35`)
  const overview = page.getByRole('main').locator('dl').first()
  // The serving version, not the newest failure.
  await expect(overview.getByText(zh.deployments.live, { exact: true })).toBeVisible()
  await expect(overview.getByText(zh.status.live, { exact: true })).toBeVisible()
  await expect(overview.getByText('broken build')).toHaveCount(0)
  // The instances card lists the live deployment's instances.
  const instances = page.getByRole('main').locator('aside')
  await expect(instances.getByText(zh.deployments.noInstances)).toHaveCount(0)
  await expect(instances.getByText(/^web/).first()).toBeVisible()
})

test('a draft variable value is a labelled plain-text field', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto(`${ORG}/services/svc_web/variables`)
  await page.getByRole('button', { name: zh.variables.add }).first().click()
  const value = page.getByRole('textbox', { name: zh.variables.value })
  await value.fill('s3cret-value')
  // Visible text, not a password field: nothing to toggle.
  await expect(value).toHaveJSProperty('tagName', 'TEXTAREA')
  await expect(value).toHaveValue('s3cret-value')
  await expect(value).toHaveAttribute('spellcheck', 'false')
  await expect(page.getByRole('button', { name: /显示输入的值|隐藏输入的值/ })).toHaveCount(0)
})

test('team settings for a platform admin have one save bar', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto(`${ORG}/settings`)
  await expect(page.getByLabel(zh.orgSettings.maxServices)).toBeVisible()
  await expect(page.getByRole('main').getByRole('button', { name: zh.common.save, exact: true })).toHaveCount(1)
  // It saves the name and the quotas together.
  await page.getByRole('textbox', { name: zh.orgSettings.name }).fill('港湾科技 2')
  await page.getByLabel(zh.orgSettings.maxServices).fill('12')
  await page.getByRole('main').getByRole('button', { name: zh.common.save, exact: true }).click()
  await expect(page.getByText(zh.orgSettings.saveOk)).toBeVisible()
  const reqs = await page.evaluate(() => (window as any).__berthMock.requests as { method: string; path: string; body: any }[])
  const patch = reqs.find((r) => r.method === 'PATCH' && /\/orgs\/org_harbor$/.test(r.path))!
  expect(patch.body).toMatchObject({ name: '港湾科技 2', max_services: 12 })
})

test('team settings for an owner who is not a platform admin keep the name save', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto(`${ORG}/settings?admin=0`)
  await expect(page.getByRole('textbox', { name: zh.orgSettings.name })).toBeVisible()
  await expect(page.getByLabel(zh.orgSettings.maxServices)).toHaveCount(0)
  await expect(page.getByRole('main').getByRole('button', { name: zh.common.save, exact: true })).toHaveCount(1)
})

test.describe('deployments tab', () => {
  test('lists every deployment, filters, pages and opens details', async ({ page }) => {
    await page.goto(`${ORG}/services/svc_web/deployments?faildeps=12`)
    const rows = page.getByRole('link', { name: /^查看详情: / })
    // 6 + 8 + 12 production deployments and 1 preview: 20 on the first page, the rest after "load more".
    await expect(rows).toHaveCount(20)
    await page.getByRole('button', { name: '加载更多' }).click()
    await expect(rows).toHaveCount(27)
    await expect(page.getByRole('button', { name: '加载更多' })).toHaveCount(0)

    await selectOption(page.getByRole('combobox', { name: '按状态筛选', exact: true }), 'failed')
    await expect(rows).toHaveCount(14)
    await selectOption(page.getByRole('combobox', { name: '按环境筛选', exact: true }), { label: 'PR #42' })
    await expect(page.getByText('没有符合条件的部署')).toBeVisible()
    await page.getByRole('button', { name: '清除筛选' }).click()
    // The unfiltered list comes back from the cache, both pages.
    await expect(rows).toHaveCount(27)

    // A pruned deployment keeps its record, and says why its log is gone.
    await page.getByRole('link', { name: /查看详情: chore: 依赖安全更新/ }).click()
    await expect(page).toHaveURL(/\/services\/svc_web\/deployments\/dep_/)
    await expect(page.getByText('日志已清理', { exact: true })).toBeVisible()
    await expect(page.getByRole('button', { name: '回滚' })).toBeVisible()
    await page.getByRole('link', { name: '全部部署' }).click()
    await expect(page).toHaveURL(/\/services\/svc_web\/deployments$/)
  })

  test('the overview links to the full list and old ?tab=deployments links land there', async ({ page }) => {
    await page.goto(`${ORG}/services/svc_web`)
    await expect(page.getByRole('link', { name: '概览', exact: true })).toHaveAttribute('aria-current', 'page')
    await page.getByRole('link', { name: '查看全部部署' }).click()
    // The overview's environment: its own deployments, by id (no ?env lists every environment).
    await expect(page).toHaveURL(/\/services\/svc_web\/deployments\?env=env_shop_prod$/)
    await page.goto(`${ORG}/services/svc_web?tab=deployments`)
    await expect(page).toHaveURL(/\/services\/svc_web\/deployments$/)
  })

  test('no sideways scroll on a phone', async ({ page }) => {
    await page.setViewportSize(phone)
    await page.goto(`${ORG}/services/svc_web/deployments`)
    await expect(page.getByRole('link', { name: /查看详情: 首页推荐位改版/ })).toBeAttached()
    await expectNoHorizontalOverflow(page)
    await page.getByRole('link', { name: /查看详情: chore: 升级 Next.js/ }).click()
    await expect(page.getByText('失败原因')).toBeVisible()
    await expectNoHorizontalOverflow(page)
    await page.goto(`${ORG}/services/svc_api/deployments`)
    await page.getByRole('link', { name: /查看详情: perf: 商品搜索加缓存/ }).click()
    await expect(page.getByText('#0 cloning').first()).toBeVisible()
    await expectNoHorizontalOverflow(page)
  })

  test('an unknown deployment is not found', async ({ page }) => {
    await page.goto(`${ORG}/services/svc_web/deployments/dep_nope`)
    await expect(page.getByText('找不到这次部署')).toBeVisible()
  })
})
