import { selectOption } from './select'
import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'

// Each case owns its page/mock state and writes a distinct screenshot path.
test.describe.configure({ mode: 'parallel' })

const OUT = 'screenshots'
const ORG = '/o/org_harbor'

const viewports = {
  desktop: { width: 1440, height: 900 },
  mobile: { width: 390, height: 844 },
} as const

type Theme = 'light' | 'dark'

async function prep(page: Page, theme: Theme, lang: 'zh' | 'en' = 'zh') {
  await page.addInitScript(
    ([th, l]) => {
      localStorage.setItem('berth_theme', th)
      localStorage.setItem('berth_lang', l)
    },
    [theme, lang] as const,
  )
}

type MockReq = { method: string; path: string; body: any }
/** Writes the mock server saw (the mock never touches the network, so waitForRequest cannot). */
async function mockRequest(page: Page, method: string, path: RegExp, match: (r: MockReq) => boolean = () => true): Promise<MockReq> {
  let found: MockReq | undefined
  await expect
    .poll(async () => {
      const reqs = await page.evaluate(() => (window as unknown as { __berthMock: { requests: MockReq[] } }).__berthMock.requests)
      found = reqs.find((r) => r.method === method && path.test(r.path) && match(r))
      return !!found
    })
    .toBe(true)
  return found!
}

/** Waits for toasts to go (4.2 s), so a capture shows the page under them. */
async function noToasts(page: Page) {
  await expect(page.locator('[aria-live="polite"] > div')).toHaveCount(0, { timeout: 8_000 })
}

async function shot(page: Page, name: string, fullPage = true) {
  // Let fonts and enter animations settle.
  await page.evaluate(() => document.fonts.ready)
  // Full-page captures pin the sticky tab bar where the page was scrolled; start at the top.
  if (fullPage) await page.evaluate(() => window.scrollTo(0, 0))
  await page.waitForTimeout(450)
  await page.screenshot({ path: `${OUT}/${name}.png`, fullPage, animations: 'disabled' })
}

// CI runs E2E_THEMES=light; dark captures are for local review.
const themes = (['light', 'dark'] as const).filter((t) => (process.env.E2E_THEMES ?? 'light,dark').split(',').includes(t))

