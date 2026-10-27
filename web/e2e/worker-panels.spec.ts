import { test, expect, type Locator, type Page } from '@playwright/test'

async function drag(page: Page, separator: Locator, dx: number, dy: number) {
  const box = (await separator.boundingBox())!
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2)
  await page.mouse.down()
  await page.mouse.move(box.x + box.width / 2 + dx, box.y + box.height / 2 + dy, { steps: 8 })
  await page.mouse.up()
}
async function atBound(separator: Locator, bound: 'min' | 'max') {
  await expect.poll(async () => Number(await separator.getAttribute('aria-valuenow')) - Number(await separator.getAttribute(`aria-value${bound}`))).toBe(0)
}

test('worker panels drag, persist and keep code separate on short screens', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 1000 })
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/projects/prj_shop/functions?worker=on')
  const editor = page.getByTestId('worker-code-editor')
  await expect(editor).toBeVisible()
  await expect(page.locator('.cm-line span[style*="var(--hl-keyword)"]').first()).toBeVisible()
  const content = await editor.textContent()
  const files = page.getByRole('separator', { name: 'Resize files panel' })
  const debug = page.getByRole('separator', { name: 'Resize debugger panel' })
  const activity = page.getByRole('separator', { name: 'Resize activity panel' })
  for (const [separator, sign, horizontal] of [[files, 1, false], [debug, -1, false], [activity, -1, true]] as const) {
    await drag(page, separator, horizontal ? 0 : 1500 * sign, horizontal ? 1500 * sign : 0)
    await atBound(separator, 'max')
    await drag(page, separator, horizontal ? 0 : -1500 * sign, horizontal ? -1500 * sign : 0)
    await atBound(separator, 'min')
    await separator.press(horizontal ? 'Shift+ArrowUp' : sign === 1 ? 'Shift+ArrowRight' : 'Shift+ArrowLeft')
    expect(Number(await separator.getAttribute('aria-valuenow'))).toBe(Number(await separator.getAttribute('aria-valuemin')) + 40)
    await separator.dblclick()
  }
  await files.press('End')
  const savedWidth = await files.getAttribute('aria-valuenow')
  await expect(editor).toHaveText(content!)
  expect(await page.evaluate(() => ({ select: document.body.style.userSelect, cursor: document.body.style.cursor }))).toEqual({ select: '', cursor: '' })
  await page.reload()
  await expect(files).toHaveAttribute('aria-valuenow', savedWidth!)
  await expect(editor).toHaveText(content!)
  await page.setViewportSize({ width: 1440, height: 450 })
  await page.getByRole('button', { name: 'Expand console', exact: true }).click()
  const codeBox = (await page.getByTestId('worker-editor-content').boundingBox())!
  const consoleBox = (await page.getByTestId('worker-console').boundingBox())!
  expect(codeBox.height).toBeGreaterThanOrEqual(160)
  expect(codeBox.y + codeBox.height).toBeLessThanOrEqual(consoleBox.y)
  await page.getByTestId('worker-console').scrollIntoViewIfNeeded()
  await expect(page.getByRole('tab', { name: 'Runtime logs', exact: true })).toBeVisible()
  await page.setViewportSize({ width: 700, height: 450 })
  await page.getByRole('button', { name: 'HTTP debugger', exact: true }).click()
  await expect(page.getByTestId('worker-debugger-pane')).toBeVisible()
  await page.getByRole('button', { name: 'Code', exact: true }).click()
  await expect(editor).toHaveText(content!)
})
