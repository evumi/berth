import { test, expect, type Page } from '@playwright/test'

// "Connect GitHub" without flags or restarts, against the mock backend. GitHub's pages are
// simulated by the mock (simulateGitHub): leaving for GitHub comes straight back the way the
// panel's redirect would.
const OUT = 'screenshots/github'
const ORG = '/o/org_harbor'
const NEW = `${ORG}/projects/prj_shop/new`

async function prep(page: Page, theme: 'light' | 'dark' = 'light', lang: 'zh' | 'en' = 'zh') {
  await page.addInitScript(
    ([th, l]) => {
      localStorage.setItem('berth_theme', th)
      localStorage.setItem('berth_lang', l)
    },
    [theme, lang] as const,
  )
}

async function shot(page: Page, name: string) {
  await page.evaluate(() => document.fonts.ready)
  await page.evaluate(() => window.scrollTo(0, 0))
  await page.waitForTimeout(400)
  await page.screenshot({ path: `${OUT}/${name}.png`, fullPage: true, animations: 'disabled' })
}

async function noHorizontalScroll(page: Page) {
  const over = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
  expect(over).toBeLessThanOrEqual(0)
}

test.describe('github flows', () => {
  test('no app, platform admin: create, install and connect from Git settings', async ({ page }) => {
    await prep(page)
    await page.goto(`${ORG}/settings/git?mock=in&gh=off&admin=1`)
    const card = page.getByTestId('github-app-card')
    await expect(card.getByTestId('github-create-app')).toBeVisible()
    await expect(card).not.toContainText('这台面板还没有配置 GitHub App')
    await expect(card.getByTestId('github-permissions')).toContainText('pull_requests')
    await card.getByLabel('App 名称').fill('berth-harbor')
    await card.getByTestId('github-create-submit').click()
    // App creation returns to the next step on the same page, without claiming a connection.
    await expect(page).toHaveURL(/\/settings\/git$/)
    await expect(page.getByText('GitHub App 已创建', { exact: true })).toBeVisible()
    await expect(page.getByTestId('git-setup-steps')).toContainText('安装并授权仓库')
    await expect(page.getByTestId('github-installation')).toHaveCount(0)
    const empty = page.getByTestId('github-connect-empty')
    await expect(empty).toBeVisible()
    await empty.getByTestId('github-connect').click()
    await expect(page).toHaveURL(/\/settings\/git$/)
    await expect(page.getByTestId('github-installation')).toHaveCount(2)
    await expect(page.getByTestId('github-card')).toContainText('GitHub 已连接')
  })

  test('no app, not an admin: ask the admin, with a link', async ({ page }) => {
    await prep(page)
    await page.goto(`${ORG}/settings/git?mock=in&gh=off&admin=0&role=member`)
    const ask = page.getByTestId('github-ask-admin')
    await expect(ask).toBeVisible()
    await expect(ask).toContainText('/o/org_harbor/settings/git?section=app')
    await expect(page.getByTestId('github-create-app')).toHaveCount(0)
  })

  test('new service: connect GitHub from the repository step and come back to it', async ({ page }) => {
    await prep(page)
    await page.goto(`${NEW}?mock=in&gh=none`)
    const gate = page.getByTestId('wizard-github-gate')
    await expect(gate.getByTestId('github-connect')).toBeVisible()
    await gate.getByTestId('github-connect').click()
    await expect(page).toHaveURL(new RegExp(`${NEW}$`))
    await expect(page.getByRole('radiogroup', { name: '仓库' })).toBeVisible()
    await expect(page.getByText('harbor/').first()).toBeVisible()
    await expect(page.getByRole('link', { name: /调整仓库权限/ }).first()).toHaveAttribute('href', /github\.com\/.*settings\/installations\//)
  })

  test('new service: create the GitHub App from the repository step and come back to it', async ({ page }) => {
    // Regression: the create form sat inside the wizard's form, so the button reloaded the page.
    await prep(page)
    await page.goto(`${NEW}?mock=in&gh=off&admin=1`)
    await page.getByTestId('github-create-open').click()
    await page.getByTestId('github-create-submit').click()
    // The mock returns here only when the request carried return_to (otherwise Git settings).
    await expect(page).toHaveURL(new RegExp(`${NEW}$`))
    await expect(page.getByText('GitHub App 已创建').first()).toBeVisible()
    await expect(page.getByTestId('wizard-github-gate').getByTestId('github-connect')).toBeVisible()
  })

  test('the GitHub user cannot access the installation', async ({ page }) => {
    await prep(page)
    await page.goto(`${ORG}/settings/git?mock=in&gh=none&ghsim=deny`)
    await page.getByTestId('github-connect-empty').getByTestId('github-connect').click()
    await expect(page.getByTestId('github-card')).toContainText('看不到这个安装')
  })

  test('stale installations and unlink', async ({ page }) => {
    await prep(page)
    await page.goto(`${ORG}/settings/git?mock=in&gh=connected&ghinst=stale`)
    const rows = page.getByTestId('github-installation')
    await expect(rows).toHaveCount(3)
    await expect(rows.nth(0)).toContainText('已暂停')
    await expect(rows.nth(2)).toContainText('已失效')
    await rows.nth(2).getByRole('button', { name: '断开' }).click()
    await page.getByRole('dialog').getByRole('button', { name: '断开' }).click()
    await expect(rows).toHaveCount(2)
  })

  test('platform: flags are read only; moved panel offers the address update', async ({ page }) => {
    await prep(page)
    await page.goto(`${ORG}/settings/platform?mock=in&section=github&gh=connected&ghapp=flags`)
    await expect(page.getByTestId('github-app-card')).toContainText('由启动参数配置')
    await expect(page.getByTestId('github-app-disconnect')).toHaveCount(0)

    const p2 = await page.context().newPage()
    await prep(p2)
    await p2.goto(`${ORG}/settings/platform?mock=in&section=github&gh=connected&ghapp=ui&ghurl=moved`)
    const card = p2.getByTestId('github-app-card')
    await expect(card).toContainText('面板地址变了')
    await card.getByTestId('github-update-webhook').click()
    await expect(card.getByTestId('github-app-urls')).toContainText('https://panel.harbor.dev/api/v1/github/webhook')
    await card.getByRole('button', { name: '我已在 GitHub 上更新' }).click()
    await expect(card).not.toContainText('面板地址变了')
    await card.getByTestId('github-app-disconnect').click()
    await p2.getByRole('dialog').getByRole('button', { name: '断开 GitHub App' }).click()
    await expect(card.getByTestId('github-create-app')).toBeVisible()
  })
  test('deployment Git connections no longer show release credentials', async ({ page }) => {
    await prep(page)
    await page.goto(`${ORG}/settings/git?mock=in&gh=connected&upd=app_unavailable`)
    await expect(page.getByTestId('github-installation')).toHaveCount(2)
    await expect(page.getByTestId('git-update-access')).toHaveCount(0)
    await expect(page.getByTestId('git-setup-steps')).toContainText('身份验证不会扩大仓库权限')
  })

  test('viewer can see installation instructions but cannot start a connection', async ({ page }) => {
    await prep(page)
    await page.goto(`${ORG}/settings/git?mock=in&gh=none&admin=0&role=viewer`)
    await expect(page.getByTestId('github-connect')).toBeDisabled()
    await expect(page.getByTestId('github-connect-empty')).toContainText('已经在 GitHub 安装过')
    await expect(page.getByTestId('github-app-card')).toHaveCount(0)
    await expect(page.getByTestId('git-update-access')).toHaveCount(0)
  })

  test('legacy connection callback reaches Git settings with its error intact', async ({ page }) => {
    await prep(page)
    await page.goto(`${ORG}/settings?mock=in&github=error&reason=not_accessible`)
    await expect(page).toHaveURL(/\/settings\/git$/)
    await expect(page.getByTestId('github-card')).toContainText('看不到这个安装')
  })

})

// Screenshots of every state: zh/en, light/dark, desktop and phone width (gitignored).
const states: [string, string, string][] = [
  ['settings-create', `${ORG}/settings/git`, 'gh=off&admin=1'],
  ['settings-ask-admin', `${ORG}/settings/git`, 'gh=off&admin=0&role=member'],
  ['settings-connect', `${ORG}/settings/git`, 'gh=none'],
  ['settings-connected', `${ORG}/settings/git`, 'gh=connected&ghinst=stale'],
  ['settings-access', `${ORG}/settings/git`, 'gh=connected&upd=app_unavailable'],
  ['wizard-connect', NEW, 'gh=none'],
  ['wizard-picker', NEW, 'gh=connected'],
  ['platform-create', `${ORG}/settings/platform`, 'section=github&gh=off&admin=1'],
  ['platform-app', `${ORG}/settings/platform`, 'section=github&gh=connected&ghurl=moved'],
  ['platform-flags', `${ORG}/settings/platform`, 'section=github&gh=connected&ghapp=flags'],
]
const viewports = { desktop: { width: 1440, height: 900 }, mobile: { width: 390, height: 844 } } as const
for (const [vp, size] of Object.entries(viewports)) {
  for (const theme of ['light', 'dark'] as const) {
    for (const lang of ['zh', 'en'] as const) {
      test.describe(`github screenshots ${vp} ${theme} ${lang}`, () => {
        test.use({ viewport: size, deviceScaleFactor: vp === 'mobile' ? 2 : 1 })
        for (const [name, path, flags] of states) {
          test(name, async ({ page }) => {
            await prep(page, theme, lang)
            await page.goto(`${path}?mock=in&${flags}`)
            if (name.startsWith('settings')) await expect(page.getByTestId(name === 'settings-create' ? 'github-app-card' : 'github-card')).toBeVisible()
            if (name.startsWith('platform')) await expect(page.getByTestId('github-app-card')).toBeVisible()
            if (name.startsWith('wizard')) await expect(page.getByRole('heading').first()).toBeVisible()
            await page.waitForLoadState('networkidle')
            await noHorizontalScroll(page)
            await shot(page, `${name}-${vp}${theme === 'dark' ? '-dark' : ''}-${lang}`)
          })
        }
      })
    }
  }
}
