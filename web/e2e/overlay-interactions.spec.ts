import { expect, test } from '@playwright/test'
import { zh } from '../src/i18n/zh'

const ORG = '/o/org_harbor'

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('berth_lang', 'zh')
    localStorage.setItem('berth_theme', 'light')
  })
})

test('destructive confirmation starts on Cancel and restores its row action', async ({ page }) => {
  await page.goto(`${ORG}/nodes`)
  const opener = page.getByRole('button', { name: /^移除 / }).first()
  await opener.focus()
  await opener.press('Enter')
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByRole('button', { name: zh.common.cancel, exact: true })).toBeFocused()
  await page.keyboard.press('Enter')
  await expect(dialog).toHaveCount(0)
  await expect(opener).toBeFocused()
  const deletes = await page.evaluate(() => (window as any).__berthMock.requests.filter((r: any) => r.method === 'DELETE' && r.path.startsWith('/api/v1/nodes/')))
  expect(deletes).toHaveLength(0)
})

test('pending deletion ignores Escape, backdrop, Cancel and repeat activation', async ({ page }) => {
  await page.goto(`${ORG}/nodes`)
  await page.evaluate(async () => {
    const { api } = await import(/* @vite-ignore */ '/src/lib/api.ts' as string)
    const original = api.deleteNode
    let release!: () => void
    const held = new Promise<void>((resolve) => { release = resolve })
    Object.assign(window, { releaseDelete: release, deleteCalls: 0 })
    api.deleteNode = async (id: string) => {
      ;(window as any).deleteCalls++
      await held
      return original(id)
    }
  })
  await page.getByRole('button', { name: /^移除 / }).first().click()
  const dialog = page.getByRole('dialog')
  const confirm = dialog.getByRole('button', { name: zh.common.remove, exact: true })
  await confirm.click()
  await expect(confirm).toBeDisabled()
  await expect(dialog.getByRole('button', { name: zh.common.cancel })).toBeDisabled()
  await expect(dialog.getByRole('button', { name: 'Close', exact: true })).toBeDisabled()
  await page.keyboard.press('Escape')
  await page.mouse.click(4, 4)
  await page.keyboard.press('Enter')
  await expect(dialog).toBeVisible()
  expect(await page.evaluate(() => (window as any).deleteCalls)).toBe(1)
  await page.evaluate(() => (window as any).releaseDelete())
  await expect(dialog).toHaveCount(0)
})

test('menu-opened dialog returns to the persistent menu trigger on every opening', async ({ page }) => {
  await page.goto(ORG)
  const trigger = page.getByRole('button', { name: zh.nav.addNew, exact: true })
  for (let round = 0; round < 2; round++) {
    await trigger.focus()
    await trigger.press('Enter')
    await page.getByRole('menuitem', { name: zh.projects.new, exact: true }).press('Enter')
    await expect(page.getByRole('dialog')).toBeVisible()
    await expect.poll(() => page.getByRole('dialog').evaluate((element) => element.contains(document.activeElement))).toBe(true)
    await page.keyboard.press('Escape')
    await expect(page.getByRole('dialog')).toHaveCount(0)
    await expect(trigger).toBeFocused()
  }
})

test('a long switcher scrolls within a short viewport and keeps its last action reachable', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 500 })
  await page.goto(`${ORG}/projects/prj_shop`)
  await page.evaluate(async () => {
    const { projects } = await import(/* @vite-ignore */ '/src/mock/fixtures.ts' as string)
    for (let i = 0; i < 30; i++) projects.push({ ...projects[0], id: `prj_overlay_${i}`, name: `Overlay project ${i}` })
    window.dispatchEvent(new Event('focus'))
  })
  // A fresh scope fetch sees the added mock rows without resetting the in-page mock backend.
  await page.locator('aside.app-sidebar').getByRole('button', { name: zh.nav.scope, exact: true }).click()
  const popover = page.getByRole('dialog', { name: zh.nav.scope, exact: true })
  const lastProject = popover.getByRole('link', { name: 'Overlay project 29', exact: true })
  await expect(lastProject).toBeAttached()
  expect(await lastProject.evaluate((element) => element.parentElement!.scrollHeight > element.parentElement!.clientHeight)).toBe(true)
  const bounds = await popover.boundingBox()
  expect(bounds!.y).toBeGreaterThanOrEqual(12)
  expect(bounds!.y + bounds!.height).toBeLessThanOrEqual(488)
  const search = popover.getByRole('searchbox', { name: zh.projects.search })
  await search.fill('Overlay project 29')
  await expect(lastProject).toBeVisible()
  await expect(popover.getByRole('link', { name: 'Overlay project 28', exact: true })).toHaveCount(0)
  await search.fill('no matching project')
  await expect(popover.getByText(zh.projects.noMatch, { exact: true })).toBeVisible()
  await search.fill('')
  await lastProject.focus()
  await expect(lastProject).toBeInViewport({ ratio: 1 })
  const all = popover.getByRole('link', { name: zh.nav.allProjects, exact: true })
  await all.focus()
  await expect(all).toBeInViewport({ ratio: 1 })
  await all.click()
  await expect(page).toHaveURL(new RegExp(`${ORG}/?$`))
})

