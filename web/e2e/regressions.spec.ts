import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'

// Regression checks against the mock backend (no screenshots): URL-kept deployment filters,
// settings saves that leave deployment settings alone, revealed secrets, project settings
// history, and a 360 px phone sweep.
const ORG = '/o/org_harbor'

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth_lang', 'zh')
  })
})

/** SPA navigation without a reload (the mock state lives in the page). */
async function spaGo(page: Page, url: string) {
  await page.evaluate((u) => {
    history.pushState({}, '', u)
    dispatchEvent(new PopStateEvent('popstate'))
  }, url)
}

type MockReq = { method: string; path: string; body: any }
const writes = (page: Page, method: string, path: RegExp) =>
  (page.evaluate('window.__berthMock.requests') as Promise<MockReq[]>).then((rs) => rs.filter((r) => r.method === method && path.test(r.path)))

const envFilter = (page: Page) => page.getByRole('combobox', { name: zh.deployments.filterEnvironment })
const statusFilter = (page: Page) => page.getByRole('combobox', { name: zh.deployments.filterStatus })

test.describe('deployments: filters live in the URL', () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test('"view all" from a preview keeps the preview filter', async ({ page }) => {
    await page.goto(`${ORG}/services/svc_web?env=env_shop_pr42`)
    await page.getByRole('link', { name: zh.deployments.viewAll }).click()
    await expect(page).toHaveURL(/deployments\?env=env_shop_pr42/)
    await expect(envFilter(page)).toHaveValue('env_shop_pr42')
  })

  test('a deep link sets both filters; the filters write the URL', async ({ page }) => {
    await page.goto(`${ORG}/services/svc_web/deployments?env=env_shop_prod&status=failed`)
    await expect(envFilter(page)).toHaveValue('env_shop_prod')
    await expect(statusFilter(page)).toHaveValue('failed')
    await expect(page.getByRole('link', { name: /查看详情: chore: 升级 Next.js/ }).first()).toBeAttached()
    await envFilter(page).selectOption('all')
    await expect(page).toHaveURL(/deployments\?status=failed$/)
    await statusFilter(page).selectOption('all')
    await expect(page).toHaveURL(/deployments$/)
  })

  test('filters survive opening a deployment and coming back (link and Back)', async ({ page }) => {
    await page.goto(`${ORG}/services/svc_web/deployments`)
    await statusFilter(page).selectOption('failed')
    await expect(page).toHaveURL(/status=failed/)
    await page.getByRole('link', { name: /查看详情: chore: 升级 Next.js/ }).first().click()
    await expect(page).toHaveURL(/deployments\/dep_/)
    await page.getByRole('link', { name: zh.deployments.allDeployments }).click()
    await expect(page).toHaveURL(/deployments\?status=failed$/)
    await expect(envFilter(page)).toHaveValue('all')
    await expect(statusFilter(page)).toHaveValue('failed')
    await page.getByRole('link', { name: /查看详情: chore: 升级 Next.js/ }).first().click()
    await expect(page).toHaveURL(/deployments\/dep_/)
    await page.goBack()
    await expect(statusFilter(page)).toHaveValue('failed')
  })

  test("the header's environment picker drives the filter and keeps the status", async ({ page }) => {
    await page.goto(`${ORG}/services/svc_web/deployments?status=live`)
    await page.getByRole('combobox', { name: zh.service.environment, exact: true }).selectOption('env_shop_pr42')
    await expect(page).toHaveURL(/env=env_shop_pr42/)
    await expect(page).toHaveURL(/status=live/)
    await expect(envFilter(page)).toHaveValue('env_shop_pr42')
    // Production by id: no ?env on this tab means every environment.
    await page.getByRole('combobox', { name: zh.service.environment, exact: true }).selectOption('env_shop_prod')
    await expect(envFilter(page)).toHaveValue('env_shop_prod')
  })
})

