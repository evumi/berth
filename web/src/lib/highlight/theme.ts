import type { Theme } from '@pierre/highlights'

/**
 * One highlighting theme for both colour schemes: a Highlights CSS palette whose colours are
 * `var(--hl-*)` references, defined in styles.css from the design tokens and redefined for dark
 * mode there. The editor and the diff view share it.
 */
export const BERTH_THEME_NAME = 'berth'

const c = (color: string, extra?: { font_style?: 'italic'; font_weight?: number }) => ({ color, ...extra })

export const berthTheme: Theme = {
  name: BERTH_THEME_NAME,
  appearance: 'light',
  cssVariables: { prefix: '--hl-' },
  style: {
    foreground: 'fg',
    background: 'bg',
    // Diff colours (Zed names), read by the diff view.
    created: 'added',
    deleted: 'removed',
    modified: 'modified',
    syntax: {
      comment: c('comment', { font_style: 'italic' }),
      'comment.doc': c('comment', { font_style: 'italic' }),
      string: c('string'),
      'string.escape': c('escape'),
      'string.special': c('string'),
      'string.regex': c('escape'),
      number: c('number'),
      boolean: c('constant'),
      constant: c('constant'),
      'constant.builtin': c('constant'),
      property: c('key'),
      'property.json_key': c('key'),
      attribute: c('key'),
      label: c('key'),
      keyword: c('keyword'),
      'keyword.control': c('keyword'),
      'keyword.operator': c('punct'),
      operator: c('punct'),
      punctuation: c('punct'),
      'punctuation.bracket': c('punct'),
      'punctuation.delimiter': c('punct'),
      'punctuation.special': c('keyword'),
      variable: c('variable'),
      'variable.special': c('variable'),
      'variable.parameter': c('fg'),
      function: c('function'),
      'function.method': c('function'),
      type: c('keyword'),
      tag: c('key'),
      'diff.plus': c('added'),
      'diff.minus': c('removed'),
    },
  },
}
