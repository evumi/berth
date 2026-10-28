import { expect, type Locator } from '@playwright/test'

/** Exercise the visible popup; never change the hidden native form bridge directly. */
export async function selectOption(trigger: Locator, option: string | { label: string }) {
  await trigger.click()
  const list = trigger.page().getByRole('listbox')
  if (typeof option === 'string') {
    const choices = list.getByRole('option')
    await expect.poll(() => choices.evaluateAll(nodes => nodes.map(node => node.getAttribute('data-value'))), { message: `Select option ${option} exists` }).toContain(option)
    const values = await choices.evaluateAll(nodes => nodes.map(node => node.getAttribute('data-value')))
    await choices.nth(values.indexOf(option)).click()
  } else {
    await list.getByRole('option', { name: option.label, exact: true }).click()
  }
  await expect(list).toBeHidden()
}

export async function expectSelectValue(trigger: Locator, value: string) {
  await expect(trigger).toHaveAttribute('data-value', value)
}
