import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'
import { en } from '../src/i18n/en'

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

test('between sm and md the header keeps the service switcher, and the back link stays', async ({ page }) => {
  await page.setViewportSize({ width: 700, height: 900 })
  await page.goto(`${ORG}/services/svc_web`)
  await expect(page.getByRole('button', { name: `${zh.nav.switchService}: web` })).toBeVisible()
  await expect(page.getByRole('button', { name: `${zh.nav.switchProject}: 在线商城` })).toBeHidden()
  await expect(page.getByRole('link', { name: zh.nav.backTo('在线商城') })).toBeVisible()
  // From md up the project crumb is back and the extra link goes away.
  await page.setViewportSize({ width: 1024, height: 900 })
  await expect(page.getByRole('button', { name: `${zh.nav.switchProject}: 在线商城` })).toBeVisible()
  await expect(page.getByRole('link', { name: zh.nav.backTo('在线商城') })).toBeHidden()
})

test.describe('phone: forms stay inside the screen', () => {
  test.use({ viewport: phone })

  // English labels are the longer ones: the scope select and the build switch overflowed there.
  for (const [lang, m] of [['zh', zh], ['en', en]] as const)
  test(`a draft variable row fits its card (${lang})`, async ({ page }) => {
    await page.addInitScript((l) => localStorage.setItem('berth_lang', l), lang)
    await page.goto(`${ORG}/services/svc_web/variables`)
    await page.getByRole('button', { name: m.variables.add }).first().click()
    const key = page.getByPlaceholder('DATABASE_URL')
    await expect(key).toBeVisible()
    await key.fill('A_VERY_LONG_VARIABLE_NAME_THAT_WOULD_PUSH_THE_ROW_WIDER_THAN_THE_CARD')
    const row = key.locator('xpath=ancestor::div[contains(@class,"grid")][1]')
    const card = await row.evaluate((el) => {
      let c = el.parentElement
      while (c && !c.className.includes('rounded-lg')) c = c.parentElement
      const r = el.getBoundingClientRect()
      const cr = c!.getBoundingClientRect()
      return { right: r.right, cardRight: cr.right, left: r.left, cardLeft: cr.left }
    })
    expect(card.right).toBeLessThanOrEqual(card.cardRight + 0.5)
    expect(card.left).toBeGreaterThanOrEqual(card.cardLeft - 0.5)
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

  test('Ctrl+K does nothing while another dialog or menu is open', async ({ page }) => {
    await page.goto(`${ORG}/members`)
    await page.getByRole('button', { name: /添加成员/ }).click()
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

  test('Services, Previews and Settings each become current', async ({ page }) => {
    await page.goto(`${ORG}/projects/prj_shop`)
    await expect(current(page)).toHaveText(zh.nav.services)

    await tabs(page).getByRole('link', { name: zh.nav.previews }).click()
    await expect(page).toHaveURL(/#previews$/)
    await expect(current(page)).toHaveText(zh.nav.previews)
    await expect(page.locator('#previews')).toBeInViewport()

    await tabs(page).getByRole('link', { name: zh.nav.settings }).click()
    await expect(page.getByRole('dialog', { name: zh.project.settings })).toBeVisible()
    await expect(page).toHaveURL(/settings=/)
    await expect(current(page)).toHaveText(zh.nav.settings)
    await page.keyboard.press('Escape')
    await expect(page.getByRole('dialog')).toHaveCount(0)
    await expect(page).not.toHaveURL(/settings=/)
    await expect(current(page)).not.toHaveText(zh.nav.settings)

    await tabs(page).getByRole('link', { name: zh.nav.services }).click()
    await expect(current(page)).toHaveText(zh.nav.services)

    // A shared link to the settings opens them, and Back closes them again.
    await page.goto(`${ORG}/projects/prj_shop?settings=1`)
    await expect(page.getByRole('dialog', { name: zh.project.settings })).toBeVisible()
    await expect(current(page)).toHaveText(zh.nav.settings)
  })

  test('Previews on a project without them explains how to turn them on', async ({ page }) => {
    await page.goto(`${ORG}/projects/prj_blog`)
    await expect(page.getByText(zh.project.previewsOffTitle)).toHaveCount(0)
    await tabs(page).getByRole('link', { name: zh.nav.previews }).click()
    await expect(current(page)).toHaveText(zh.nav.previews)
    await expect(page.getByText(zh.project.previewsOffTitle)).toBeInViewport()
    await expect(page.getByText(zh.project.previewsOffBody)).toBeVisible()
    await page.getByRole('link', { name: zh.project.previewsOffAction }).click()
    const dialog = page.getByRole('dialog', { name: zh.project.settings })
    await expect(dialog).toBeVisible()
    await expect(dialog.getByRole('switch', { name: zh.project.previewsEnabled })).toBeVisible()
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

test('the value toggle in a draft variable is reachable by keyboard and labelled', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto(`${ORG}/services/svc_web/variables`)
  await page.getByRole('button', { name: zh.variables.add }).first().click()
  const value = page.getByPlaceholder(zh.variables.valuePlaceholder)
  await value.fill('s3cret-value')
  await expect(value).toHaveAttribute('type', 'password')
  await value.press('Tab')
  const toggle = page.getByRole('button', { name: zh.variables.showValue })
  await expect(toggle).toBeFocused()
  await expect(toggle).toHaveAttribute('aria-pressed', 'false')
  await page.keyboard.press('Enter')
  await expect(value).toHaveAttribute('type', 'text')
  await expect(page.getByRole('button', { name: zh.variables.hideValue })).toHaveAttribute('aria-pressed', 'true')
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

    await page.getByLabel('按状态筛选').selectOption('failed')
    await expect(rows).toHaveCount(14)
    await page.getByLabel('按环境筛选').selectOption({ label: 'PR #42' })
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
