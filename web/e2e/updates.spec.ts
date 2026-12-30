import { test, expect, type Page } from '@playwright/test'

// Self-update page and banner (platform admins), against the mock backend.
const OUT = 'screenshots'
const ORG = '/o/org_harbor'

const viewports = {
  desktop: { width: 1440, height: 900 },
  mobile: { width: 390, height: 844 },
} as const

async function prep(page: Page, theme: 'light' | 'dark', lang: 'zh' | 'en') {
  await page.addInitScript(
    ([th, l]) => {
      localStorage.setItem('berth_theme', th)
      localStorage.setItem('berth_lang', l)
      localStorage.removeItem('berth_update_dismissed')
    },
    [theme, lang] as const,
  )
}

async function shot(page: Page, name: string, fullPage = true) {
  await page.evaluate(() => document.fonts.ready)
  if (fullPage) await page.evaluate(() => window.scrollTo(0, 0))
  await page.waitForTimeout(450)
  await page.screenshot({ path: `${OUT}/${name}.png`, fullPage, animations: 'disabled' })
}

async function noHorizontalScroll(page: Page) {
  const over = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
  expect(over).toBeLessThanOrEqual(0)
}

type MockReq = { method: string; path: string; body: any }
async function mockRequest(page: Page, method: string, path: RegExp): Promise<MockReq> {
  let found: MockReq | undefined
  await expect
    .poll(async () => {
      const reqs = await page.evaluate(() => (window as unknown as { __berthMock: { requests: MockReq[] } }).__berthMock.requests)
      found = reqs.find((r) => r.method === method && path.test(r.path))
      return !!found
    })
    .toBe(true)
  return found!
}

for (const [vp, size] of Object.entries(viewports)) {
  for (const theme of ['light', 'dark'] as const) {
    for (const lang of ['zh', 'en'] as const) {
      test.describe(`updates ${vp} ${theme} ${lang}`, () => {
        test.use({ viewport: size, deviceScaleFactor: vp === 'mobile' ? 2 : 1 })
        const n = (s: string) => `${s}-${vp}${theme === 'dark' ? '-dark' : ''}-${lang}`

        test('banner and page', async ({ page }) => {
          await prep(page, theme, lang)
          await page.goto(`${ORG}?mock=in&upd=available&admin=1`)
          const banner = page.getByTestId('update-banner')
          await expect(banner).toBeVisible()
          await expect(banner).toContainText(lang === 'zh' ? 'Berth v0.5.0 可用' : 'Berth v0.5.0 is available')
          await shot(page, n('upd-01-banner'), false)
          await banner.getByRole('link').click()
          await expect(page).toHaveURL(/\/updates$/)
          await expect(page.getByTestId('release-notes')).toContainText('<script>alert("not html")</script>')
          await expect(page.getByTestId('update-nodes')).toBeVisible()
          // The banner is not repeated on the page itself.
          await expect(page.getByTestId('update-banner')).toHaveCount(0)
          if (vp === 'mobile') await noHorizontalScroll(page)
          await shot(page, n('upd-02-page'))
        })
      })
    }
  }
}

