import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'

// Sidebar collapse/expand motion (#97) against the mock backend.

const ORG = '/o/org_harbor'

test.beforeEach(async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.addInitScript(() => {
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth_lang', 'zh')
  })
})

// The route's pending skeleton is also an .app-shell (aria-busy); every query targets the real one.
const REAL = '.app-shell:not([aria-busy])'
const shell = (page: Page) => page.locator(REAL)
const realSidebar = (page: Page) => page.locator(`${REAL} aside.app-sidebar`)
const sidebarWidth = (page: Page) => realSidebar(page).evaluate((el) => el.getBoundingClientRect().width)
const seconds = (value: string) => Math.max(...value.split(',').map((v) => parseFloat(v) * (v.trim().endsWith('ms') ? 0.001 : 1)))

test('collapse animates the grid track, keeps icons in place and persists without animating on load', async ({ page }) => {
  await page.goto(`${ORG}/settings`)
  const sidebar = realSidebar(page)
  await expect(shell(page)).toHaveAttribute('data-sidebar-motion', '')
  const style = await shell(page).evaluate((el) => getComputedStyle(el))
  expect(style.transitionProperty).toContain('grid-template-columns')
  expect(seconds(style.transitionDuration)).toBeGreaterThanOrEqual(0.2)
  expect(seconds(style.transitionDuration)).toBeLessThanOrEqual(0.25)

  const iconX = () => sidebar.locator('.scope-link > svg:first-child').evaluateAll((els) => els.map((el) => Math.round(el.getBoundingClientRect().left)))
  const before = await iconX()
  await sidebar.getByRole('button', { name: zh.nav.collapseSidebar, exact: true }).click()
  await expect(shell(page)).toHaveClass(/sidebar-rail/)
  await expect.poll(() => sidebarWidth(page)).toBe(68)
  // Top-level icons never move; labels are hidden but stay in the layout (no reflow).
  expect((await iconX()).slice(0, 3)).toEqual(before.slice(0, 3))
  await expect(sidebar.getByRole('link', { name: zh.orgSettings.tabs.general, exact: true })).toHaveAttribute('title', zh.orgSettings.tabs.general)
  await expect(sidebar.locator('.scope-label').first()).toBeHidden()
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
  expect(overflow).toBeLessThanOrEqual(0)
  expect(await page.evaluate(() => localStorage.getItem('berth.sidebar.collapsed'))).toBe('true')

  // A persisted rail is restored at its final width: no frame passes through an expanded width.
  await page.reload()
  await sidebar.waitFor()
  // The boot script marks the root, so the prerendered skeleton is already a rail too.
  expect(await page.evaluate(() => document.documentElement.dataset.sidebar)).toBe('rail')
  const widths = await page.evaluate((real) => new Promise<number[]>((resolve) => {
    const out: number[] = []
    const tick = () => {
      out.push(document.querySelector(`${real} aside.app-sidebar`)?.getBoundingClientRect().width ?? 0)
      if (out.length < 60) requestAnimationFrame(tick)
      else resolve(out)
    }
    tick()
  }), REAL)
  expect(widths.filter((w) => w > 0).every((w) => w === 68), `widths after reload: ${widths}`).toBe(true)

  await sidebar.getByRole('button', { name: zh.nav.expandSidebar, exact: true }).click()
  await expect.poll(() => sidebarWidth(page)).toBe(232)
  await expect(sidebar.locator('.scope-label').first()).toBeVisible()
})

test('reduced motion turns the sidebar transitions off', async ({ page }) => {
  await page.emulateMedia({ reducedMotion: 'reduce' })
  await page.goto(ORG)
  await expect(shell(page)).toHaveAttribute('data-sidebar-motion', '')
  // The global reduced-motion rule clamps durations to 1ms; the sidebar also drops the properties.
  const read = () => page.evaluate((real) => [document.querySelector(real)!, document.querySelector(`${real} aside.app-sidebar .scope-label`)!]
    .map((el) => ({ property: getComputedStyle(el).transitionProperty, duration: getComputedStyle(el).transitionDuration })), REAL)
  for (const { property, duration } of await read()) {
    expect(property).toBe('none')
    expect(seconds(duration)).toBeLessThanOrEqual(0.001)
  }
  await realSidebar(page).getByRole('button', { name: zh.nav.collapseSidebar, exact: true }).click()
  // With no transition the rail width applies in the same frame.
  expect(await sidebarWidth(page)).toBe(68)
})

// The persisted-rail skeleton rule must not override the one-column phone layout.
test('a persisted rail shapes the loading skeleton on desktop only', async ({ page }) => {
  await page.goto(ORG)
  await expect(realSidebar(page)).toBeVisible()
  const columns = () => page.evaluate(() => {
    document.documentElement.dataset.sidebar = 'rail'
    const el = document.createElement('div')
    el.className = 'app-shell shell-skeleton'
    document.body.appendChild(el)
    const cols = getComputedStyle(el).gridTemplateColumns
    el.remove()
    return cols.trim().split(/\s+/)
  })
  expect((await columns())[0]).toBe('68px')
  await page.setViewportSize({ width: 390, height: 844 })
  expect(await columns()).toHaveLength(1)
})
