import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { describe, expect, it } from 'vitest'
import { getT } from '@/i18n'
import { Segmented, splitSegmentedAfter } from './common'

const EDGE_OPTIONS = [
  { value: 'today', label: '今天' },
  { value: '24h', label: '24 小时' },
  { value: '7d', label: '7 天' },
  { value: '30d', label: '30 天' },
  { value: '90d', label: '90 天' },
  { value: '180d', label: '180 天' },
  { value: '1y', label: '1 年' },
  { value: '3y', label: '3 年' },
] as const

describe('splitSegmentedAfter', () => {
  it('splits options after 90d while keeping 90d inline', () => {
    const { inline, overflow } = splitSegmentedAfter(EDGE_OPTIONS, '90d')
    expect(inline.map((o) => o.value)).toEqual(['today', '24h', '7d', '30d', '90d'])
    expect(overflow.map((o) => o.value)).toEqual(['180d', '1y', '3y'])
  })

  it('keeps all options inline when pivot is missing or already last', () => {
    const short = EDGE_OPTIONS.slice(0, 5)
    expect(splitSegmentedAfter(short, '90d')).toEqual({ inline: [...short], overflow: [] })
    expect(splitSegmentedAfter(short, '3y' as (typeof short)[number]['value'])).toEqual({
      inline: [...short],
      overflow: [],
    })
  })
})

describe('Segmented overflow dropdown', () => {
  it('renders plain radiogroup without overflow trigger when overflowAfter is not set', () => {
    const html = renderToStaticMarkup(
      createElement(Segmented, {
        size: 'sm',
        value: 'today',
        onChange: () => {},
        'aria-label': 'Range',
        options: [...EDGE_OPTIONS.slice(0, 3)],
      }),
    )
    expect(html).toContain('role="radiogroup"')
    expect(html).not.toContain('data-segmented-overflow')
    expect(html.match(/role="radio"/g)).toHaveLength(3)
  })

  it('shows inline options through 90d and an inactive More trigger when an inline option is active', () => {
    const html = renderToStaticMarkup(
      createElement(Segmented, {
        size: 'sm',
        value: 'today',
        onChange: () => {},
        overflowAfter: '90d',
        'aria-label': '时间范围',
        options: [...EDGE_OPTIONS],
      }),
    )
    expect(html.match(/role="radio"/g)).toHaveLength(5)
    expect(html).toContain('90 天')
    expect(html).not.toContain('180 天')
    expect(html).not.toContain('1 年')
    expect(html).not.toContain('3 年')
    expect(html).toContain('data-segmented-overflow=""')
    expect(html).toContain('data-active="false"')
    expect(html).toContain('<span>更多</span>')
  })

  it('replaces the More label with the selected overflow option and activates the trigger', () => {
    const html = renderToStaticMarkup(
      createElement(Segmented, {
        size: 'sm',
        value: '1y',
        onChange: () => {},
        overflowAfter: '90d',
        'aria-label': '时间范围',
        options: [...EDGE_OPTIONS],
      }),
    )
    expect(html.match(/role="radio"/g)).toHaveLength(5)
    expect(html).not.toContain('aria-checked="true"')
    expect(html).toContain('data-segmented-overflow=""')
    expect(html).toContain('data-active="true"')
    expect(html).toContain('<span>1 年</span>')
    expect(html).not.toContain('<span>更多</span>')
    expect(html).toContain('aria-label="更多: 1 年"')
    expect(html).toContain('bg-surface-strong')
  })

  it('supports custom overflowLabel and provides localized More labels across all locales', () => {
    const html = renderToStaticMarkup(
      createElement(Segmented, {
        size: 'sm',
        value: '90d',
        onChange: () => {},
        overflowAfter: '90d',
        overflowLabel: 'More',
        'aria-label': 'Range',
        options: [...EDGE_OPTIONS],
      }),
    )
    expect(html).toContain('<span>More</span>')
    expect(getT('zh').common.more).toBe('更多')
    expect(getT('en').common.more).toBe('More')
    expect(getT('ja').common.more).toBe('その他')
    expect(getT('es').common.more).toBe('Más')
  })
})
