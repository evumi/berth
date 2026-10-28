import { createElement, Fragment } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { expect, it } from 'vitest'
import { NativeSelect } from './select'

it('renders one labeled Radix trigger and one native form bridge with the original values', () => {
  const html = renderToStaticMarkup(createElement(NativeSelect, {
    id: 'environment', name: 'environment', required: true, defaultValue: 'preview',
    'aria-label': 'Environment', style: { maxWidth: 240 },
  }, createElement('option', { value: '' }, 'Choose'), createElement('option', { value: 'preview' }, 'Preview')))
  expect(html.match(/<select\b/g)).toHaveLength(1)
  expect(html.match(/id="environment"/g)).toHaveLength(1)
  expect(html.match(/aria-label="Environment"/g)).toHaveLength(1)
  expect(html).toContain('name="environment"')
  expect(html).toContain('required=""')
  expect(html).toContain('aria-required="true"')
  expect(html).toContain('role="combobox"')
  expect(html).toContain('style="max-width:240px"')
  expect(html).toContain('<option value="preview" selected="">Preview</option>')
  expect(html).toContain('data-value="preview"')
})

it('uses the first enabled option by default, including nested groups and fragments', () => {
  const html = renderToStaticMarkup(createElement(NativeSelect, null,
    createElement('optgroup', { label: 'Unavailable', disabled: true }, createElement('option', { value: 'old' }, 'Old')),
    createElement(Fragment, null, createElement('option', { value: 0 }, 'Zero'))))
  expect(html).toContain('data-value="0"')
  expect(html).toContain('title="Zero"')
})

it('preserves native multi-select and option groups', () => {
  const html = renderToStaticMarkup(createElement(NativeSelect, { multiple: true, size: 4, defaultValue: ['one', 'two'] },
    createElement('optgroup', { label: 'Group' }, createElement('option', { value: 'one' }, 'One'), createElement('option', { value: 'two', disabled: true }, 'Two'))))
  expect(html).toContain('multiple=""')
  expect(html).toContain('size="4"')
  expect(html).toContain('<optgroup label="Group">')
  expect(html.match(/selected=""/g)).toHaveLength(2)
  expect(html).not.toContain('<button')
})