for (const [vp, size] of Object.entries(viewports)) {
  for (const theme of themes) {
    // Dark mode is checked on the screens with the most surface variety.
    const darkOnly = theme === 'dark'
    test.describe(`${vp} ${theme}`, () => {
      test.use({ viewport: size, deviceScaleFactor: vp === 'mobile' ? 2 : 1 })
      const n = (s: string) => `${s}-${vp}${theme === 'dark' ? '-dark' : ''}`

      test('setup', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto('/setup?mock=fresh')
        await expect(page.getByRole('heading', { name: '先来创建管理员账号' })).toBeVisible()
        await shot(page, n('01-setup'))
      })

      test('projects', async ({ page }) => {
        await prep(page, theme)
        await page.goto('/?mock=in')
        await expect(page.getByRole('heading', { name: '项目', exact: true })).toBeVisible()
        await expect(page.getByText('在线商城')).toBeVisible()
        await shot(page, n('02-projects'))
      })

      test('project page', async ({ page }) => {
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop`)
        await expect(page.getByRole('link', { name: 'web', exact: true })).toBeVisible()
        // The closed PR #31 (status deleted) is never shown.
        await expect(page.locator('select option').filter({ hasText: /PR #31/ })).toHaveCount(0)
        await expect(page.getByRole('heading', { name: /预览环境/ })).toBeVisible()
        await shot(page, n('03-project'))
        await selectOption(page.getByRole('combobox', { name: /环境|Environment/, exact: true }), 'env_shop_pr45')
        await expect(page.getByText('来自 fork 的 PR，批准后才会部署；批准前请先看代码')).toBeVisible()
        await expect(page.getByRole('button', { name: '批准部署' })).toBeVisible()
        await shot(page, n('03b-project-preview-approval'))
        if (!darkOnly) {
          await selectOption(page.getByRole('combobox', { name: /环境|Environment/, exact: true }), 'env_shop_pr38')
          await expect(page.getByText('已暂停，可手动唤醒')).toBeVisible()
          await shot(page, n('03c-project-preview-sleeping'))
        }
      })

      test('approve a fork preview', async ({ page }) => {
        test.skip(darkOnly || vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop?env=env_shop_pr45`)
        await page.getByRole('button', { name: '批准部署' }).click()
        const dialog = page.getByRole('dialog')
        await expect(dialog.getByText('批准 PR #45 的提交 1b0e33c？')).toBeVisible()
        await shot(page, n('03d-preview-approve-confirm'), false)
        await dialog.getByRole('button', { name: '批准并部署' }).click()
        // The commit the member looked at travels with the approval.
        expect((await mockRequest(page, 'POST', /\/approve$/)).body).toEqual({ head_sha: '1b0e33c9aa21' })
        await expect(page.getByText('已批准，开始部署')).toBeVisible()
        await expect(page.getByRole('button', { name: '批准部署' })).toHaveCount(0)
      })

      test('wake a sleeping preview', async ({ page }) => {
        test.skip(darkOnly || vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop?env=env_shop_pr38`)
        await page.getByRole('button', { name: '唤醒' }).click()
        await expect(page.getByText('正在唤醒', { exact: false })).toBeVisible()
        await expect(page.getByText('已暂停，可手动唤醒')).toHaveCount(0)
      })

      test('service page on a preview', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_web?env=env_shop_pr45`)
        // The preview banner and the empty deployment state both carry the warning.
        await expect(page.getByText('来自 fork 的 PR，批准后才会部署；批准前请先看代码').first()).toBeVisible()
        await expect(page.getByRole('button', { name: /部署/ }).filter({ hasText: /^部署$|^重新部署$/ })).toBeDisabled()
        await shot(page, n('18-service-preview-pending'))
      })

      test('project preview settings', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop`)
        await page.getByRole('link', { name: '项目设置' }).click()
        if (vp === 'mobile') await page.getByRole('button', { name: '菜单', exact: true }).click()
        await page.getByRole('link', { name: '预览与保护', exact: true }).click()
        const dialog = page.getByRole('main')
        await expect(dialog.getByText('复制到预览环境的变量')).toBeVisible()
        await expect(dialog.getByRole('checkbox', { name: 'LOG_LEVEL' })).toBeChecked()
        await dialog.getByRole('checkbox', { name: 'DATABASE_URL' }).check()
        await shot(page, n('19-project-preview-settings'))
        await dialog.getByRole('button', { name: '保存' }).click()
        expect((await mockRequest(page, 'PATCH', /\/projects\/prj_shop$/)).body.preview_copy_keys).toEqual([
          'DATABASE_URL',
          'LOG_LEVEL',
          'NEXT_PUBLIC_SITE_URL',
        ])
      })

      test('project protection settings', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/settings/previews?section=protection`)
        const dialog = page.getByRole('main')
        await expect(dialog.getByRole('heading', { name: '部署保护' })).toBeVisible()
        // Server defaults: previews protected, production open, toolbar on previews only.
        await expect(dialog.getByRole('switch', { name: '保护预览环境' })).toBeChecked()
        await expect(dialog.getByRole('switch', { name: '保护生产环境' })).not.toBeChecked()
        await expect(dialog.getByRole('switch', { name: '把登录用户的邮箱传给应用' })).not.toBeChecked()
        await expect(dialog.getByRole('switch', { name: '在预览环境显示' })).toBeChecked()
        await expect(dialog.getByRole('switch', { name: '在生产环境显示' })).not.toBeChecked()
        await dialog.getByRole('switch', { name: '保护生产环境' }).click()
        expect((await mockRequest(page, 'PATCH', /\/projects\/prj_shop$/)).body).toEqual({ protection: { production: true } })
        await expect(dialog.getByRole('switch', { name: '保护生产环境' })).toBeChecked()
        await dialog.getByRole('heading', { name: '预览工具栏' }).scrollIntoViewIfNeeded()
        await shot(page, n('31-project-protection'), false)
        // Production is protected now: the share links list says so, and its header offers share links.
        if (vp === 'desktop') await page.getByRole('link', { name: '外部分享' }).click()
        if (vp === 'desktop') await expect(page.getByTestId('share-link-envs').getByRole('listitem').filter({ hasText: '生产' }).getByText('受保护')).toBeVisible()
        if (vp === 'mobile') await page.getByRole('button', { name: '菜单', exact: true }).click()
        const navigation = vp === 'mobile' ? page.getByRole('dialog') : page.getByRole('navigation', { name: '服务' })
        await navigation.getByRole('link', { name: '服务', exact: true }).click()
        await expect(page.getByRole('button', { name: '分享链接' })).toBeVisible()
      })

      test('config editor, diff and history', async ({ page }) => {
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop`)
        if (vp === 'mobile') await page.getByRole('button', { name: '菜单', exact: true }).click()
        const navigation = vp === 'mobile' ? page.getByRole('dialog') : page.getByRole('navigation')
        await navigation.getByRole('link', { name: '配置', exact: true }).click()
        await expect(page.getByRole('heading', { name: '配置', exact: true })).toBeVisible()
        await expect(page.getByText('这些值看起来像机密')).toBeVisible()
        await expect(page.getByText('stripe_secret_key', { exact: true })).toBeVisible()
        await shot(page, n('40-config-editor'))
        await page.getByRole('tab', { name: '历史版本' }).click()
        await expect(page.getByTestId('config-history').getByRole('listitem')).toHaveCount(4)
        await page.getByRole('tab', { name: '编辑' }).click()
        // Edit, then review the diff.
        const editor = page.getByTestId('config-editor')
        const doc = JSON.parse(await editor.inputValue())
        doc.limits.cart_items = 80
        delete doc.regions
        doc.maintenance = { enabled: false }
        await editor.fill(JSON.stringify(doc, null, 2))
        await expect(page.getByText('有未保存的修改')).toBeVisible()
        await page.getByRole('button', { name: '检查改动' }).click()
        const dialog = page.getByRole('dialog')
        await expect(dialog.getByTestId('config-diff')).toBeVisible()
        // The paths list, not the line diff, whose lazily highlighted tokens also contain the key.
        const maintenance = dialog.getByTestId('config-diff-paths').getByRole('listitem').filter({ hasText: '/maintenance' })
        await expect(maintenance).toHaveCount(1)
        await expect(maintenance).toHaveAttribute('data-kind', 'added')
        await shot(page, n('41-config-diff'), false)
        if (darkOnly) return
        await dialog.getByRole('button', { name: '保存为版本 5' }).click()
        const put = await mockRequest(page, 'PUT', /\/environments\/env_shop_prod\/config$/)
        expect(put.body.base_version).toBe(4)
        expect(put.body.document.maintenance).toEqual({ enabled: false })
        await page.getByRole('tab', { name: '历史版本' }).click()
        await expect(page.getByTestId('config-history').getByRole('listitem')).toHaveCount(5)
        // Roll back to version 2.
        await page.getByTestId('config-history').getByRole('listitem').filter({ hasText: '版本 2' }).getByRole('button', { name: '回滚' }).click()
        await expect(page.getByRole('dialog').getByText('回滚到版本 2？')).toBeVisible()
        await shot(page, n('42-config-rollback-confirm'), false)
        await page.getByRole('dialog').getByRole('button', { name: '回滚' }).click()
        const rb = await mockRequest(page, 'POST', /\/config\/rollback$/)
        expect(rb.body).toEqual({ version: 2, base_version: 5 })
        // Rollback lands back in the editor; the new version shows up in history.
        await expect(page.getByRole('tab', { name: '编辑' })).toHaveAttribute('aria-selected', 'true')
        await page.getByRole('tab', { name: '历史版本' }).click()
        await expect(page.getByText('回滚到版本 2', { exact: true })).toBeVisible()
      })

      test('config: invalid JSON and empty state', async ({ page }) => {
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/config?env=env_shop_pr38`)
        await expect(page.getByTestId('config-empty')).toBeVisible()
        await page.getByRole('tab', { name: '历史版本' }).click()
        await expect(page.getByText('还没有保存过版本。')).toBeVisible()
        await page.getByRole('tab', { name: '编辑' }).click()
        await page.getByTestId('config-editor').fill('{"bad key": 1}')
        await expect(page.getByText(/键「bad key」不合规/)).toBeVisible()
        await expect(page.getByRole('button', { name: '检查改动' })).toBeDisabled()
        await shot(page, n('43-config-empty'))
      })

      test('config: someone saved meanwhile', async ({ page }) => {
        test.skip(darkOnly || vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/config?env=env_shop_pr42`)
        const editor = page.getByTestId('config-editor')
        await expect(editor).toHaveValue(/Harbor Shop/)
        // Another member saves first (straight through the mock).
        await page.evaluate(() => {
          const w = window as unknown as { __berthCfgBump?: () => void }
          w.__berthCfgBump?.()
        })
        await editor.fill('{"site": {"name": "Mine"}}')
        await page.getByRole('button', { name: '检查改动' }).click()
        await page.getByRole('dialog').getByRole('button', { name: /保存为版本/ }).click()
        await expect(page.getByText('有人刚刚保存过')).toBeVisible()
        await shot(page, n('44-config-conflict'))
        await page.getByRole('button', { name: '重新加载' }).click()
        await expect(page.getByText('有人刚刚保存过')).toHaveCount(0)
        await expect(editor).toHaveValue(/Bumped/)
      })

      test('config viewer is read-only', async ({ page }) => {
        test.skip(darkOnly || vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/config?role=viewer`)
        await expect(page.getByText('你只有查看权限，不能修改配置。')).toBeVisible()
        await expect(page.getByTestId('config-editor')).toHaveAttribute('readonly', '')
        await expect(page.getByRole('button', { name: '检查改动' })).toHaveCount(0)
        await expect(page.getByRole('button', { name: '回滚' })).toHaveCount(0)
      })

      test('config tokens in project settings', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/settings/config`)
        const dialog = page.getByRole('main')
        const section = dialog.getByTestId('config-tokens')
        await section.scrollIntoViewIfNeeded()
        await expect(section.getByText('pr-42')).toBeVisible()
        await section.getByRole('listitem').filter({ hasText: 'production' }).getByRole('button', { name: '轮换' }).click()
        await expect(page.getByText('轮换「production」的配置令牌？')).toBeVisible()
        await shot(page, n('45-config-token-rotate'), false)
        await page.getByRole('dialog').filter({ hasText: '轮换「production」' }).getByRole('button', { name: '轮换' }).click()
        expect((await mockRequest(page, 'POST', /\/config\/rotate-token$/)).body).toEqual({ environment_id: 'env_shop_prod' })
        await expect(section.getByText(/旧令牌在/)).toBeVisible()
      })

      test('share links', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        // The preview toolbar links here; the dialog opens and `share` leaves the URL.
        await page.goto(`${ORG}/projects/prj_shop?env=env_shop_pr42&share=1`)
        const dialog = page.getByRole('dialog')
        await expect(dialog.getByText('PR #42 的分享链接')).toBeVisible()
        await expect(page).not.toHaveURL(/share=1/)
        await expect(dialog.getByText('有效', { exact: true })).toBeVisible()
        await expect(dialog.getByText('已过期', { exact: true })).toBeVisible()
        await expect(dialog.getByText('已撤销', { exact: true })).toBeVisible()
        await shot(page, n('32-share-links'), false)
        if (darkOnly) return
        await selectOption(dialog.getByLabel('有效期'), '72')
        await dialog.getByRole('button', { name: '创建链接' }).click()
        expect((await mockRequest(page, 'POST', /\/environments\/env_shop_pr42\/share-links$/)).body).toEqual({ ttl_hours: 72 })
        await expect(dialog.getByText('链接已创建，只会显示这一次')).toBeVisible()
        await expect(dialog.getByRole('textbox')).toHaveValue(/^https:\/\/web-pr-42\.harbor\.preview\.berth\.example\.com\/\?_berth_share=/)
        await expect(dialog.getByText('有效', { exact: true })).toHaveCount(2)
        await shot(page, n('32b-share-link-created'), false)
        await dialog.getByRole('button', { name: '撤销 web-pr-42.harbor.preview.berth.example.com' }).last().click()
        const confirm = page.getByRole('dialog', { name: '撤销这个分享链接？' })
        await confirm.getByRole('button', { name: '撤销' }).click()
        expect((await mockRequest(page, 'DELETE', /\/share-links\/shl_1$/)).method).toBe('DELETE')
        await expect(dialog.getByText('已撤销', { exact: true })).toHaveCount(2)
      })

      test('github connect', async ({ page }) => {
        await prep(page, theme)
        await page.goto(`${ORG}/settings/git?gh=connected`)
        const card = page.getByTestId('github-card')
        await expect(card.getByText('linxz', { exact: true })).toBeVisible()
        await expect(card.getByText('已连接 2 个账号')).toBeVisible()
        await shot(page, n('16-github-connect'))
        if (!darkOnly) {
          // The panel's setup redirect lands here with the outcome.
          await page.goto(`${ORG}/settings/git?github=error&reason=invalid`)
          await expect(card.getByText('这次连接的链接已失效', { exact: false })).toBeVisible()
          await expect(page).toHaveURL(/\/settings\/git$/)
          // One toast and the callout, not a toast per mount.
          await expect(page.getByText('GitHub 没有连接成功')).toHaveCount(2)
          await shot(page, n('16b-github-return-error'))
          await page.goto(`${ORG}/settings/git?gh=off&admin=1`)
          await expect(page.getByTestId('github-create-app')).toBeVisible()
          await shot(page, n('16c-github-not-configured'))
        }
      })

      test('wizard repo picker', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/new?gh=connected`)
        await page.getByLabel('搜索仓库').fill('shop')
        await expect(page.getByRole('radio', { name: /blog/ })).toHaveCount(0)
        await page.getByRole('radio', { name: /shop-admin/ }).click()
        await expect(page.getByLabel('服务名称')).toHaveValue('shop-admin')
        await expect(page.getByLabel('分支')).toHaveValue('main')
        await expect(page.getByText('推送到这个分支会自动部署。')).toBeVisible()
        await shot(page, n('17-repo-picker'))
        await page.getByRole('button', { name: '下一步' }).click()
        await page.getByRole('button', { name: '下一步' }).click()
        await expect(page.getByText('推送自动部署')).toBeVisible()
        await page.getByRole('button', { name: '只创建，先不部署' }).click()
        expect((await mockRequest(page, 'POST', /\/projects\/prj_shop\/services$/)).body.source).toMatchObject({
          type: 'git',
          github_repo_id: 7003,
          branch: 'main',
        })
        await expect(page).toHaveURL(/\/services\/svc_/)
      })

      test('wizard', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        // GitHub App configured but nothing installed yet: the public URL path, with a nudge.
        await page.goto(`${ORG}/projects/prj_shop/new?gh=none`)
        await page.getByLabel('仓库地址').fill('https://github.com/harbor/shop-admin')
        await expect(page.getByTestId('wizard-github-gate').getByTestId('github-connect')).toBeVisible()
        await shot(page, n('04-wizard-1-source'))
        await page.getByRole('button', { name: '下一步' }).click()
        await page.getByLabel(/自己的域名/).fill('admin.harbor.dev')
        await shot(page, n('05-wizard-2-domain'))
        await page.getByRole('button', { name: '下一步' }).click()
        await page.getByRole('button', { name: /高级设置/ }).click()
        await shot(page, n('06-wizard-3-confirm'))
      })

      test('deploy tab live', async ({ page }) => {
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_api`)
        await expect(page.getByText('构建中').first()).toBeVisible()
        await expect(page.getByRole('heading', { name: '最近部署' })).toBeVisible()
        await expect(page.getByRole('link', { name: '查看全部部署' })).toBeVisible()
        await page.waitForTimeout(1500)
        await shot(page, n('07-deploy-live'))
      })

      test('deployments list', async ({ page }) => {
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_web/deployments`)
        if (vp === 'mobile') await page.getByRole('button', { name: '菜单', exact: true }).click()
        await expect(page.getByRole('link', { name: '部署', exact: true })).toHaveAttribute('aria-current', 'page')
        if (vp === 'mobile') await page.keyboard.press('Escape')
        await expect(page.getByText('每个服务每个环境保留最近 10 次')).toBeVisible()
        await expect(page.getByRole('link', { name: /查看详情: 首页推荐位改版/ })).toBeAttached()
        await shot(page, n('35-deployments-list'))
      })

      test('deployment detail live', async ({ page }) => {
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_api/deployments`)
        await page.getByRole('link', { name: /查看详情: perf: 商品搜索加缓存/ }).click()
        await expect(page.getByRole('heading', { name: /商品搜索加缓存/ })).toBeVisible()
        await expect(page.getByRole('link', { name: '全部部署' })).toBeVisible()
        // Deep links survive a reload.
        await page.reload()
        await expect(page.getByText('#0 cloning').first()).toBeVisible()
        await page.waitForTimeout(1500)
        await shot(page, n('36-deployment-detail-live'))
      })

      test('deployment detail failed', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_web/deployments`)
        await page.getByRole('link', { name: /查看详情: chore: 升级 Next.js/ }).click()
        await expect(page.getByText('失败原因')).toBeVisible()
        await expect(page.getByRole('button', { name: '重新部署' }).last()).toBeVisible()
        await shot(page, n('36b-deployment-detail-failed'))
      })

      test('deployment detail pruned', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_web/deployments`)
        await page.getByRole('link', { name: /查看详情: chore: 依赖安全更新/ }).click()
        await expect(page.getByText('日志已清理', { exact: true })).toBeVisible()
        await expect(page.getByText('每个服务每个环境保留最近 10 次部署、且 5 天内的日志')).toBeVisible()
        await shot(page, n('36c-deployment-detail-pruned'))
      })

      test('deployment log of an image service', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_blog/deployments`)
        await page.getByRole('link', { name: /查看详情: nginx:1.27-alpine/ }).first().click()
        // Every source has a deployment log, and it is the default view.
        await expect(page.getByRole('radio', { name: '部署日志' })).toHaveAttribute('aria-checked', 'true')
        await expect(page.getByText('Pulling nginx:1.27-alpine on node tokyo-1 (node_tokyo1)…')).toBeVisible()
        await expect(page.getByText('Configuration complete; ready for start up')).toBeVisible()
        await expect(page.getByText('Deployment is live.')).toBeVisible()
        await shot(page, n('36d-deployment-log-image'))
      })

      test('deploy tab failed', async ({ page }) => {
        test.skip(darkOnly)
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_worker`)
        await expect(page.getByText('失败原因')).toBeVisible()
        await shot(page, n('07b-deploy-failed'))
      })

      test('logs unavailable', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        // A deep link with ?tab= lands on that tab.
        await page.goto(`${ORG}/services/svc_web?tab=logs&logs=down`)
        await expect(page).toHaveURL(/\/services\/svc_web\/logs/)
        await expect(page.getByText('日志暂不可用')).toBeVisible()
        await page.waitForTimeout(2500)
        // One stream, one fetch probe that learns "503", and no retry loop after that.
        const c = await page.evaluate(() => (window as unknown as { __berthMock: { logStreams: number; logProbes: number } }).__berthMock)
        expect({ streams: c.logStreams, probes: c.logProbes }).toEqual({ streams: 1, probes: 1 })
        await shot(page, n('20-logs-unavailable'))
      })

      test('logs tab', async ({ page }) => {
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_web/logs`)
        await expect(page.getByText('已连接')).toBeVisible()
        await page.waitForTimeout(1200)
        await shot(page, n('08-logs'))
      })

      test('variables tab', async ({ page }) => {
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_web/variables`)
        await expect(page.getByText('DATABASE_URL')).toBeVisible()
        await page.getByRole('button', { name: '添加变量' }).first().click()
        await page.getByPlaceholder('DATABASE_URL').fill('NEW_FEATURE_FLAG')
        await shot(page, n('09-variables'))
      })

      test('metrics tab', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_api/metrics`)
        await expect(page.locator('.chart-host svg').first()).toBeVisible()
        await page.waitForTimeout(600)
        await shot(page, n('10-metrics'))
      })

      test('nodes add dialog', async ({ page }) => {
        await prep(page, theme)
        await page.goto(`${ORG}/nodes`)
        await expect(page.getByTestId('nodes-list').getByText('tokyo-1', { exact: true })).toBeVisible()
        await shot(page, n('11-nodes'))
        await page.getByRole('button', { name: '添加节点' }).first().click()
        await page.getByRole('button', { name: '生成命令' }).click()
        await expect(page.getByText('这条命令只显示这一次', { exact: false })).toBeVisible()
        await shot(page, n('12-nodes-add-dialog'), false)
      })

      test('nodes multi-node details', async ({ page }) => {
        test.skip(darkOnly)
        await prep(page, theme)
        await page.goto(`${ORG}/nodes?enroll=off`)
        const warnings = page.getByTestId('node-warnings')
        await expect(warnings.getByText('3 个问题需要处理')).toBeVisible()
        await expect(warnings.getByText('容器网络隔离没有生效')).toBeVisible()
        // The server's sentence (with its reason) is shown as it is.
        await expect(warnings.getByText('Reason: iptables: permission denied', { exact: false })).toBeVisible()
        await shot(page, n('11c-nodes-warnings'))
        await page.getByText('走中继', { exact: true }).first().hover()
        await expect(page.getByRole('tooltip').getByText('走中继：速度较慢，放行 UDP 41641 可直连')).toBeVisible()
        await shot(page, n('11b-nodes-relayed-tooltip'), false)
        await page.getByRole('button', { name: '添加节点' }).first().click()
        await page.getByRole('button', { name: '生成命令' }).click()
        await expect(page.getByText('这台面板没有开启节点接入')).toBeVisible()
        await shot(page, n('12b-nodes-enroll-off'), false)
      })

      test('node public address', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/nodes`)
        await page.getByRole('button', { name: '设置 tokyo-1 的公网地址' }).click()
        const dialog = page.getByRole('dialog')
        await expect(dialog.getByText('自动检测到：198.51.100.20')).toBeVisible()
        await dialog.getByLabel('公网地址').fill('not an address!')
        await dialog.getByRole('button', { name: '保存' }).click()
        await expect(dialog.getByText('要填 IP 地址或域名')).toBeVisible()
        await dialog.getByLabel('公网地址').fill('db.harbor.dev')
        await shot(page, n('12c-nodes-public-address'), false)
        if (darkOnly) return
        await dialog.getByRole('button', { name: '保存' }).click()
        await expect(page.getByRole('dialog')).toHaveCount(0)
        const patches = await page.evaluate(() =>
          (window as unknown as { __berthMock: { requests: MockReq[] } }).__berthMock.requests.filter((r) => r.method === 'PATCH'),
        )
        expect(patches.map((r) => r.body)).toEqual([{ public_address: 'not an address!' }, { public_address: 'db.harbor.dev' }])
        await expect(page.getByText('db.harbor.dev').filter({ visible: true }).first()).toBeVisible()
      })

      test('database external host unknown', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_pg/connection?pubip=none`)
        const ext = page.getByTestId('db-external')
        await expect(ext.getByText('还不知道这台服务器的公网 IP')).toBeVisible()
        await expect(ext.getByRole('link', { name: '去节点页设置' })).toBeVisible()
        await expect(page.getByTestId('db-external-url')).toHaveCount(0)
        await shot(page, n('24e-database-external-host-unknown'))
      })

      test('templates gallery and install', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/new`)
        await page.getByRole('link', { name: '从模板创建' }).click()
        await expect(page.getByRole('heading', { name: '从模板创建' })).toBeVisible()
        await expect(page.getByText('Vaultwarden')).toBeVisible()
        await shot(page, n('21-templates'))
        if (darkOnly) return
        await page.getByRole('button', { name: /Vaultwarden/ }).click()
        const dialog = page.getByRole('dialog')
        // Vaultwarden's admin token is optional and left empty (the /admin page stays off), so nothing is generated.
        await expect(dialog.getByRole('textbox', { name: 'ADMIN_TOKEN' })).toHaveValue('')
        await expect(dialog.getByText('自动生成密码')).toHaveCount(0)
        await dialog.getByLabel(/DOMAIN/).fill('https://vault.harbor.dev')
        await shot(page, n('21b-template-install'), false)
        await dialog.getByRole('button', { name: '查看将创建的内容' }).click()
        await expect(dialog.getByText('将创建这些服务（1 个）')).toBeVisible()
        expect((await mockRequest(page, 'POST', /\/templates\/vaultwarden$/)).body).toEqual({ variables: { DOMAIN: 'https://vault.harbor.dev', SIGNUPS_ALLOWED: 'false' }, databases: {} })
        await shot(page, n('21c-template-plan'), false)
        await dialog.getByRole('button', { name: '创建' }).click()
        await expect(page.getByText('已从模板创建 Vaultwarden', { exact: false })).toBeVisible()
        await expect(page.getByRole('link', { name: 'vaultwarden', exact: true })).toBeVisible()
        await page.goto(`${ORG}/projects/prj_shop/templates`)
        await page.getByRole('button', { name: /VaultS3/ }).click()
        await expect(page.getByRole('dialog').getByText('VAULTS3_SECRET_KEY')).toBeVisible()
        await expect(page.getByRole('dialog').getByText('自动生成密码')).toBeVisible()
        await shot(page, n('21d-template-vaults3'), false)
      })

      test('compose import', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/compose`)
        await page.getByLabel('docker-compose.yml').fill(
          ['services:', '  shop_web:', '    image: ghcr.io/harbor/shop-web:2.1', '    ports: ["8080:3000"]', '    restart: always', '    privileged: true',
           '    environment:', '      - NODE_ENV=production', '      - API_URL=http://api:3000', '    depends_on: [cache]', '  cache:', '    image: redis:7-alpine',
           '    volumes:', '      - cache-data:/data', 'volumes:', '  cache-data: {}'].join('\n'),
        )
        await page.getByRole('button', { name: '检查' }).click()
        await expect(page.getByText('将创建这些服务（2 个）')).toBeVisible()
        await expect(page.getByText('安全相关设置')).toBeVisible()
        await shot(page, n('22-compose-plan'))
        if (darkOnly) return
        await page.getByRole('button', { name: '导入 2 个服务' }).click()
        await expect(page.getByText('已导入 2 个服务', { exact: false })).toBeVisible()
        // A bind mount rejects the whole file, with every problem listed.
        await page.goto(`${ORG}/projects/prj_shop/compose`)
        await page.getByLabel('docker-compose.yml').fill('services:\n  app:\n    image: nginx\n    volumes:\n      - ./html:/usr/share/nginx/html\n')
        await page.getByRole('button', { name: '检查' }).click()
        await expect(page.getByText('这些问题要先改掉')).toBeVisible()
        await shot(page, n('22b-compose-rejected'))
      })

      test('add a database', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/database`)
        await page.getByRole('radio', { name: /Redis/ }).click()
        await expect(page.getByLabel('服务名称')).toHaveValue('redis')
        await page.getByRole('checkbox').first().check()
        await shot(page, n('23-database-new'))
        if (darkOnly) return
        await page.getByRole('button', { name: '创建数据库' }).click()
        expect((await mockRequest(page, 'POST', /\/projects\/prj_shop\/services$/)).body).toMatchObject({
          name: 'redis',
          source: { type: 'database', database_kind: 'redis', database_version: '7' },
          link_to: ['svc_web'],
          // The schedule picker's default; a create body's backup_schedule replaces backup_hour.
          backup_schedule: { enabled: true, frequency: 'daily', hour: 3, minute: 0 },
        })
        await expect(page).toHaveURL(/\/connection$/)
        await expect(page.getByText('redis://default:••••••••@redis:6379/0', { exact: true })).toBeVisible()
      })

      test('libsql database', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/database`)
        await page.getByRole('radio', { name: /libSQL/ }).click()
        await expect(page.getByLabel('服务名称')).toHaveValue('libsql')
        await page.getByRole('checkbox').first().check()
        await expect(page.getByText('+ LIBSQL_URL, LIBSQL_AUTH_TOKEN')).toBeVisible()
        await shot(page, n('23b-database-new-libsql'))
        if (darkOnly) return
        await page.getByRole('button', { name: '创建数据库' }).click()
        expect((await mockRequest(page, 'POST', /\/projects\/prj_shop\/services$/)).body).toMatchObject({
          name: 'libsql',
          source: { type: 'database', database_kind: 'libsql', database_version: '0.24' },
          link_to: ['svc_web'],
        })
        await expect(page).toHaveURL(/\/connection$/)
        // A token instead of user and password; the URL carries no credentials.
        const internal = page.getByTestId('db-internal')
        await expect(internal.getByText('http://libsql:8080', { exact: true })).toBeVisible()
        await expect(internal.getByText('用户名', { exact: true })).toHaveCount(0)
        await expect(internal.getByText('访问令牌', { exact: true })).toBeVisible()
        await expect(internal.getByRole('button', { name: '显示 内部连接 URL' })).toHaveCount(0)
        await expect(internal.getByText('LIBSQL_AUTH_TOKEN', { exact: true })).toBeVisible()
        await expect(page.getByText('已创建数据库 libsql')).toHaveCount(0, { timeout: 15_000 })
        await shot(page, n('24e-database-libsql-connection'))
        await page.getByTestId('db-password').getByRole('button', { name: '显示 访问令牌' }).click()
        await mockRequest(page, 'POST', /\/connection\/reveal$/)
        await expect(page.getByTestId('db-password').locator('[data-secret=shown]')).toHaveText(/^eyJhbGciOiJFZERTQSIs/)
        // External access is TLS-only and libSQL has no TLS listener, so it cannot be turned on.
        const ext = page.getByTestId('db-external')
        await expect(ext.getByRole('switch', { name: '开启外部访问' })).toBeDisabled()
        await expect(ext.getByText(zh.dbConn.tlsUnsupported, { exact: true })).toBeVisible()
        await expect(ext.getByTestId('db-external-url')).toHaveCount(0)
        await shot(page, n('24f-database-libsql-external'))
        if (vp === 'mobile') await page.getByRole('button', { name: '菜单', exact: true }).click()
        await page.getByRole('link', { name: '备份', exact: true }).click()
        await page.getByRole('button', { name: /怎么恢复备份/ }).click()
        await expect(page.getByText('"$LIBSQL_URL/v2/pipeline"', { exact: false }).filter({ visible: true })).toBeVisible()
        await shot(page, n('25b-database-backups-libsql'))
      })

      test('database connection and backups', async ({ page }) => {
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_pg/connection`)
        const internal = page.getByTestId('db-internal')
        await expect(internal.getByText('postgres://app:••••••••@main-db:5432/app?sslmode=disable', { exact: true })).toBeVisible()
        await expect(page.getByTestId('db-external-host').getByText('198.51.100.20', { exact: true })).toBeVisible()
        // External access is always TLS; the default self-signed CA is verified with the downloaded ca.pem.
        await expect(page.getByText('postgres://app:••••••••@198.51.100.20:23817/app?sslmode=verify-full&sslrootcert=ca.pem', { exact: true })).toBeVisible()
        await expect(page.getByRole('link', { name: '域名' })).toHaveCount(0)
        await shot(page, n('24-database-connection'))
        if (!darkOnly) {
          // Revealing asks the API (audited) and shows the real values in place.
          await internal.getByRole('button', { name: '显示 内部连接 URL' }).click()
          await mockRequest(page, 'POST', /\/services\/svc_pg\/connection\/reveal$/)
          await expect(internal.getByText(/^postgres:\/\/app:[A-Za-z0-9]{32}@main-db:5432\/app\?sslmode=disable$/)).toBeVisible()
          await page.getByTestId('db-password').getByRole('button', { name: '显示 密码' }).click()
          await expect(page.getByTestId('db-password').locator('[data-secret=shown]')).toHaveText(/^[A-Za-z0-9]{32}$/)
          await expect(page.getByTestId('db-external-url').locator('[data-secret=hidden]')).toBeVisible()
          await shot(page, n('24d-database-credentials-revealed'))
        }
        if (vp === 'mobile') await page.getByRole('button', { name: '菜单', exact: true }).click()
        await page.getByRole('link', { name: '备份', exact: true }).click()
        await expect(page.getByText('pg_dump exited', { exact: false }).filter({ visible: true })).toBeVisible()
        await shot(page, n('25-database-backups'))
        if (darkOnly) return
        await page.getByRole('button', { name: '立即备份' }).click()
        await expect(page.getByText('进行中')).toBeVisible()
        // The stored legacy hour shows as daily 03:00 UTC; moving it to 05:00 saves the whole schedule.
        await expect(page.getByLabel('按计划自动备份')).toBeChecked()
        await selectOption(page.getByLabel('时间', { exact: true }), '05:00')
        await page.getByRole('button', { name: '保存计划' }).click()
        expect((await mockRequest(page, 'PUT', /\/backup-schedule$/)).body).toEqual({ enabled: true, frequency: 'daily', hour: 5, minute: 0, timezone: 'UTC', retention: {} })
      })

      test('database external access', async ({ page }) => {
        test.skip(darkOnly)
        await prep(page, theme)
        // The node cannot program its firewall: the allowlist warning shows.
        await page.goto(`${ORG}/services/svc_pg/connection?allowlist=off`)
        const ext = page.getByTestId('db-external')
        await expect(ext.getByText('白名单未生效')).toBeVisible()
        // A fixed reason, never the node's raw iptables output.
        await expect(ext.getByText('节点上的 agent 没有以 root 运行', { exact: false })).toBeVisible()
        await expect(ext.getByText('iptables-restore', { exact: false })).toHaveCount(0)
        await shot(page, n('24b-database-external-not-enforced'))
        if (vp === 'mobile') return
        // Custom port: reserved ports are refused before saving, a bad CIDR row is flagged.
        await ext.getByRole('radio', { name: '自定义' }).click()
        await ext.getByPlaceholder('例如 25432').fill('41641')
        await expect(ext.getByText('这个端口被平台占用了，换一个')).toBeVisible()
        await ext.getByPlaceholder('例如 25432').fill('25432')
        await ext.getByRole('button', { name: '添加 IP 段' }).click()
        await ext.getByLabel('允许的 IP 段 3').fill('10.0.0.300/8')
        await expect(ext.getByText('不是有效的 IP 或 CIDR')).toBeVisible()
        await expect(ext.getByRole('button', { name: '保存' })).toBeDisabled()
        await ext.getByLabel('允许的 IP 段 3').fill('198.51.100.7')
        await expect(ext.getByText(zh.dbConn.warnRecreate)).toBeVisible()
        await ext.getByRole('button', { name: '保存' }).click()
        await expect(page.getByRole('dialog')).toBeVisible()
        await shot(page, n('24c-database-external-confirm'), false)
        await page.getByRole('button', { name: '保存并重建' }).click()
        expect((await mockRequest(page, 'PUT', /\/external-access$/)).body).toEqual({
          enabled: true,
          port: 25432,
          allow_cidrs: ['203.0.113.0/24', '2001:db8:42::/48', '198.51.100.7'],
          tls_issuer: 'self_signed',
        })
        await expect(ext.getByText('postgres://app:••••••••@198.51.100.20:25432/app?sslmode=verify-full&sslrootcert=ca.pem', { exact: true })).toBeVisible()
        await expect(ext.getByText('已排队重新部署数据库，几秒钟后生效')).toBeVisible()
        // Turning it off also recreates the database; the address goes away.
        await ext.getByRole('switch', { name: '开启外部访问' }).click()
        await ext.getByRole('button', { name: '保存' }).click()
        await page.getByRole('button', { name: '保存并重建' }).click()
        await expect(ext.getByTestId('db-external-url')).toHaveCount(0)
        await expect(ext.getByText('在节点的公网地址上开放一个端口，转发到数据库。')).toBeVisible()
        // The running container still holds the old port until it is replaced: closed, reserved.
        await expect(ext.getByTestId('db-external-closing').getByText('端口 25432 已对所有来源关闭', { exact: false })).toBeVisible()
        // Moved to another port: the old one is closing while the new one is on.
        await page.goto(`${ORG}/services/svc_pg/connection?extclosing=1&allowlist=on`)
        await expect(page.getByTestId('db-external-closing').getByText('端口 25433 已对所有来源关闭', { exact: false })).toBeVisible()
        await shot(page, n('24g-database-external-closing'))
      })

      test('team settings: quotas, notifications, backup storage', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/settings`)
        await expect(page.getByTestId('quota-usage').getByText('服务')).toBeVisible()
        if (vp === 'mobile') await page.getByRole('button', { name: '菜单', exact: true }).click()
        await page.getByRole('link', { name: '通知' }).click()
        await expect(page.getByText('ops@harbor.dev')).toBeVisible()
        await shot(page, n('26-notifications'))
        if (!darkOnly) {
          await page.getByRole('button', { name: '添加渠道' }).click()
          const dialog = page.getByRole('dialog')
          await dialog.getByRole('radio', { name: /Telegram/ }).click()
          await dialog.getByLabel('Bot Token').fill('123456:ABCDEF-secret-token')
          await dialog.getByLabel('Chat ID 或频道').fill('@harbor_ops')
          await dialog.getByRole('switch', { name: '全部事件' }).click()
          await dialog.getByRole('checkbox', { name: '节点离线' }).check()
          await shot(page, n('26b-notification-add'), false)
          // The channels the page loaded, read before saving so the comparison does not depend on positions.
          const fixtureIds: string[] = await page.evaluate(async () => {
            const { notifications } = await import(/* @vite-ignore */ '/src/mock/fixtures.ts' as string)
            return notifications.items.map((c: { id: string }) => c.id)
          })
          await dialog.getByRole('button', { name: '保存' }).click()
          const put = await mockRequest(page, 'PUT', /\/notifications$/)
          // Every existing channel goes back, without secrets (kept server side); the new one carries its token.
          expect(put.body.items).toHaveLength(fixtureIds.length + 1)
          const added = put.body.items.filter((c: any) => c.target === '@harbor_ops')
          expect(added).toHaveLength(1)
          const existing = put.body.items.filter((c: any) => c.target !== '@harbor_ops')
          expect(existing.map((c: any) => c.id).sort()).toEqual([...fixtureIds].sort())
          expect(existing.every((c: any) => !('url' in c) && !('bot_token' in c))).toBe(true)
          expect(added[0]).toMatchObject({ kind: 'telegram', target: '@harbor_ops', bot_token: '123456:ABCDEF-secret-token', events: ['deployment.failed', 'node.offline'] })
          await expect(page.getByText('@harbor_ops')).toBeVisible()
          await expect(page.getByText('ABCDEF-secret-token')).toHaveCount(0)
        }
        if (vp === 'mobile') await page.getByRole('button', { name: '菜单', exact: true }).click()
        await page.getByRole('link', { name: '备份存储' }).click()
        await expect(page.getByLabel('Bucket')).toHaveValue('harbor-backups')
        await expect(page.getByText('已保存（••••kL9q），留空保持不变。')).toBeVisible()
        await shot(page, n('27-backup-target'))
      })

      test('quota error explains the numbers', async ({ page }) => {
        test.skip(darkOnly || vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_web?quota=full`)
        await page.getByRole('button', { name: '重新构建' }).click()
        await expect(page.getByText(zh.quota.errors.deployMemory('web', 34816, 32768), { exact: false })).toBeVisible()
        await shot(page, n('28-quota-error'), false)
      })

      test('terminal', async ({ page }) => {
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_web/terminal`)
        await expect(page.getByTestId('terminal-warning')).toHaveText('在线上容器里执行命令；终端里能看到环境变量的值')
        await page.getByRole('button', { name: '连接' }).click()
        await expect(page.getByTestId('terminal-status')).toContainText('已连接')
        const term = page.locator('.wterm')
        await expect(term).toContainText('root@web')
        await term.click()
        for (const cmd of ['ls', 'echo hello from berth', 'env']) {
          await page.keyboard.type(cmd)
          await page.keyboard.press('Enter')
        }
        await expect(term).toContainText('hello from berth')
        await expect(term).toContainText('DATABASE_URL=***')
        await shot(page, n('29-terminal'))
      })

      test('team settings: terminal for members', async ({ page }) => {
        await prep(page, theme)
        await page.goto(`${ORG}/settings`)
        const sw = page.getByRole('switch', { name: '成员也可以使用终端' })
        await expect(sw).not.toBeChecked()
        await sw.click()
        expect((await mockRequest(page, 'PATCH', /^\/orgs\/org_harbor$/)).body).toEqual({ terminal_for_members: true })
        await expect(sw).toBeChecked()
        await expect(page.getByText('成员现在可以使用终端')).toBeVisible()
        await shot(page, n('30-settings-terminal'))
      })

      test('platform settings: panel domain, check DNS, save, issue, switch', async ({ page }) => {
        test.slow()
        await prep(page, theme)
        await page.goto(`${ORG}/settings`)
        if (vp === 'mobile') await page.getByRole('button', { name: '菜单', exact: true }).click()
        await page.getByRole('link', { name: '平台', exact: true }).click()
        await expect(page.getByRole('link', { name: '访问域名', exact: true })).toHaveAttribute('aria-current', 'page')
        await expect(page.getByTestId('panel-url')).toContainText('http://203.0.113.10:7000')
        await expect(page.getByTestId('panel-cert')).toHaveCount(0)
        await shot(page, n('50-panel-domain-empty'))

        const input = page.getByLabel('域名', { exact: true })
        const check = page.getByRole('button', { name: '检查 DNS' })
        const dns = page.getByTestId('dns-result')
        await input.fill('wrong.harbor.dev')
        await check.click()
        await expect(dns.getByText('解析到了别的地址')).toBeVisible()
        await expect(dns.getByText('203.0.113.99')).toBeVisible()
        await expect(dns.getByText('tokyo-1')).toBeVisible()
        await expect(dns.getByRole('button', { name: '仍然保存' })).toBeVisible()
        await shot(page, n('50b-panel-domain-dns-mismatch'))

        await input.fill('panel.harbor.dev')
        await check.click()
        await expect(dns.getByText('解析正确')).toBeVisible()
        await shot(page, n('50c-panel-domain-dns-ok'))

        await page.getByRole('button', { name: '保存', exact: true }).click()
        expect((await mockRequest(page, 'PUT', /^\/platform\/panel-domain$/)).body).toEqual({ domain: 'panel.harbor.dev' })
        const cert = page.getByTestId('panel-cert')
        await expect(cert.getByText('等待签发')).toBeVisible()
        await expect(page.getByTestId('panel-github-urls').getByText('https://panel.harbor.dev/api/v1/github/webhook')).toBeVisible()
        await shot(page, n('50d-panel-domain-pending'))

        // The page polls every 5 s; the mock issues the certificate on that GET.
        await expect(cert.getByText('已签发')).toBeVisible({ timeout: 15_000 })
        await expect(page.getByRole('switch', { name: /只允许通过域名访问/ })).toBeDisabled()
        await shot(page, n('50e-panel-domain-ready'))

        await cert.getByRole('button', { name: '切换到 https://panel.harbor.dev' }).click()
        const dialog = page.getByRole('dialog')
        await expect(dialog.getByText('旧地址仍然可以访问。')).toBeVisible()
        await shot(page, n('50f-panel-domain-switch-confirm'), false)
        await dialog.getByRole('button', { name: '切换', exact: true }).click()
        await expect(page.getByTestId('panel-url')).toContainText('https://panel.harbor.dev')
        await expect(page.getByRole('link', { name: '打开 https://panel.harbor.dev' })).toHaveAttribute(
          'href',
          'https://panel.harbor.dev/o/org_harbor/settings/platform',
        )
        const sw = page.getByRole('switch', { name: /只允许通过域名访问/ })
        await sw.click()
        expect((await mockRequest(page, 'PUT', /^\/platform\/panel-domain$/, (r) => 'https_only' in r.body)).body).toEqual({
          domain: 'panel.harbor.dev',
          https_only: true,
        })
        await expect(sw).toBeChecked()
        await expect(page.getByText('现在只能通过域名访问')).toBeVisible()
        await noToasts(page)
        await shot(page, n('50g-panel-domain-switched'))
      })

      test('platform settings: failed certificate, save anyway, remove', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        test.slow()
        await prep(page, theme)
        await page.goto(`${ORG}/settings/platform`)
        const input = page.getByLabel('域名', { exact: true })
        // Saving a name that resolves elsewhere: the API refuses it, the page shows why and offers to save anyway.
        await input.fill('wrong.harbor.dev')
        await page.getByRole('button', { name: '保存', exact: true }).click()
        const dns = page.getByTestId('dns-result')
        await expect(dns.getByText('解析到了别的地址')).toBeVisible()
        await dns.getByRole('button', { name: '仍然保存' }).click()
        expect((await mockRequest(page, 'PUT', /^\/platform\/panel-domain$/, (r) => !!r.body.skip_dns_check)).body).toEqual({
          domain: 'wrong.harbor.dev',
          skip_dns_check: true,
        })
        await expect(page.getByTestId('panel-cert').getByText('等待签发')).toBeVisible()
        await expect(dns).toHaveCount(0)
        // A failed order (mock preset; names under "fail." fail the same way on the next poll).
        await page.goto(`${ORG}/settings/platform?pd=failed`)
        const cert = page.getByTestId('panel-cert')
        await expect(cert.getByText('签发失败')).toBeVisible()
        await expect(cert.getByText('证书申请失败')).toBeVisible()
        await expect(cert.getByText(/urn:ietf:params:acme:error:unauthorized/)).toBeVisible()
        await expect(cert.getByRole('button', { name: /切换到/ })).toHaveCount(0)
        await shot(page, n('50h-panel-domain-failed'))

        await page.getByRole('button', { name: '移除域名' }).click()
        const dialog = page.getByRole('dialog')
        await expect(dialog.getByText('面板地址会回到 http://203.0.113.10:7000', { exact: false })).toBeVisible()
        await shot(page, n('50i-panel-domain-remove'), false)
        await dialog.getByRole('button', { name: '移除域名' }).click()
        await mockRequest(page, 'DELETE', /^\/platform\/panel-domain$/)
        await expect(page.getByTestId('panel-cert')).toHaveCount(0)
        await expect(input).toHaveValue('')
      })

      test('platform settings: a domain set while the panel stays on another one', async ({ page }) => {
        test.skip(darkOnly)
        await prep(page, theme)
        await page.goto(`${ORG}/settings/platform?pd=switched`)
        const input = page.getByLabel('域名', { exact: true })
        await expect(input).toHaveValue('panel.harbor.dev')
        await input.fill('berth.harbor.dev')
        await page.getByRole('button', { name: '保存', exact: true }).click()
        await expect(page.getByText('切换之前，面板继续使用 https://panel.harbor.dev', { exact: false })).toBeVisible()
        await expect(page.getByTestId('panel-github-urls').getByText('https://berth.harbor.dev/api/v1/github/webhook')).toBeVisible()
        await expect(page.getByText('203.0.113.10:7001', { exact: true })).toBeVisible()
        await noToasts(page)
        await shot(page, n('50j-panel-domain-moving'))
      })

      test('platform settings: hidden from other users', async ({ page }) => {
        test.skip(darkOnly)
        await prep(page, theme)
        await page.goto(`${ORG}/settings?admin=0`)
        if (vp === 'mobile') await page.getByRole('button', { name: '菜单', exact: true }).click()
        await expect(page.getByRole('link', { name: '通知' })).toBeVisible()
        await expect(page.getByRole('link', { name: '平台', exact: true })).toHaveCount(0)
        await page.goto(`${ORG}/settings/platform`)
        await expect(page.getByText('只有平台管理员能修改平台设置')).toBeVisible()
        const gets = await page.evaluate(() => (window as unknown as { __berthMock: { gets: string[] } }).__berthMock.gets)
        expect(gets.filter((g) => g.startsWith('/platform'))).toEqual([])
        await shot(page, n('50k-platform-admin-only'))
      })

      test('service page menu on a phone', async ({ page }) => {
        test.skip(vp !== 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_web`)
        await expect(page.getByRole('link', { name: '返回 在线商城' })).toBeVisible()
        await shot(page, n('31-service-back-link'), false)
        await page.getByRole('button', { name: '菜单' }).click()
        await expect(page.getByRole('dialog').getByRole('region', { name: '切换服务' }).getByRole('link', { name: 'api', exact: true })).toBeVisible()
        await shot(page, n('31b-service-menu'), false)
      })

      test('previews tab with previews off', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_blog#previews`)
        await expect(page.getByText('这个项目没开预览环境')).toBeVisible()
        await shot(page, n('32-project-previews-off'))
      })

      test('service settings danger zone', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_worker/settings?tab=danger`)
        await expect(page.getByRole('heading', { name: '删除服务' })).toBeVisible()
        await shot(page, n('33-service-settings'))
      })

      test('database delete: what goes', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_pg/settings?tab=danger`)
        const impact = page.getByTestId('delete-impact')
        await expect(impact.getByText('删除数据卷 data')).toBeVisible()
        await expect(impact.getByText(/已经存到 S3 的备份会保留/)).toBeVisible()
        await expect(impact.getByText(/从关联的服务 api 中删除变量 POSTGRES_URL/)).toBeVisible()
        const del = page.getByRole('button', { name: '删除服务' })
        await expect(del).toBeDisabled()
        await page.getByRole('textbox', { name: '输入 main-db 以确认' }).fill('main-db')
        await del.scrollIntoViewIfNeeded()
        await shot(page, n('33b-database-delete'), false)
        if (darkOnly) return
        await del.click()
        await mockRequest(page, 'DELETE', /\/services\/svc_pg$/)
        await expect(page).toHaveURL(/\/projects\/prj_shop/)
      })

      test('project delete: what goes', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/settings/advanced`)
        const impact = page.getByTestId('delete-impact')
        await expect(impact.getByText(/删除这些服务的数据卷：main-db/)).toBeVisible()
        const del = page.getByRole('button', { name: '删除项目' })
        await expect(del).toBeDisabled()
        await page.getByRole('textbox', { name: '输入 在线商城 以确认' }).fill('在线商城')
        await expect(del).toBeEnabled()
        await shot(page, n('19d-project-delete'))
        if (darkOnly) return
        await del.click()
        await mockRequest(page, 'DELETE', /\/projects\/prj_shop$/)
        await expect(page).toHaveURL(new RegExp(`${ORG}$`))
      })

      test('project settings: general', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/settings`)
        const name = page.getByRole('textbox', { name: '项目名称' })
        await expect(name).toHaveValue('在线商城')
        await shot(page, n('19e-project-settings-general'))
        if (darkOnly) return
        await name.fill('新商城')
        await page.getByRole('button', { name: '保存' }).click()
        expect((await mockRequest(page, 'PATCH', /\/projects\/prj_shop$/)).body).toEqual({ name: '新商城' })
        // The project name lives in the sidebar scope switcher.
        if (vp === 'desktop') await expect(page.getByRole('complementary').getByText('新商城')).toBeVisible()
      })

      test('capabilities settings', async ({ page }) => {
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/settings/capabilities`)
        await expect(page.getByTestId('valkey-status')).toHaveText('运行中')
        await expect(page.getByRole('switch', { name: 'KV 存储' })).toBeChecked()
        await shot(page, n('50-capabilities'))
        if (vp === 'mobile') return
        // KV is the last Valkey capability once queues and alarms are off.
        for (const name of ['延时消息', '队列']) {
          await page.getByRole('switch', { name }).click()
          await expect(page.getByRole('switch', { name })).not.toBeChecked()
        }
        await page.getByRole('switch', { name: 'KV 存储' }).click()
        const dialog = page.getByRole('dialog', { name: '关闭后会删除 Valkey 实例和里面的数据' })
        await dialog.getByRole('textbox').fill('在线商城')
        await shot(page, n('51-capabilities-confirm'), false)
        if (darkOnly) return
        await dialog.getByRole('button', { name: '关闭并删除数据' }).click()
        expect((await mockRequest(page, 'PUT', /\/capabilities\/kv$/, (r) => r.body.confirm === '在线商城')).body).toEqual({ enabled: false, confirm: '在线商城' })
        await expect(dialog).toHaveCount(0)
        await expect(page.getByRole('switch', { name: 'KV 存储' })).not.toBeChecked()
      })

      test('capabilities: Valkey being created, and failed', async ({ page }) => {
        test.skip(darkOnly || vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/settings/capabilities?valkey=provisioning`)
        await expect(page.getByTestId('valkey-status')).toHaveText('正在创建')
        await expect(page.getByRole('switch', { name: '队列' })).toBeDisabled()
        await shot(page, n('52-capabilities-provisioning'))
        await page.goto(`${ORG}/projects/prj_shop/settings/capabilities?valkey=failed`)
        await expect(page.getByText('no node has 64 MB of free memory')).toBeVisible()
        await shot(page, n('53-capabilities-failed'))
      })

      test('capability empty states and coming soon', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_blog/kv`)
        await expect(page.getByRole('button', { name: '开启 KV' })).toBeVisible()
        await shot(page, n('54-kv-empty-state'))
        await page.goto(`${ORG}/projects/prj_blog/queues`)
        await expect(page.getByRole('button', { name: '开启队列' })).toBeVisible()
        await shot(page, n('55-queues-empty-state'))
        await page.goto(`${ORG}/projects/prj_internal/cron`)
        await expect(page.getByTestId('cron-jobs')).toBeVisible()
        await shot(page, n('56-cron-empty'))
      })

      for (const lang of ['zh', 'en'] as const) {
        test(`cron page (${lang})`, async ({ page }) => {
          await prep(page, theme, lang)
          const s = (x: string) => n(`${x}-${lang}`)
          await page.goto(`${ORG}/projects/prj_shop/cron?cron=on`)
          await expect(page.getByTestId('cron-jobs').getByText('cleanup', { exact: true })).toBeVisible()
          await shot(page, s('58-cron'))
          await page.getByTestId('cron-jobs').getByRole('row').filter({ hasText: 'cleanup' }).click()
          await expect(page.getByTestId('cron-run-detail')).toContainText('DATABASE_URL=***')
          await page.getByTestId('cron-run-item').nth(2).click()
          await expect(page.getByTestId('cron-run-detail')).toContainText('ECONNREFUSED')
          await shot(page, s('59-cron-runs'), false)
          await page.keyboard.press('Escape')
          await page.getByRole('button', { name: lang === 'zh' ? '新建任务' : 'New job' }).click()
          await expect(page.getByTestId('cron-next-runs').getByRole('listitem')).toHaveCount(5)
          await shot(page, s('60-cron-new'), false)
          if (darkOnly) return
          await page.keyboard.press('Escape')
          // Capability data is scoped to production or the previews' shared scope.
          await page.getByRole('radiogroup', { name: lang === 'zh' ? '能力资源环境' : 'Capability resource scope' })
            .getByRole('radio', { name: lang === 'zh' ? '预览环境' : 'Preview', exact: true }).click()
          await expect(page.getByTestId('cron-jobs').getByText('smoke-test', { exact: true })).toBeVisible()
          await shot(page, s('61-cron-preview'))
          await page.goto(`${ORG}/projects/prj_shop/cron?cron=off`)
          await expect(page.getByTestId('cron-off-jobs')).toBeVisible()
          await shot(page, s('62-cron-off'))
        })
      }

      test('KV page', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/kv`)
        await expect(page.getByTestId('kv-keys').getByText('greeting', { exact: true })).toBeVisible()
        await shot(page, n('57-kv'))
        await page.getByTestId('kv-keys').getByRole('button', { name: '修改 config:feature-flags' }).click()
        await expect(page.getByRole('dialog').getByLabel('值')).toHaveValue(/checkout_v2/)
        await shot(page, n('58-kv-edit'), false)
      })

      test('queues', async ({ page }) => {
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/queues`)
        await expect(page.getByTestId('queue-list').getByText('webhooks-out')).toBeVisible()
        await shot(page, n('59-queues'))
        await page.getByTestId('queue-list').getByText('emails', { exact: true }).click()
        await expect(page.getByTestId('queue-deliveries').getByText('成功').first()).toBeVisible()
        await expect(page.getByTestId('queue-chart').locator('svg').first()).toBeVisible()
        await shot(page, n('60-queue-detail'))
        await page.getByRole('radio', { name: /死信/ }).click()
        await expect(page.getByTestId('queue-dlq').getByRole('row')).toHaveCount(4)
        await page.getByTestId('queue-dlq').getByRole('checkbox', { name: /^选择 / }).first().check()
        await shot(page, n('61-queue-dlq'))
        if (darkOnly && vp === 'mobile') return
        await page.getByTestId('queue-dlq').getByRole('button', { name: /^查看 / }).first().click()
        await expect(page.getByTestId('message-body')).toContainText('template')
        await shot(page, n('62-queue-message'), false)
      })

      test('queue dialogs', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/queues`)
        await page.getByRole('button', { name: '新建队列' }).click()
        await page.getByRole('dialog').getByLabel('名称').fill('Bad Name')
        await page.getByRole('dialog').getByRole('button', { name: '创建' }).click()
        await expect(page.getByRole('dialog').getByText('只能用小写字母')).toBeVisible()
        await shot(page, n('63-queue-create'), false)
        await page.keyboard.press('Escape')
        await page.goto(`${ORG}/projects/prj_shop/queues?queue=emails`)
        await page.getByRole('button', { name: '发送测试消息' }).click()
        await expect(page.getByRole('dialog').getByLabel('内容')).toBeVisible()
        await shot(page, n('64-queue-send'), false)
      })

      test('alarms', async ({ page }) => {
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/queues?view=alarms`)
        await expect(page.getByTestId('alarm-pending').getByText('order:5521:expire')).toBeVisible()
        await shot(page, n('65-alarms'))
        if (darkOnly) return
        await page.getByRole('radio', { name: /失败/ }).click()
        await expect(page.getByTestId('alarm-dead').getByText('order:5400:expire')).toBeVisible()
        await shot(page, n('66-alarms-failed'))
        await page.getByTestId('alarm-target').getByRole('button', { name: '修改' }).click()
        await expect(page.getByRole('dialog').getByLabel('路径')).toHaveValue('/alarms')
        await shot(page, n('67-alarm-target'), false)
      })

      test('queues while the Valkey is created, and as a viewer', async ({ page }) => {
        test.skip(darkOnly)
        await prep(page, theme)
        await page.goto(`${ORG}/projects/prj_shop/queues?valkey=provisioning`)
        await expect(page.getByTestId('queue-list').getByText('emails', { exact: true })).toBeVisible()
        await shot(page, n('68-queues-provisioning'))
        await page.goto(`${ORG}/projects/prj_shop/queues?valkey=ok&role=viewer&queue=emails`)
        await expect(page.getByTestId('queue-deliveries').getByText('成功').first()).toBeVisible()
        await shot(page, n('69-queue-viewer'))
      })

      test('service settings: volume overlap', async ({ page }) => {
        test.skip(darkOnly && vp === 'mobile')
        await prep(page, theme)
        await page.goto(`${ORG}/services/svc_blog/settings?tab=resources`)
        const sw = page.getByRole('switch', { name: '允许两个副本同时挂载数据卷' })
        await expect(sw).not.toBeChecked()
        await expect(page.getByRole('switch', { name: '有状态服务' })).toHaveCount(0)
        await sw.click()
        await expect(page.getByText('确认应用能接受两份同时读写同一份数据')).toBeVisible()
        await shot(page, n('34-settings-volume-overlap'))
        await page.getByRole('tab', { name: '构建与部署' }).click()
        await expect(page.getByRole('radio', { name: /蓝绿/ })).toHaveAttribute('aria-checked', 'true')
        if (darkOnly) return
        await page.getByRole('button', { name: '保存', exact: true }).click()
        expect((await mockRequest(page, 'PATCH', /\/services\/svc_blog$/)).body).toMatchObject({
          volume_overlap: true,
          stateful: false,
          strategy: 'bluegreen',
        })
      })

      test('members and audit', async ({ page }) => {
        test.skip(darkOnly)
        await prep(page, theme)
        await page.goto(`${ORG}/members`)
        await expect(page.getByText('陈一帆')).toBeVisible()
        await shot(page, n('13-members'))
        await page.goto(`${ORG}/audit`)
        await expect(page.getByText('发起部署').first()).toBeVisible()
        await shot(page, n('14-audit'))
      })
    })
  }
}

test.describe('english', () => {
  test.use({ viewport: viewports.desktop })
  test('project page in English', async ({ page }) => {
    await prep(page, 'light', 'en')
    await page.goto(`${ORG}/services/svc_api`)
    await expect(page.getByText('Building').first()).toBeVisible()
    await shot(page, '15-deploy-live-en-desktop')
  })
  test('queues in English', async ({ page }) => {
    await prep(page, 'light', 'en')
    await page.goto(`${ORG}/projects/prj_shop/queues?queue=emails`)
    await expect(page.getByTestId('queue-deliveries').getByText('OK').first()).toBeVisible()
    await shot(page, '70-queue-detail-en-desktop')
    await page.goto(`${ORG}/projects/prj_shop/queues?view=alarms`)
    await expect(page.getByTestId('alarm-pending').getByText('order:5521:expire')).toBeVisible()
    await shot(page, '71-alarms-en-desktop')
  })
  test('queues in English on a phone', async ({ page }) => {
    await page.setViewportSize(viewports.mobile)
    await prep(page, 'dark', 'en')
    await page.goto(`${ORG}/projects/prj_shop/queues`)
    await expect(page.getByTestId('queue-list').getByText('webhooks-out')).toBeVisible()
    await shot(page, '72-queues-en-mobile-dark')
    await page.getByTestId('queue-list').getByText('emails', { exact: true }).click()
    await page.getByRole('button', { name: 'Send test message' }).click()
    await shot(page, '73-queue-send-en-mobile-dark', false)
  })
  test('login', async ({ page }) => {
    await prep(page, 'light')
    await page.goto('/login?mock=loggedout')
    await expect(page.getByRole('heading', { name: '登录 Berth' })).toBeVisible()
    await shot(page, '00-login-desktop')
  })
})