test('settings: a service with volumes that is not stateful keeps its replicas on an unrelated save', async ({ page }) => {
  await page.goto(`${ORG}`)
  // A service the API allows (readiness hint volumes_not_stateful): volumes, stateful false, no overlap.
  await page.evaluate(async () => {
    const m = await import(/* @vite-ignore */ '/src/mock/server.ts' as string)
    const r: Response = await m.mockFetch('/api/v1/orgs/org_harbor/services/svc_blog', {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json', 'X-Berth-CSRF': 'mock-csrf' },
      body: JSON.stringify({ stateful: false, replicas: 2, strategy: 'bluegreen' }),
    })
    if (!r.ok) throw new Error('patch ' + r.status)
  })
  await spaGo(page, `${ORG}/services/svc_blog/settings`)
  const replicas = page.getByLabel(zh.wizard.replicasLabel)
  // Shown as it is: not stateful, two replicas, blue-green.
  await expect(replicas).toBeEnabled()
  await expect(replicas).toHaveValue('2')
  await expect(page.getByRole('radio', { name: new RegExp(zh.wizard.strategies.bluegreen.name) })).toHaveAttribute('aria-checked', 'true')
  await page.getByLabel(zh.wizard.port, { exact: true }).fill('8080')
  await page.getByRole('button', { name: zh.common.save, exact: true }).first().click()
  await expect(page.getByText(zh.settings.saveOk)).toBeVisible()
  const sent = (await writes(page, 'PATCH', /\/services\/svc_blog$/)).at(-1)!.body
  expect(sent).not.toHaveProperty('stateful')
  expect(sent).not.toHaveProperty('replicas')
  expect(sent).not.toHaveProperty('strategy')
  expect(sent).not.toHaveProperty('volume_overlap')
  const after = await page.evaluate(async () => {
    const m = await import(/* @vite-ignore */ '/src/mock/server.ts' as string)
    const r: Response = await m.mockFetch('/api/v1/orgs/org_harbor/services/svc_blog', { method: 'GET' })
    return r.json()
  })
  expect({ port: after.port, replicas: after.replicas, strategy: after.strategy, stateful: after.stateful }).toEqual({
    port: 8080,
    replicas: 2,
    strategy: 'bluegreen',
    stateful: false,
  })
})

