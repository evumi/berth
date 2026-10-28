# Table and list

Shows many records of the same shape so users can scan, compare, sort and act on them.

Use a **table** when records have three or more comparable fields. Use a **list** (rows without column headers) when each record is one title plus metadata and actions, such as a history feed or file list.

## Anatomy

1. **Wrapper**: sits inside a card or section panel; owns horizontal scroll.
2. **Toolbar** (optional, outside the table): search, filters, bulk actions.
3. **Header row**: column labels, optional sort buttons, optional select-all checkbox.
4. **Body rows**: cells; first column is the record's name; last column holds row actions.
5. **Row actions**: 32px tertiary icon buttons, or one "More actions" button opening a dropdown menu.
6. **Footer** (optional): pagination or "Load more", result count.
7. **Group heading** (lists): date or category label above a run of rows.

## Variants and sizes

| Part | Height | Padding | Typography | Color | Other |
|---|---|---|---|---|---|
| Header row | 36px | 0 12px; first cell 16px left, last 16px right | Description 12/16, 700 (Lato) | `text-description` on `background` | Optional pill-shaped header background (9999px on outer cells) |
| Row, default | 48px | 8px 12px; outer cells 16px | Description 14/20, 400 | `text-title` primary cell, `text-description` secondary | 1px `border-light` bottom; none on last row |
| Row, two-line | 56px | 8px 12px | Title Body 14/20 500 + meta Description 12/16 | `text-title` / `text-description` | 2px gap between lines |
| Row, compact | 40px | 6px 12px | Description 14/20 | as default | Dense admin tables only |
| Numeric cell | row height | as row | Code 13/20 (Geist Mono), `tabular-nums` | `text-title` | Right-aligned, header right-aligned too |
| Percentage / delta | row height | as row | Code 12/16, 500 | `text-description`; `success-fg` / `danger-fg` only for meaningful change | Right-aligned |
| ID / hash cell | row height | as row | Code 12/16 or 13/20 | `text-title` | Truncate middle or end, full value in tooltip |
| Status cell | row height | as row | Status dot 6px + Description 12/16 | dot status color, label `text-body` | See status-badge.md |
| Row actions | 32px buttons | 4px gap | — | icons `text-subtitle` | Right-aligned, last column |
| List row | 48–64px | 12px 16px | Title Body 14/20 500, meta Description 12/16 | as above | 12px gap between leading media and text |
| Group heading | 32px | 0 16px | Body 12/16, 500 | `text-description` | Sentence case, no tracking |
| Pagination | 32px controls | 12px 16px | Body 14/20 | `text-description` for "1–20 of 312" | 4px between controls |

Hover radius: when the whole row is clickable, hovered rows may round their outer cells to 12px.

## States

| Part | Default | Hover | Focus-visible | Selected | Disabled / archived | Error |
|---|---|---|---|---|---|---|
| Row background | transparent | `fill-weak` (clickable rows only) | focus ring on the row link or first control | `fill` | transparent | transparent |
| Primary text | `text-title` | `text-title` | — | `text-title` | `text-description` | `text-title` |
| Secondary text | `text-description` | same | — | same | `text-helper` | `danger-fg` message in cell |
| Row border | `border-light` | same | — | same | same | same |
| Sort button | `text-description` | `text-title` | ring | active column `text-title` + 12px arrow | — | — |
| Row action icon | `text-subtitle` | `text-title` on `tertiary-hover` | ring | — | `text-disabled` | delete icon hover `danger-fg` on `danger-bg` |

Newly inserted rows may flash `fill-weak` for 200ms, then settle.

## Behavior

