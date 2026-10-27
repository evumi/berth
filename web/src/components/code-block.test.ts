import { describe, expect, it } from 'vitest'
import * as React from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { CodeBlock, CodeLines, InlineCode } from './code-block'
import { fencedLanguage } from '@/lib/highlight/types'

const code = `const a = "<b>"\nawait f(a)`

describe('CodeBlock', () => {
  it('renders the code as plain text until the engine has loaded', () => {
    const html = renderToStaticMarkup(React.createElement(CodeBlock, { code, language: 'javascript', label: 'JavaScript', testId: 'snippet' }))
    // Escaped, verbatim, newline kept; no token spans yet.
    expect(html).toContain('const a = &quot;&lt;b&gt;&quot;\nawait f(a)')
    expect(html).not.toContain('<span style')
    expect(html).toContain('data-testid="snippet"')
    expect(html).toContain('JavaScript')
    expect(html).toContain('data-code-block="javascript"')
  })

  it('plain text never asks for the engine, and a terminal block sets its own theme', () => {
    const html = renderToStaticMarkup(React.createElement(CodeBlock, { code: 'ls -la', tone: 'terminal', copy: false }))
    expect(html).toContain('data-theme="dark"')
    expect(html).toContain('ls -la')
  })

  it('joins highlighted lines with real newlines', () => {
    const html = renderToStaticMarkup(
      React.createElement(CodeLines, {
        code: 'a\nb',
        lines: [[{ text: 'a', color: 'var(--hl-key)' }], [{ text: 'b', italic: true }]],
      }),
    )
    expect(html).toBe('<span style="color:var(--hl-key)">a</span>\n<span style="font-style:italic">b</span>')
  })

  it('renders inline JSON as inert text and falls back safely for unknown fenced languages', () => {
    const html = renderToStaticMarkup(React.createElement(InlineCode, { code: '"<script>alert(1)</script>"', language: 'json' }))
    expect(html).toContain('&lt;script&gt;alert(1)&lt;/script&gt;')
    expect(html).not.toContain('<script>')
    expect(fencedLanguage('TS')).toBe('typescript')
    expect(fencedLanguage('sql')).toBe('sql')
    expect(fencedLanguage('dotenv')).toBe('bash')
    expect(fencedLanguage()).toBe('text')
    expect(fencedLanguage('unknown')).toBe('text')
    expect(fencedLanguage('constructor')).toBe('text')
  })
})
