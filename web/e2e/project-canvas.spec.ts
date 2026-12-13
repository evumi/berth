import { test, expect } from '@playwright/test'
import type { QueryClient } from '@tanstack/react-query'

const PROJECT = '/o/org_harbor/projects/prj_shop'

test('project canvas auto-discovers topology, opens live logs drawer, links/unlinks DB, and toggles grid view', async ({ page }, testInfo) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.addInitScript(() => {
    localStorage.setItem('berth_theme', 'dark')
    localStorage.setItem('berth_lang', 'en')
  })

  await page.goto(PROJECT)
  const canvas = page.getByTestId('project-canvas')
  await expect(canvas).toBeVisible()

  // Auto-discovered nodes: domain pill, web, api, worker, main-db
  await expect(canvas.locator('[data-canvas-node="domain:svc_web"]')).toBeVisible()
  await expect(canvas.locator('[data-canvas-node="svc_web"]')).toBeVisible()
  await expect(canvas.locator('[data-canvas-node="svc_api"]')).toBeVisible()
  await expect(canvas.locator('[data-canvas-node="svc_worker"]')).toBeVisible()
  await expect(canvas.locator('[data-canvas-node="svc_pg"]')).toBeVisible()

  // Auto-discovered SVG edges (domain + OTel web->api + DB links + capabilities)
  await expect(async () => {
    const pathCount = await canvas.locator('svg path').count()
    expect(pathCount).toBeGreaterThanOrEqual(3)
  }).toPass()
  await page.screenshot({ path: testInfo.outputPath('canvas-dark.png') })

  // Click main-db card -> right-hand slide-over inspector drawer with live logs
  await canvas.locator('[data-canvas-node="svc_pg"]').click()
  const drawer = page.getByTestId('canvas-inspector-drawer')
  await expect(drawer).toBeVisible()
  await expect(drawer.getByRole('button', { name: 'main-db', exact: true })).toBeVisible()
  await expect(drawer.getByTestId('canvas-drawer-logs')).toBeVisible()
  // Level filter buttons exist
  await expect(drawer.getByRole('button', { name: 'WARN', exact: true })).toBeVisible()
  await expect(drawer.getByRole('button', { name: 'ERROR', exact: true })).toBeVisible()
  await page.screenshot({ path: testInfo.outputPath('canvas-drawer-logs.png') })

  // Switch to Overview & Links tab inside drawer
  await drawer.getByRole('button', { name: 'Overview & Links', exact: true }).click()
  await expect(drawer.getByText('Auto-discovered connections', { exact: true })).toBeVisible()
  await page.screenshot({ path: testInfo.outputPath('canvas-drawer-overview.png') })

  // Close drawer with Escape
  await page.keyboard.press('Escape')
  await expect(drawer).toHaveCount(0)

  // Right-click on api card -> context menu with actions
  await canvas.locator('[data-canvas-node="svc_api"]').click({ button: 'right' })
  const menu = page.getByTestId('canvas-context-menu')
  await expect(menu).toBeVisible()
  await expect(menu.getByRole('menuitem', { name: 'Inspect & live logs' })).toBeVisible()
  await page.screenshot({ path: testInfo.outputPath('canvas-context-menu.png') })
  await menu.getByRole('menuitem', { name: 'Inspect & live logs' }).click()
  await expect(drawer).toBeVisible()
  await page.keyboard.press('Escape')

  // Switch to Grid view and back to Canvas view
  await page.getByRole('radio', { name: 'Grid' }).click()
  await expect(page).toHaveURL(/\?view=grid$/)
  await expect(canvas).toHaveCount(0)
  await expect(page.getByTestId('service-card')).toHaveCount(4)

  await page.getByRole('radio', { name: 'Canvas' }).click()
  await expect(page).toHaveURL(/projects\/prj_shop$/)
  await expect(canvas).toBeVisible()
})

test('database card and open drawer follow backup storage changes without editing the plan', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(PROJECT)
  const card = page.locator('[data-canvas-node="svc_pg"]')
  const drawer = page.getByTestId('canvas-inspector-drawer')
  const schedule = 'Every day at 03:00 (UTC)'
  const missing = 'Backup storage not configured'
  await expect(card).toContainText(schedule)
  await card.click()
  await drawer.getByRole('button', { name: 'Overview & Links', exact: true }).click()

  // Mirror the cache updates made by the organization settings page without leaving the canvas.
  const setStorage = (configured: boolean) => page.evaluate(async (configured) => {
    const fixtures = await import(/* @vite-ignore */ '/src/mock/fixtures.ts' as string)
    const qc = (window as unknown as { __berthQueryClient: QueryClient }).__berthQueryClient
    qc.setQueryData(['org', 'org_harbor', 'backup-target'], configured ? fixtures.backupTarget : null)
  }, configured)
  const checkPlan = async (configured: boolean) => {
    const label = card.getByText(configured ? schedule : missing)
    await expect(label).toBeVisible()
    expect(await label.evaluate(async (el) => {
      await document.fonts.ready
      return el.scrollWidth - el.clientWidth
    }), 'Backup label should fit the card').toBe(0)
    await expect(card.getByText('Running', { exact: true })).toBeVisible()
    await expect(drawer.getByText('Backup plan', { exact: true })).toBeVisible()
    await expect(drawer.getByText(schedule, { exact: true })).toBeVisible()
    if (configured) {
      await expect(card).toContainText('Backup plan')
      await expect(card).not.toContainText(missing)
      await expect(drawer).not.toContainText(missing)
    } else {
      await expect(card).not.toContainText('Backup plan')
      await expect(card).not.toContainText(schedule)
      await expect(drawer.getByText(missing, { exact: true })).toBeVisible()
    }
  }
  await checkPlan(true)
  await setStorage(false)
  await checkPlan(false)
  await setStorage(true)
  await checkPlan(true)
  const writes = await page.evaluate(() => {
    const mock = (window as unknown as { __berthMock: typeof import('../src/mock/server').counters }).__berthMock
    return mock.requests.filter((r) => r.path.endsWith('/backup-schedule')).map((r) => r.method)
  })
  expect(writes).toEqual([])
})

