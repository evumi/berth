import { test, expect } from '@playwright/test'

for (const width of [360, 390, 768, 1024, 1440]) for (const theme of ['light', 'dark']) {
  test(`capability and function environment pills ${width} ${theme}`, async ({ page }, info) => {
    test.setTimeout(180_000)
    await page.setViewportSize({ width, height: 900 })
    await page.addInitScript(theme => { localStorage.setItem('berth_lang', 'zh'); localStorage.setItem('berth_theme', theme) }, theme)
    const errors: string[] = []
    page.on('pageerror', error => errors.push(error.message))
    for (const name of ['kv', 'queues', 'storage', 'd2', 'cron', 'functions']) {
      await page.goto(`/o/org_harbor/projects/prj_shop/${name}?worker=ready&cron=on&d2=ready`)
      if (name === 'd2') await page.getByRole('button', { name: '开启 D2', exact: true }).click()
      const tabs = page.getByRole('radiogroup', { name: '能力资源环境' })
      await expect(tabs).toBeVisible()
      await expect(tabs.getByRole('radio')).toHaveText(['生产环境', '预览环境'])
      await tabs.getByRole('radio', { name: '预览环境' }).click()
      await expect(tabs.getByRole('radio', { name: '预览环境' })).toHaveAttribute('aria-checked', 'true')
      await expect(page.getByText('Project or environment not found', { exact: true })).toHaveCount(0)
      await expect(page.locator('.skeleton')).toHaveCount(0)
      const scopeBox = await tabs.boundingBox()
      expect(scopeBox?.height).toBe(32)
      const adjacent = page.getByRole('button', { name: name === 'functions' ? '发布预览' : name === 'cron' ? '新建任务' : '重置预览数据', exact: true })
      if (await adjacent.isVisible()) {
        const box = await adjacent.boundingBox()
        expect(box?.height).toBe(scopeBox?.height)
        expect(Math.abs(box!.y - scopeBox!.y)).toBeLessThanOrEqual(1)
      }
      await page.evaluate(() => document.fonts.ready)
      await page.screenshot({ path: info.outputPath(`${name}-preview.png`), fullPage: true, animations: 'disabled' })
      await tabs.getByRole('radio', { name: '预览环境' }).press('Home')
      await expect(tabs.getByRole('radio', { name: '生产环境' })).toHaveAttribute('aria-checked', 'true')
      const overflow = await page.evaluate(() => ({ wide: document.documentElement.scrollWidth > innerWidth, elements: [...document.querySelectorAll('*')].filter(e => e.getBoundingClientRect().right > innerWidth + 1).slice(0,10).map(e => ({ tag: e.tagName, cls: e.className, width: e.getBoundingClientRect().width, overflow: getComputedStyle(e).overflowX, parent: e.parentElement?.className })) }))
      expect(overflow.wide, JSON.stringify({ name, ...overflow })).toBe(false)
    }
    expect(errors).toEqual([])
  })
}


test('manual reset requires project confirmation and preserves production', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.goto('/o/org_harbor/projects/prj_shop/kv')
  await expect(page.getByRole('radiogroup', { name: '能力资源环境' })).toBeVisible()
  await expect(page.getByRole('button', { name: '重置预览数据', exact: true })).toHaveCount(0)
  await page.evaluate(async () => {
    const apiModule = '/src/lib/api.ts'
    const { api } = await import(/* @vite-ignore */ apiModule)
    for (const env of ['env_shop_prod', 'preview']) {
      await api.kvPut('org_harbor', 'prj_shop', env, 'reset-check', { value: env, encoding: 'utf8', ttl_seconds: 0 })
    }
  })
  await page.getByRole('radio', { name: '预览环境', exact: true }).click()
  await expect(page.getByText('reset-check', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: '重置预览数据', exact: true }).click()
  const dialog = page.getByRole('dialog')
  const reset = dialog.getByRole('button', { name: '确认重置', exact: true })
  await expect(reset).toBeDisabled()
  await dialog.getByRole('textbox').fill('wrong')
  await expect(reset).toBeDisabled()
  await dialog.getByRole('button', { name: '取消', exact: true }).click()
  await expect(page.getByText('reset-check', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: '重置预览数据', exact: true }).click()
  await dialog.getByRole('textbox').fill('在线商城')
  await reset.click()
  await expect(dialog).toHaveCount(0)
  await expect(page.getByText('reset-check', { exact: true })).toHaveCount(0)
  await page.getByRole('radio', { name: '生产环境', exact: true }).click()
  await expect(page.getByText('reset-check', { exact: true })).toBeVisible()
  await expect(page.getByRole('button', { name: '重置预览数据', exact: true })).toHaveCount(0)
})


test('expired cloud-function preview stays selectable and requires explicit resume', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.goto('/o/org_harbor/projects/prj_shop/functions?worker=archived')
  await page.getByRole('radio', { name: '预览环境', exact: true }).click()
  await expect(page.getByRole('button', { name: '发布预览', exact: true })).toBeDisabled()
  const resume = page.getByRole('button', { name: '重新创建', exact: true })
  await expect(resume).toBeVisible()
  await resume.click()
  await expect(resume).toHaveCount(0)
  await expect(page.getByRole('button', { name: '发布预览', exact: true })).toBeEnabled()
})
