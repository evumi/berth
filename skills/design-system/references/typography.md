# Typography

Purpose: font families, the complete type scale, and the rules for weight, numerals, casing, truncation and CJK text.

## Families

Pick a family by the text's role, not by the component it sits in. A card can contain Onest (title), Lato (description) and Geist Mono (ID).

| Role | Family | Use |
|---|---|---|
| Heading | Onest | Page, section, card, dialog, empty-state titles |
| Body | Onest | Controls, buttons, tabs, navigation, field labels, input values, menu items, chips |
| Description | Lato | Paragraphs, captions, helper and error text, tooltips, metadata, table text cells |
| Code | Geist Mono | IDs, hashes, branch names, commands, keys, logs, numeric table cells |

### Fallback stacks

Keep the order. The first family that has the glyph wins, so CJK falls through to system CJK fonts by design.

```css
--font-heading: "Onest Variable", "Onest", system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto,
  "Helvetica Neue", "PingFang SC", "Microsoft YaHei", "Source Han Sans SC", "Noto Sans CJK SC", sans-serif,
  "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji";
--font-body: var(--font-heading);
--font-description: "Lato", system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "Helvetica Neue",
  "PingFang SC", "Microsoft YaHei", "Source Han Sans SC", "Noto Sans CJK SC", sans-serif,
  "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji";
--font-code: "Geist Mono Variable", "Geist Mono", ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas,
  "Liberation Mono", "Courier New", monospace;
```

- For Japanese or Korean products, insert "Hiragino Sans", "Yu Gothic" or "Apple SD Gothic Neo", "Malgun Gothic" before the Chinese families.
- Emoji fonts sit last so stray user content renders. That is not permission to use emoji in UI.
- Load each family once at the root with `font-display: swap`. Load Lato at 400 and 700 only (it has no 500).

## Scale

All tracking is 0 unless stated. Size / line height in px.

| Style | Family | Size / line | Weight | Use |
|---|---|---|---|---|
| Display 1 | Onest | 56 / 64 | 400 | Marketing hero only |
| Display 2 | Onest | 48 / 56 | 400 | Marketing hero only |
| Display 3 | Onest | 36 / 44 | 400 | Marketing section, standalone status page headline |
| Head 2 | Onest | 24 / 32 | 500 | Page title |
| Head 3 | Onest | 20 / 28 | 500 | Section title, page title on mobile |
| Head 4 | Onest | 18 / 26 | 500 | Card title, dialog and drawer title |
| Head 5 | Onest | 16 / 24 | 500 | Small title, compact page bar, list group |
| Content | Lato | 16 / 28 | 400 | Long-form reading (docs, articles) |
| Body 16 | Onest | 16 / 24 | 400 / 500 | Large controls (48px buttons), dialog body |
| Body 14 | Onest | 14 / 20 | 400 / 500 | Default control, label, value, navigation |
| Body 12 | Onest | 12 / 16 | 400 / 500 | Chips, badges, counts, small buttons |
| Description 16 | Lato | 16 / 24 | 400 / 700 | Lead paragraph |
| Description 14 | Lato | 14 / 20 | 400 / 700 | Supporting text, table cells, alerts |
| Description 12 | Lato | 12 / 16 | 400 / 700 | Captions, timestamps, status labels |
| Code s | Geist Mono | 13 / 20 (14 / 20 in dense editors) | 400 / 500 | Inline IDs, branches, code blocks |
| Code xs | Geist Mono | 12 / 16 | 500 | Chips with IDs, emails in menus, keyboard hints |

Use size and line height as a pair. Responsive changes switch to another style; they never override only the line height.

## Weights

| Intent | Onest | Lato | Geist Mono |
|---|---|---|---|
| Regular text | 400 | 400 | 400 |
| Titles, buttons, tabs, emphasis | 500 | 700 (the design's "Medium") | 500 |
| Badge text | 600 | — | — |

- Headings are 500, not 600 or 700. Display is 400. Heavier weight to "make it pop" is slop.
- Selection does not change weight (a selected menu item stays 400); it changes color or fill.
- Hierarchy comes from color first (title vs description), then weight, then size.

## Numerals

- `font-variant-numeric: tabular-nums` on every number that updates or sits in a column: tables, counters, timers, prices, KPIs, durations.
- Numeric columns align right; headers of numeric columns align right too.
- Use Geist Mono only for technical numbers (IDs, hashes, ports, versions). Prices, counts and dates stay in their text role with tabular figures.
- Use a real minus `−` and thin spacing in ranges where typography matters ("10–20 ms").

## Casing

- Sentence case for everything: titles, buttons, tabs, labels, table headers, menu items.
- No all-caps labels with wide tracking (`text-transform: uppercase; letter-spacing: .1em`). The only allowed caps are acronyms (API, URL, ID) and a single environment marker if the product already has one.
- Product and proper nouns keep their own casing.

## Truncation and wrapping

| Content | Rule |
|---|---|
| Single-line labels in rows, nav, breadcrumbs | `overflow: hidden; text-overflow: ellipsis; white-space: nowrap;` with `min-width: 0` on the flex child; full text in a tooltip or title |
| IDs, URLs, emails, hashes | `overflow-wrap: anywhere` in details; middle-truncate in tables only if the tail matters |
| Paragraphs | Wrap; cap line length at 60–80 characters (about 640px at 14px) |
| Card descriptions | Clamp to 2 lines (`-webkit-line-clamp: 2`), never 1 |
| Headings | Wrap first, `text-wrap: balance` for centered titles; step down one style only if it still breaks badly |
| Buttons | Never truncate; shorten the label or let the button grow |

## CJK

- `line-break: strict` on body so closing punctuation never starts a line.
- Do not apply `word-break: break-all` globally; it breaks Latin words. Use `overflow-wrap: anywhere` for long tokens.
- No letter-spacing on CJK text; no italics (CJK fonts have none, the browser fakes an oblique).
- CJK glyphs render from the fallback font but keep the same role, size and line height. Check that 14/20 still has room; CJK at 12px needs 16px+ line height.
- Mixed CJK and Latin: do not insert manual spaces in translations; let the content decide.

## Don't

- Inter, Poppins or a random display font "because it looks modern".
- Gradient, outlined or glowing text.
- Display sizes (36px+) on product dashboards, or a 48px number on every KPI card.
- All-caps eyebrow labels above every title ("OVERVIEW", "INSIGHTS").
- Bold for whole paragraphs, or three weights inside one sentence.
- Center-aligned body paragraphs in product UI.
- Shrinking font size below 12px to fit content. Re-layout instead.