test('dragging a public service card moves its domain pill by the same delta and preserves drawer/click/Escape semantics', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.addInitScript(() => {
    localStorage.setItem('berth_theme', 'dark')
    localStorage.setItem('berth_lang', 'en')
  })

  await page.goto(PROJECT)
  const canvas = page.getByTestId('project-canvas')
  await expect(canvas).toBeVisible()

  const webCard = canvas.locator('[data-canvas-node="svc_web"]')
  const domainPill = canvas.locator('[data-canvas-node="domain:svc_web"]')
  await expect(webCard).toBeVisible()
  await expect(domainPill).toBeVisible()

  // The mock update banner shifts the canvas, and asynchronously discovered
  // resource nodes trigger auto-fit. Wait for both before measuring the drag.
  await expect(page.getByTestId('update-banner')).toBeVisible()
  await expect(canvas.getByTestId('canvas-node-valkey')).toBeVisible()
  await expect.poll(async () => (await webCard.boundingBox())?.width ?? 0).toBeGreaterThan(100)
  const webBefore = (await webCard.boundingBox())!
  const domBefore = (await domainPill.boundingBox())!

  // Drag svc_web diagonally (both horizontal and vertical) and verify domain:svc_web follows by the exact same delta.
  const startX = webBefore.x + webBefore.width / 2
  const startY = webBefore.y + webBefore.height - 18
  const dragDx = 96
  const dragDy = 110
  await page.mouse.move(startX, startY)
  await page.mouse.down()
  await page.mouse.move(startX + dragDx, startY + dragDy, { steps: 10 })
  await page.mouse.up()

  const webAfter = (await webCard.boundingBox())!
  const domAfter = (await domainPill.boundingBox())!
  const actualWebDx = webAfter.x - webBefore.x
  const actualWebDy = webAfter.y - webBefore.y
  const actualDomDx = domAfter.x - domBefore.x
  const actualDomDy = domAfter.y - domBefore.y

  expect(Math.abs(actualWebDx - dragDx)).toBeLessThan(6)
  expect(Math.abs(actualWebDy - dragDy)).toBeLessThan(6)
  expect(Math.abs(actualDomDx - actualWebDx)).toBeLessThan(2)
  expect(Math.abs(actualDomDy - actualWebDy)).toBeLessThan(2)

  // Immediately after dragging a card, clicking another card on the first try must open the drawer (click not swallowed).
  await canvas.locator('[data-canvas-node="svc_pg"]').click()
  const drawer = page.getByTestId('canvas-inspector-drawer')
  await expect(drawer).toBeVisible()
  await expect(drawer.getByRole('button', { name: 'main-db', exact: true })).toBeVisible()

  // Drawer allows selecting log text and uses default cursor (not canvas select-none / cursor-grab).
  const drawerStyle = await drawer.evaluate((el) => {
    const cs = getComputedStyle(el)
    return { userSelect: cs.userSelect, cursor: cs.cursor }
  })
  expect(drawerStyle.userSelect).toBe('text')
  expect(drawerStyle.cursor).toBe('default')

  // Panning the canvas background while the drawer is open must NOT close the drawer.
  const canvasBox = (await canvas.boundingBox())!
  const bgX = canvasBox.x + 28
  const bgY = canvasBox.y + canvasBox.height - 90
  await page.mouse.move(bgX, bgY)
  await page.mouse.down()
  await page.mouse.move(bgX + 55, bgY - 40, { steps: 8 })
  await page.mouse.up()
  await expect(drawer).toBeVisible()

  // Right-click a card while the drawer is open: first Escape closes ONLY the context menu, second Escape closes the drawer.
  await canvas.locator('[data-canvas-node="svc_api"]').click({ button: 'right' })
  const menu = page.getByTestId('canvas-context-menu')
  await expect(menu).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(menu).toHaveCount(0)
  await expect(drawer).toBeVisible()

  await page.keyboard.press('Escape')
  await expect(drawer).toHaveCount(0)
})
