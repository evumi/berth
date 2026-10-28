import { test, expect, type Page } from '@playwright/test'

const projectURL = '/o/org_harbor/projects/prj_shop'
const functionsLink = (page: Page) => page.getByRole('link', { name: 'Functions', exact: true })

for (const theme of ['light', 'dark'] as const) {
  for (const mobile of [false, true]) {
    test(`worker navigation follows the service type (${theme}, ${mobile ? 'mobile' : 'desktop'})`, async ({ page }, testInfo) => {
      await page.setViewportSize(mobile ? { width: 390, height: 844 } : { width: 1440, height: 900 })
      await page.addInitScript((theme) => {
        localStorage.setItem('berth_theme', theme)
        localStorage.setItem('berth_lang', 'en')
      }, theme)

      // The ordinary project includes an image service named "worker" and enabled capabilities.
      await page.goto(projectURL)
      await expect(page.getByRole('heading', { name: '在线商城', exact: true })).toBeVisible()
      if (mobile) await page.getByRole('button', { name: 'Menu', exact: true }).click()
      await expect(functionsLink(page)).toHaveCount(0)
      await expect(page.getByRole('button', { name: 'Create Worker', exact: true })).toHaveCount(0)
      await page.screenshot({ path: testInfo.outputPath('ordinary-project.png'), fullPage: true, animations: 'disabled' })
      if (mobile) await page.keyboard.press('Escape')

      await page.keyboard.press('Control+k')
      const search = page.getByRole('combobox')
      await expect(search).toBeVisible()
      await search.fill('Functions')
      await expect(page.getByRole('option')).toHaveCount(0)
      await page.keyboard.press('Escape')

      // The project navigation never lists the Worker; its own service navigation does on the functions page.
      await page.goto(`${projectURL}?worker=ready`)
      await expect(page.getByRole('heading', { name: '在线商城', exact: true })).toBeVisible()
      if (mobile) await page.getByRole('button', { name: 'Menu', exact: true }).click()
      await expect(functionsLink(page)).toHaveCount(0)
      if (mobile) await page.keyboard.press('Escape')

      await page.goto(`${projectURL}/functions?worker=ready`)
      if (mobile) await page.getByRole('button', { name: 'Menu', exact: true }).click()
      await expect(functionsLink(page)).toBeVisible()
      await expect(functionsLink(page)).toHaveAttribute('href', `${projectURL}/functions`)
      await expect(functionsLink(page)).toHaveAttribute('aria-current', 'page')
      await page.screenshot({ path: testInfo.outputPath('worker-project.png'), fullPage: true, animations: 'disabled' })

      // Switching projects within the SPA must not keep the previous project's Worker link.
      if (mobile) {
        await page.getByRole('dialog').getByRole('link', { name: '技术博客', exact: true }).click()
        await page.getByRole('button', { name: 'Menu', exact: true }).click()
      } else {
        await page.locator('aside.app-sidebar').getByRole('button', { name: 'You are here', exact: true }).click()
        await page.getByRole('dialog', { name: 'You are here', exact: true }).getByRole('link', { name: '技术博客', exact: true }).click()
      }
      await expect(page).toHaveURL(/\/projects\/prj_blog$/)
      await expect(functionsLink(page)).toHaveCount(0)
    })
  }
}

test('a direct functions URL redirects ordinary projects without inviting initialization', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(`${projectURL}/functions`)
  await expect(page).toHaveURL(new RegExp(`${projectURL}$`))
  await expect(page.getByRole('heading', { name: '在线商城', exact: true })).toBeVisible()
  await expect(functionsLink(page)).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'Create Worker', exact: true })).toHaveCount(0)
  await expect(page.getByText('A workspace for your functions', { exact: true })).toHaveCount(0)
  const requests = await page.evaluate(() => (window as unknown as {
    __berthMock: { requests: { method: string; path: string }[] }
  }).__berthMock.requests)
  expect(requests.filter((request) => request.method === 'POST' && request.path.endsWith('/worker'))).toEqual([])
})

test('an image service named worker has no functions navigation', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/services/svc_worker')
  await expect(page.getByRole('heading', { name: 'worker', exact: true })).toBeVisible()
  await expect(functionsLink(page)).toHaveCount(0)
})