test('connection: a revealed password leaves the DOM on hide and on environment switch', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_pg/connection`)
  const field = page.getByTestId('db-password')
  await field.getByRole('button', { name: new RegExp(zh.dbConn.show) }).click()
  await expect(field.locator('[data-secret="shown"]')).toBeVisible()
  const pw = (await field.locator('[data-secret="shown"]').textContent())!
  expect(pw.length).toBeGreaterThan(8)
  await field.getByRole('button', { name: new RegExp(zh.dbConn.hide) }).click()
  expect(await page.content()).not.toContain(pw)
  await field.getByRole('button', { name: new RegExp(zh.dbConn.show) }).click()
  await expect(field.locator('[data-secret="shown"]')).toBeVisible()
  await page.getByRole('combobox', { name: zh.service.environment, exact: true }).selectOption('env_shop_pr42')
  await expect(page).toHaveURL(/env=env_shop_pr42/)
  expect(await page.content()).not.toContain(pw)
})

test('project settings: Back closes the dialog, the next Back leaves the page', async ({ page }) => {
  await page.goto(`${ORG}`)
  await page.goto(`${ORG}/projects/prj_shop`)
  await page.getByRole('button', { name: zh.project.settings }).click()
  await expect(page.getByRole('dialog')).toBeVisible()
  await expect(page).toHaveURL(/settings=/)
  // Closing pops the entry it pushed, so no duplicate entries pile up.
  await page.keyboard.press('Escape')
  await expect(page.getByRole('dialog')).toBeHidden()
  await expect(page).not.toHaveURL(/settings=/)
  await page.getByRole('button', { name: zh.project.settings }).click()
  await expect(page.getByRole('dialog')).toBeVisible()
  await page.goBack()
  await expect(page.getByRole('dialog')).toBeHidden()
  await expect(page).toHaveURL(/\/projects\/prj_shop$/)
  await page.goBack()
  await expect(page).toHaveURL(new RegExp(`${ORG}$`))
})

test('project settings: a deep link closes in place', async ({ page }) => {
  await page.goto(`${ORG}`)
  await page.goto(`${ORG}/projects/prj_shop?settings=1`)
  await expect(page.getByRole('dialog')).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(page.getByRole('dialog')).toBeHidden()
  await expect(page).toHaveURL(/\/projects\/prj_shop$/)
  await page.goBack()
  await expect(page).toHaveURL(new RegExp(`${ORG}$`))
})

const PHONE_PAGES = [
  '/services/svc_web/deployments',
  '/services/svc_web',
  '/services/svc_pg/connection',
  '/services/svc_blog/settings',
  '/nodes',
  '/projects/prj_shop',
  '/projects/prj_shop?env=env_shop_pr42',
  '/projects/prj_shop?settings=1',
  '/projects/prj_shop?env=env_shop_pr42&share=1',
]
test.describe('phone overflow sweep (360 px)', () => {
  test.use({ viewport: { width: 360, height: 780 } })
  for (const p of PHONE_PAGES) {
    test(`no sideways scroll: ${p}`, async ({ page }) => {
      await page.goto(`${ORG}${p}`)
      await page.waitForLoadState('networkidle')
      await page.waitForTimeout(500)
      const wide = await page.evaluate(() => {
        const vw = document.documentElement.clientWidth
        const out: string[] = []
        for (const el of Array.from(document.querySelectorAll('body *'))) {
          const r = (el as HTMLElement).getBoundingClientRect()
          if (r.width > 0 && r.right > vw + 1 && getComputedStyle(el).position !== 'fixed') {
            let p = el.parentElement
            let clipped = false
            while (p) {
              const o = getComputedStyle(p).overflowX
              if (o === 'auto' || o === 'scroll' || o === 'hidden' || o === 'clip') {
                clipped = true
                break
              }
              p = p.parentElement
            }
            if (!clipped) out.push(`${el.tagName}.${String((el as HTMLElement).className).slice(0, 60)} right=${Math.round(r.right)}`)
          }
        }
        return { scroll: document.documentElement.scrollWidth, vw, out: out.slice(0, 8) }
      })
      expect(wide.scroll, JSON.stringify(wide.out)).toBeLessThanOrEqual(wide.vw)
      expect(wide.out, 'elements poking out of the viewport').toEqual([])
    })
  }
})

test('viewer: no write actions on deployments, connection, share links', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_web/deployments?role=viewer`)
  await page.getByRole('button', { name: zh.deployments.more }).first().click()
  await expect(page.getByRole('menuitem', { name: zh.deployments.redeploy })).toHaveCount(0)
  await expect(page.getByRole('menuitem', { name: zh.deployments.rollback })).toHaveCount(0)
  await page.keyboard.press('Escape')
  await page.goto(`${ORG}/services/svc_pg/connection`)
  await expect(page.getByTestId('db-internal')).toBeVisible()
  await expect(page.getByTestId('db-password').getByRole('button', { name: new RegExp(zh.dbConn.show) })).toHaveCount(0)
  await expect(page.getByTestId('db-password').getByRole('button')).toHaveCount(0)
  await page.goto(`${ORG}/projects/prj_shop?env=env_shop_pr42&share=1`)
  await expect(page.getByRole('dialog')).toBeVisible()
  await expect(page.getByRole('button', { name: zh.protection.create })).toHaveCount(0)
})

test.describe('deployment log for every source', () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test('an image service overview shows its deployment log, and a failed one opens on the crash output', async ({ page }) => {
    await page.goto(`${ORG}/services/svc_blog`)
    const log = page.getByRole('radio', { name: zh.deployments.deployLog })
    await expect(log).toBeVisible()
    await expect(page.getByRole('radio', { name: zh.deployments.timeline })).toBeVisible()
    await log.click()
    await expect(page.getByText('Pulling nginx:1.27-alpine on node tokyo-1 (node_tokyo1)…')).toBeVisible()
    await expect(page.getByText(zh.deployments.noDeployLog)).toHaveCount(0)

    await page.goto(`${ORG}/services/svc_worker`)
    await expect(page.getByRole('radio', { name: zh.deployments.deployLog })).toHaveAttribute('aria-checked', 'true')
    await expect(page.getByText('Error: getaddrinfo ENOTFOUND redis')).toBeVisible()
  })

  test('a database deployment detail has its log, with search and download', async ({ page }) => {
    await page.goto(`${ORG}/services/svc_pg/deployments`)
    await page.getByRole('link', { name: /postgres:17.11-alpine/ }).first().click()
    await expect(page.getByText('database system is ready to accept connections')).toBeVisible()
    await page.getByRole('textbox', { name: zh.deployments.searchLog }).fill('postgres probe')
    await expect(page.getByText(zh.deployments.logMatches(1))).toBeVisible()
    const download = page.waitForEvent('download')
    await page.getByRole('button', { name: zh.deployments.downloadLog }).click()
    expect((await download).suggestedFilename()).toMatch(/^deployment-dep_.*\.log$/)
  })
})
