import { expect, test, type Page } from '@playwright/test'
import { selectOption } from './select'

async function mountControls(page: Page) {
  await page.goto('/o/org_harbor?mock=in')
  await expect(page.getByRole('heading', { name: /项目|Projects/, exact: true })).toBeVisible()
  await page.evaluate(async () => {
    const { default: React } = await import(/* @vite-ignore */ '/node_modules/.vite/deps/react.js' as string)
    const { default: { createRoot } } = await import(/* @vite-ignore */ '/node_modules/.vite/deps/react-dom_client.js' as string)
    const { NativeSelect, Input, Checkbox, Radio } = await import(/* @vite-ignore */ '/src/components/ui/input.tsx' as string)
    const host = document.createElement('div')
    host.id = 'form-control-probe'
    host.style.cssText = 'position:fixed;inset:0;z-index:40;padding:24px 16px;background:var(--bg);overflow:auto'
    document.body.append(host)
    const h = React.createElement
    function Probe() {
      const [value, setValue] = React.useState('')
      const [events, setEvents] = React.useState(0)
      const [result, setResult] = React.useState('')
      const choices = [h('option', { value: '', key: 'empty' }, 'Choose environment'),
        h('optgroup', { label: 'Environments', key: 'group' },
          h('option', { value: 'production' }, 'Production'), h('option', { value: 'disabled', disabled: true }, 'Unavailable'),
          h('option', { value: 'preview' }, 'Preview')),
        h('optgroup', { label: 'Archived', disabled: true, key: 'disabled-group' }, h('option', { value: 'archive' }, 'Archived environment'))]
      return h('form', { id: 'probe-form', style: { maxWidth: 400, display: 'grid', gap: 16 }, onSubmit: (event: Event) => {
        event.preventDefault(); setResult(JSON.stringify(Array.from(new FormData(event.target as HTMLFormElement).entries())))
      } }, h('h1', null, 'Form controls'),
      h('label', { htmlFor: 'controlled' }, 'Environment'),
      h(NativeSelect, { id: 'controlled', name: 'environment', value, required: true, onChange: (event: Event) => { setValue((event.target as HTMLSelectElement).value); setEvents((count: number) => count + 1) } }, choices),
      h('label', { htmlFor: 'uncontrolled' }, 'Default environment'),
      h(NativeSelect, { id: 'uncontrolled', name: 'defaultEnvironment', defaultValue: 'production' }, choices),
      h('label', { htmlFor: 'disabled-select' }, 'Disabled environment'),
      h(NativeSelect, { id: 'disabled-select', name: 'disabled', disabled: true, value: 'production' }, choices),
      h('label', { htmlFor: 'probe-name' }, 'Name'), h(Input, { id: 'probe-name', name: 'name', defaultValue: 'Example' }),
      h('label', { style: { display: 'flex', gap: 8 } }, h(Checkbox, { name: 'enabled', defaultChecked: true }), 'Enabled'),
      h('label', { style: { display: 'flex', gap: 8 } }, h(Checkbox, { ref: (node: HTMLInputElement | null) => { if (node) node.indeterminate = true } }), 'Partial selection'),
      h('fieldset', null, h('legend', null, 'Deploy mode'),
        h('label', { style: { display: 'flex', gap: 8 } }, h(Radio, { name: 'mode', value: 'automatic', defaultChecked: true }), 'Automatic'),
        h('label', { style: { display: 'flex', gap: 8 } }, h(Radio, { name: 'mode', value: 'manual' }), 'Manual')),
      h('button', { type: 'submit' }, 'Submit probe'), h('button', { type: 'reset' }, 'Reset probe'),
      h('output', { 'data-testid': 'probe-events' }, String(events)), h('output', { 'data-testid': 'probe-result' }, result))
    }
    createRoot(host).render(h(Probe))
  })
  await expect(page.locator('#controlled')).toBeVisible()
}

test('select keyboard navigation, empty options and native form integration', async ({ page }) => {
  await mountControls(page)
  const select = page.getByRole('combobox', { name: 'Environment', exact: true })
  await expect(select).toHaveAttribute('aria-required', 'true')
  await page.getByRole('button', { name: 'Submit probe' }).click()
  await expect(page.getByTestId('probe-result')).toBeEmpty()
  await expect(select).toBeFocused()
  await select.press('Enter')
  await expect(page.getByRole('group', { name: 'Environments', exact: true })).toBeVisible()
  await expect(page.getByRole('option', { name: 'Unavailable', exact: true })).toBeDisabled()
  await expect(page.getByRole('option', { name: 'Archived environment', exact: true })).toBeDisabled()
  await page.keyboard.press('End')
  await expect(page.getByRole('option', { name: 'Preview', exact: true })).toBeFocused()
  await page.keyboard.press('Enter')
  await expect(select).toHaveText('Preview')
  await expect(select).toBeFocused()
  await expect(page.getByTestId('probe-events')).toHaveText('1')
  await select.press('Space')
  await page.keyboard.press('Home')
  await page.keyboard.press('Escape')
  await expect(select).toHaveText('Preview')
  await select.press('p')
  await expect(select).toHaveText('Production')
  await selectOption(page.locator('#uncontrolled'), 'preview')
  await page.getByRole('button', { name: 'Submit probe' }).click()
  await expect(page.getByTestId('probe-result')).toHaveText('[["environment","production"],["defaultEnvironment","preview"],["name","Example"],["enabled","on"],["mode","automatic"]]')
  await page.getByRole('button', { name: 'Reset probe' }).click()
  await expect(page.locator('#uncontrolled')).toHaveText('Production')
  await expect(select).toHaveText('Production')
  await selectOption(select, '')
  await expect(select).toHaveText('Choose environment')
  await expect(page.locator('#disabled-select')).toBeDisabled()
})

for (const theme of ['light', 'dark']) for (const width of [390, 1440]) {
  test(`styled controls ${theme} ${width}`, async ({ page }, testInfo) => {
    await page.setViewportSize({ width, height: 900 })
    await page.addInitScript(theme => { localStorage.setItem('berth_theme', theme) }, theme)
    await mountControls(page)
    await expect(page.locator('#probe-name')).toHaveCSS('border-radius', '8px')
    await expect(page.locator('#controlled')).toHaveCSS('border-radius', '8px')
    const checkbox = page.getByRole('checkbox', { name: 'Enabled', exact: true })
    await checkbox.focus()
    await page.keyboard.press('Space')
    await expect(checkbox).not.toBeChecked()
    await checkbox.check()
    await expect(checkbox).toBeChecked()
    const mark = await checkbox.evaluate(node => ({ color: getComputedStyle(node, '::after').backgroundColor, expected: getComputedStyle(node).color, mask: getComputedStyle(node, '::after').maskImage }))
    expect(mark.color).toBe(mark.expected)
    expect(mark.mask).toContain('svg')
    await page.getByRole('radio', { name: 'Automatic' }).focus()
    await page.keyboard.press('ArrowRight')
    await expect(page.getByRole('radio', { name: 'Manual' })).toBeChecked()
    await page.locator('#controlled').click()
    await expect(page.getByRole('listbox')).toHaveCSS('border-radius', '12px')
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    await page.screenshot({ path: testInfo.outputPath(`form-controls-${theme}-${width}.png`), animations: 'disabled' })
  })
}
