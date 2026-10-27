import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { expect, it } from 'vitest'
import { NativeSelect } from './select'

it('keeps one native label target with form and validation attributes', () => {
  const html = renderToStaticMarkup(createElement(NativeSelect, {
    id: 'environment', name: 'environment', required: true, defaultValue: 'preview',
    'aria-label': 'Environment', style: { maxWidth: 240 },
  }, createElement('option', { value: '' }, 'Choose'), createElement('option', { value: 'preview' }, 'Preview')))
  expect(html.match(/<select\b/g)).toHaveLength(1)
  expect(html.match(/id="environment"/g)).toHaveLength(1)
  expect(html.match(/aria-label="Environment"/g)).toHaveLength(1)
  expect(html).toContain('name="environment"')
  expect(html).toContain('required=""')
  expect(html).toContain('style="max-width:240px"')
  expect(html).toContain('<option value="preview" selected="">Preview</option>')
  expect(html).not.toContain('<button')
  expect(html).not.toContain('opacity-0')
})

it('preserves native multi-select and option groups', () => {
  const html = renderToStaticMarkup(createElement(NativeSelect, { multiple: true, size: 4, defaultValue: ['one', 'two'] },
    createElement('optgroup', { label: 'Group' }, createElement('option', { value: 'one' }, 'One'), createElement('option', { value: 'two', disabled: true }, 'Two'))))
  expect(html).toContain('multiple=""')
  expect(html).toContain('size="4"')
  expect(html).toContain('<optgroup label="Group">')
  expect(html.match(/selected=""/g)).toHaveLength(2)
  expect(html).not.toContain('<svg')
})