test('closing one dialog does not take focus from its replacement', async ({ page }) => {
  await page.goto(ORG)
  await expect(page.getByRole('button', { name: zh.nav.addNew, exact: true })).toBeVisible()
  await page.evaluate(async () => {
    const { default: React } = await import(/* @vite-ignore */ '/node_modules/.vite/deps/react.js' as string)
    const { default: { createRoot } } = await import(/* @vite-ignore */ '/node_modules/.vite/deps/react-dom_client.js' as string)
    const { Dialog, DialogContent } = await import(/* @vite-ignore */ '/src/components/ui/dialog.tsx' as string)
    const host = document.createElement('div')
    document.body.append(host)
    const h = React.createElement
    function OverlayProbe() {
      const [stage, setStage] = React.useState(0)
      return h(React.Fragment, null,
        h('button', { onClick: () => setStage(1) }, 'Open focus probe'),
        stage === 1 && h(Dialog, { open: true }, h(DialogContent, { title: 'First overlay' },
          h('button', { onClick: () => setStage(2) }, 'Replace overlay'))),
        stage === 2 && h(Dialog, { open: true }, h(DialogContent, { title: 'Replacement overlay' },
          h('input', { 'aria-label': 'Replacement input', autoFocus: true }))),
      )
    }
    createRoot(host).render(h(OverlayProbe))
  })
  await page.getByRole('button', { name: 'Open focus probe' }).click()
  await page.getByRole('button', { name: 'Replace overlay' }).click()
  const replacement = page.getByRole('dialog', { name: 'Replacement overlay' })
  await expect(replacement).toBeVisible()
  await expect(page.getByRole('dialog', { name: 'First overlay' })).toHaveCount(0)
  await expect.poll(() => replacement.evaluate((element) => element.contains(document.activeElement))).toBe(true)
  await page.keyboard.press('Tab')
  await expect.poll(() => replacement.evaluate((element) => element.contains(document.activeElement))).toBe(true)
})

test('an explicit close-focus handler remains authoritative', async ({ page }) => {
  await page.goto(`${ORG}/projects/prj_shop/storage`)
  const opener = page.getByRole('button', { name: zh.storage.upload, exact: true })
  await opener.click()
  await expect(page.getByRole('dialog')).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(opener).toBeFocused()
})


test('template form and preview retain inputs when the backdrop is clicked', async ({ page }) => {
  await page.goto(`${ORG}/projects/prj_shop/templates`)
  await page.getByRole('button', { name: /Vaultwarden/ }).click()
  const dialog = page.getByRole('dialog')
  const domain = dialog.getByLabel(/DOMAIN/)
  await domain.fill('https://keep.example.com')
  await page.mouse.click(4, 4)
  await expect(dialog).toBeVisible()
  await expect(domain).toHaveValue('https://keep.example.com')
  await dialog.getByRole('button', { name: zh.templates.preview, exact: true }).click()
  await expect(dialog.getByRole('button', { name: zh.templates.create, exact: true })).toBeVisible()
  await page.mouse.click(4, 4)
  await expect(dialog).toBeVisible()
  await dialog.getByRole('button', { name: zh.common.back, exact: true }).click()
  await expect(domain).toHaveValue('https://keep.example.com')
  await dialog.getByRole('button', { name: 'Close', exact: true }).click()
  await expect(dialog).toHaveCount(0)
})


test('project dialog ignores backdrop and still closes explicitly', async ({ page }) => {
  await page.goto(ORG)
  await page.getByRole('button', { name: zh.nav.addNew, exact: true }).click()
  await page.getByRole('menuitem', { name: zh.projects.new, exact: true }).click()
  const dialog = page.getByRole('dialog')
  const field = dialog.getByRole('textbox').first()
  await field.fill('keep-project-input')
  await page.mouse.click(4, 4)
  await expect(dialog).toBeVisible()
  await expect(field).toHaveValue('keep-project-input')
  await dialog.getByRole('button', { name: zh.common.cancel, exact: true }).click()
  await expect(dialog).toHaveCount(0)
})

test('command dialog ignores backdrop and closes with Escape', async ({ page }) => {
  await page.goto(ORG)
  await expect(page.getByRole('button', { name: zh.nav.addNew, exact: true })).toBeVisible()
  await page.keyboard.press('ControlOrMeta+k')
  const dialog = page.getByRole('dialog', { name: zh.nav.commandMenu, exact: true })
  await expect(dialog).toBeVisible()
  await page.mouse.click(4, 4)
  await expect(dialog).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(dialog).toHaveCount(0)
})

test('mobile navigation dialog ignores backdrop and closes with its button', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto(ORG)
  await page.getByRole('button', { name: zh.nav.menu, exact: true }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog).toBeVisible()
  await page.mouse.click(4, 838)
  await expect(dialog).toBeVisible()
  await dialog.getByRole('button', { name: zh.common.close, exact: true }).click()
  await expect(dialog).toHaveCount(0)
})