test.describe('updates flows', () => {
  test.use({ viewport: viewports.desktop })

  test('release notes remain visible after upgrading to the latest release', async ({ page }) => {
    await prep(page, 'light', 'zh')
    await page.goto(`${ORG}/updates?mock=in&upd=current_notes&admin=1`)
    // The first one is the panel's; Headscale's section has its own.
    await expect(page.getByText('已是最新', { exact: true }).first()).toBeVisible()
    await expect(page.getByTestId('release-notes')).toContainText('<script>alert("not html")</script>')
    await expect(page.getByRole('button', { name: '升级到 v0.5.0' })).toHaveCount(0)
    await expect(page.locator('a[href="https://github.com/evumi/berth/releases/tag/v0.5.0"]')).toBeVisible()
    await shot(page, 'upd-current-release-notes-desktop')
  })

  test('banner dismissed per version', async ({ page }) => {
    await prep(page, 'light', 'zh')
    await page.goto(`${ORG}?mock=in&upd=available&admin=1`)
    await page.getByTestId('update-banner').getByRole('button').click()
    await expect(page.getByTestId('update-banner')).toHaveCount(0)
    expect(await page.evaluate(() => localStorage.getItem('berth_update_dismissed'))).toBe('v0.5.0')
  })

  test('non-admins see nothing', async ({ page }) => {
    await prep(page, 'light', 'zh')
    await page.goto(`${ORG}?mock=in&upd=available&admin=0`)
    await expect(page.getByRole('heading', { name: '项目', exact: true })).toBeVisible()
    await expect(page.getByTestId('update-banner')).toHaveCount(0)
    await expect(page.getByRole('link', { name: /^更新/ })).toHaveCount(0)
    await page.goto(`${ORG}/updates`)
    await expect(page.getByText('只有平台管理员能管理更新')).toBeVisible()
    await expect(page.getByTestId('updates')).toHaveCount(0)
  })

  test('upgrade: confirm, progress, restart, agents', async ({ page }) => {
    await prep(page, 'light', 'zh')
    await page.goto(`${ORG}/updates?mock=in&upd=available&admin=1`)
    await page.getByRole('button', { name: '升级到 v0.5.0' }).click()
    const dialog = page.getByRole('dialog')
    await expect(dialog).toContainText('已部署的应用照常运行')
    await shot(page, 'upd-03-confirm-desktop', false)
    const reloaded = page.waitForEvent('load', { timeout: 30_000 })
    await dialog.getByRole('button', { name: '开始升级' }).click()
    const req = await mockRequest(page, 'POST', /^\/updates\/upgrade$/)
    expect(req.body).toEqual({ version: 'v0.5.0', allow_unsigned: false })
    const progress = page.getByTestId('upgrade-progress')
    await expect(progress).toBeVisible()
    await expect(progress.getByText('正在升级到 v0.5.0')).toBeVisible()
    await shot(page, 'upd-04-progress-desktop')
    await expect(progress.getByText('正在重启…')).toBeVisible({ timeout: 20_000 })
    await shot(page, 'upd-05-restarting-desktop')
    await reloaded
    await expect(progress.getByText(/节点 \d\/\d/)).toBeVisible({ timeout: 20_000 })
    await shot(page, 'upd-06-agents-desktop')
    await expect(progress.getByText('已升级到 v0.5.0')).toBeVisible({ timeout: 30_000 })
  })

  test('unsigned release needs the explicit confirmation', async ({ page }) => {
    await prep(page, 'light', 'zh')
    await page.goto(`${ORG}/updates?mock=in&upd=unsigned&admin=1`)
    await page.getByRole('button', { name: '升级到 v0.5.0' }).click()
    const dialog = page.getByRole('dialog')
    const start = dialog.getByRole('button', { name: '开始升级' })
    await expect(start).toBeDisabled()
    await dialog.getByTestId('unsigned-ack').check()
    await shot(page, 'upd-07-unsigned-confirm-desktop', false)
    await start.click()
    const req = await mockRequest(page, 'POST', /^\/updates\/upgrade$/)
    expect(req.body).toEqual({ version: 'v0.5.0', allow_unsigned: true })
  })

  test('public source and upgrade settings', async ({ page }) => {
    await prep(page, 'light', 'en')
    await page.goto(`${ORG}/updates?mock=in&upd=available&admin=1`)
    await expect(page.getByRole('link', { name: 'https://releases.evumi.dev/berth', exact: true })).toBeVisible()
    await expect(page.locator('#upd-token')).toHaveCount(0)
    await expect(page.locator('#upd-app')).toHaveCount(0)
    await page.getByRole('switch', { name: 'Automatic upgrades' }).click()
    const s = await mockRequest(page, 'PATCH', /^\/updates\/settings$/)
    expect(s.body).toEqual({ auto_upgrade: true })
    await page.locator('#upd-win-start').fill('25:00')
    await expect(page.getByText('Use HH:MM, e.g. 03:00')).toBeVisible()
    await page.locator('#upd-win-start').fill('22:00')
    await page.locator('#upd-win-end').fill('02:00')
    await page.getByRole('button', { name: 'Save', exact: true }).click()
    await expect
      .poll(async () =>
        (await page.evaluate(() => (window as unknown as { __berthMock: { requests: MockReq[] } }).__berthMock.requests)).some(
          (r) => r.method === 'PATCH' && r.body?.window_start === '22:00' && r.body?.window_end === '02:00',
        ),
      )
      .toBe(true)
  })

  for (const lang of ['zh', 'en'] as const) {
    test(`public source failure ${lang}`, async ({ page }) => {
      await prep(page, 'light', lang)
      await page.goto(`${ORG}/updates?mock=in&upd=error&admin=1`)
      await expect(page.getByText(lang === 'zh' ? '检查未完成' : 'Check incomplete', { exact: true })).toBeVisible()
      await expect(page.locator('#upd-token')).toHaveCount(0)
      await expect(page.locator('#upd-app')).toHaveCount(0)
      await page.getByRole('button', { name: lang === 'zh' ? '立即检查' : 'Check now' }).click()
      await expect(page.getByText('Public release source is unavailable')).toBeVisible()
      await noHorizontalScroll(page)
    })
  }

  test('node upgrade and manual command', async ({ page }) => {
    await prep(page, 'light', 'zh')
    await page.goto(`${ORG}/updates?mock=in&upd=available&admin=1`)
    await expect(page.getByTestId('node-update-node_old')).toHaveText('需要手动升级')
    await expect(page.getByText('sudo systemctl restart berth-agent')).toBeVisible()
    await page.getByRole('button', { name: '升级 home-nas' }).click()
    const req = await mockRequest(page, 'POST', /^\/updates\/agents$/)
    expect(req.body).toEqual({ node_ids: ['node_home'] })
    await expect(page.getByTestId('node-update-node_home')).toHaveText('升级中')
  })

  test('a refused node upgrade refreshes the page to the running rollout', async ({ page }) => {
    await prep(page, 'light', 'en')
    await page.goto(`${ORG}/updates?mock=in&upd=stale&admin=1`)
    await expect(page.getByTestId('node-update-node_home')).toHaveText("Upgrade pending")
    await page.getByRole('button', { name: /home-nas/ }).click()
    await mockRequest(page, 'POST', /^\/updates\/agents$/)
    // No refresh by hand: the page shows what the panel is doing.
    await expect(page.getByTestId('node-update-node_home')).toHaveText("Upgrading")
  })

  for (const mode of ['publishing', 'error', 'dev', 'rolledback', 'running', 'unavailable', 'uptodate'] as const) {
    test(`state: ${mode}`, async ({ page }) => {
      await prep(page, 'light', 'zh')
      await page.goto(`${ORG}/updates?mock=in&upd=${mode}&admin=1`)
      const expectText = {
        publishing: '发布中',
        error: '连不上配置的更新源。检查面板所在机器的网络。',
        dev: '开发版不会收到升级提示',
        rolledback: '已自动回滚到 v0.4.2',
        running: '节点 1/4',
        unavailable: '这个面板没有开启更新检查',
        uptodate: '已是最新',
      }[mode]
      await expect(page.getByText(expectText).first()).toBeVisible()
      // A rollback leaves the newer release available to retry; the other states do not.
      await page.goto(`${ORG}`)
      await expect(page.getByRole('heading', { name: '项目', exact: true })).toBeVisible()
      if (mode === 'rolledback') {
        await expect(page.getByTestId('update-banner')).toBeVisible()
        await expect(page.getByTestId('update-banner')).toContainText('v0.5.0')
      } else {
        await expect(page.getByTestId('update-banner')).toHaveCount(0)
      }
      await page.goto(`${ORG}/updates`)
      await expect(page.getByText(expectText).first()).toBeVisible()
      await shot(page, `upd-state-${mode}-desktop`)
    })
  }
})


for (const mobile of [false, true]) {
  for (const state of ['downloading', 'download_failed']) {
    test(`download bytes and reconnect state ${state} ${mobile ? 'mobile' : 'desktop'}`, async ({ page }) => {
      await prep(page, mobile ? 'dark' : 'light', 'zh')
      await page.setViewportSize(mobile ? viewports.mobile : viewports.desktop)
      await page.goto(`${ORG}/updates?mock=in&upd=${state}&admin=1`)
      const progress = page.getByTestId('download-progress')
      await expect(progress).toContainText('berth_v0.5.0_linux_amd64.tar.gz')
      await expect(progress).toContainText('40.0%')
      await expect(progress.getByRole('progressbar')).toHaveAttribute('aria-valuenow', '40')
      await expect(progress).toContainText('第 2 次连接')
      await expect(progress).toContainText(state === 'downloading' ? '/s' : '下载已停止')
      await noHorizontalScroll(page)
      await shot(page, `upd-${state}-${mobile ? 'mobile' : 'desktop'}`)
    })
  }
}