- **Alignment**: text left, numbers and dates-as-durations right, actions right. Units go in the header ("Duration (s)") or after the number in `text-description`.
- **Sorting**: header label is a button; one sorted column at a time; arrow icon shows direction; unsorted columns show no icon. Default sort is stated (newest first).
- **Selection**: 16px checkbox in a 40px first column. Select-all selects the current page and offers "Select all 312". A bulk-action bar replaces the toolbar while rows are selected and states the count ("3 selected").
- **Row click**: if the row opens a detail, use a stretched link on the name cell; row actions sit above it (`position: relative; z-index: 1`). Never make a row clickable and also put unrelated controls in it without that layering.
- **Pagination**: page sizes 20 / 50 / 100. Show "1–20 of 312", previous / next buttons, and page numbers on desktop. Infinite scroll only for feeds; keep a visible "Load more" fallback.
- **Header**: may be sticky (`top: 0; z-index: 10`) inside a scrolling body.
- **Overflow**: the wrapper scrolls horizontally (`overflow-x: auto; overscroll-behavior-x: contain`); the page never does. Give long tables a `min-width` and let the first column truncate.
- **Loading**: render 5 skeleton rows at the real row height with bars at 40–70% cell width; keep the header. Refreshes keep current rows and show a spinner in the toolbar.
- **Empty**: one row spanning all columns with the empty state (see empty-loading-error.md). Distinguish "no data yet" from "no results for these filters" (offer "Clear filters").
- **Responsive collapse**: below 1024px (or when columns stop fitting), hide the header and render each row as a 2-column grid: name spans the top row with status at top right; secondary fields stack with `data-label` prefixes (88px label column, Description 12/16 `text-description`); actions sit bottom right. Hide low-value columns (author, updated) first.

## Accessibility

- Use a real `<table>` with `<th scope="col">`. Sortable headers contain a `<button>` and the `th` carries `aria-sort="ascending|descending"`.
- Selection checkboxes have labels ("Select row: production-api"). Row action buttons name their row ("Delete production-api").
- A row that is a link exposes one link name; don't duplicate it with `onclick` on the `tr`.
- Announce result changes ("24 results") through a polite live region after filtering.
- Stacked mobile rows keep header text available via `data-label` pseudo-content plus `aria-label` on cells, or a visually hidden label.

## Do / Don't

- Do use tabular figures and right alignment for every numeric column.
- Do keep secondary metadata in `text-description` so the name column leads.
- Do write counts as plain numbers ("312 results"), not badges.
- Don't stripe rows with color, outline every cell, or wrap each row in its own card.
- Don't use colored count pills, rainbow status chips or emoji in cells.
- Don't use ALL CAPS header labels with wide tracking.
- Don't add sparklines or mini-charts to rows unless the user compares that trend across rows, with values readable.
- Don't put glass or gradient headers on tables.
- Don't hide the only route to an action behind hover; actions stay visible or reachable through the "More" menu by keyboard.

## Example

```html
<div class="tbl-wrap">
  <table class="tbl">
    <thead><tr>
      <th scope="col" aria-sort="descending"><button class="sort">Name</button></th>
      <th scope="col">Status</th>
      <th scope="col" class="num">Requests</th>
      <th scope="col"><span class="sr-only">Actions</span></th>
    </tr></thead>
    <tbody><tr>
      <td><a class="row-link" href="/keys/prod">production-api</a></td>
      <td><span class="status status--ok">Active</span></td>
      <td class="num">12,480</td>
      <td class="actions"><button class="icon-btn" aria-label="More actions for production-api">…</button></td>
    </tr></tbody>
  </table>
</div>

<style>
.tbl-wrap { overflow-x: auto; overscroll-behavior-x: contain; min-width: 0; }
.tbl { width: 100%; border-collapse: separate; border-spacing: 0;
  font: 400 14px/20px var(--font-description); color: var(--text-title); }
.tbl th { height: 36px; padding: 0 12px; text-align: left; background: var(--background);
  font: 700 12px/16px var(--font-description); color: var(--text-description); }
.tbl td { height: 48px; padding: 8px 12px; border-bottom: 1px solid var(--border-light); }
.tbl :is(th, td):first-child { padding-left: 16px; }
.tbl :is(th, td):last-child { padding-right: 16px; }
.tbl tr:last-child td { border-bottom: 0; }
.tbl tbody tr { position: relative; }
.tbl tbody tr:hover td { background: var(--fill-weak); }
.tbl tr[aria-selected="true"] td { background: var(--fill); }
.tbl .num { text-align: right; font: 400 13px/20px var(--font-code); font-variant-numeric: tabular-nums; }
.row-link::after { content: ""; position: absolute; inset: 0; }
.tbl .actions { text-align: right; position: relative; z-index: 1; }
</style>
```
