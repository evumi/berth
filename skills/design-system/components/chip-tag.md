# Chip and tag

Small neutral pills that label an object (category, repo, language, ID) or filter a list.

## Anatomy

1. **Container**: pill, 1px border.
2. **Leading mark** (optional): 12px icon, or a 6px category dot.
3. **Label**: short noun, sentence case.
4. **Trailing part** (optional): plain count, chevron (filter menu) or a remove `x`.

## Variants and sizes

| Variant | Height | Padding x | Gap | Radius | Font | Icon | Background | Border | Text |
|---|---|---|---|---|---|---|---|---|---|
| Tag (category, repo, language) | 22px | 8px | 4px | pill | Body 12/16, 500 | 12px | `fill-weak` | `border-light` | `text-subtitle` |
| Tag on a filled area (inside a `fill-weak` panel) | 22px | 8px | 4px | pill | Body 12/16, 500 | 12px | `surface` | `border-light` | `text-subtitle` |
| Strong tag (current, selected neutral) | 22px | 8px | 4px | pill | Body 12/16, 500 | 12px | `fill-strong` | `border-light` | `text-title` |
| Fallback (inherited, default, not set here) | 22px | 8px | 4px | pill | Body 12/16, 500 | 12px | transparent | 1px dashed `border` | `text-description` |
| Mono (IDs, branches, versions, hashes) | 22px | 8px | 4px | pill | Code 12/16, 500 | 12px | `fill-weak` | `border-light` | `text-subtitle` |
| Removable | 22px | 8px left, 4px right | 2px label ↔ x | pill | Body 12/16, 500 | 12px `x` in a 16px button | `fill-weak` | `border-light` | `text-subtitle` |
| Filter chip | 32px | 12px | 6px | pill | Body 14/20, 400 | 16px | `surface` | `border` | `text-subtitle` |

- Category dot: 6px circle before the label, gap 6px, colored with a data color only if the category is a data series; otherwise `text-description`.
- Chips in a row: 4px gap for tags, 8px gap for filter chips; wrap to new lines with the same row gap.

## States

Tags are static by default. A tag that links or toggles (clickable tag):

| State | Tag | Filter chip (toggle) | Filter chip (menu, "Label: value") |
|---|---|---|---|
| Default | tokens above | `surface`, `border`, `text-subtitle` | Empty: shows the label, chevron `text-helper` |
| Hover | `fill` bg, `text-title` | `fill-weak` bg, `text-title` | `tertiary-hover` bg |
| Pressed | `fill-medium` bg | `tertiary-pressed` bg | `tertiary-pressed` bg |
| Selected | `fill-strong`, `text-title` | `primary` border, `fill-weak` bg, `text-title`, `aria-pressed="true"` | "Model: Fast" with a 1px divider (16px, `border`) between label and value, value `text-title`, trailing `x` clears |
| Open (menu) | — | — | `tertiary-hover` bg, chevron rotated 180° over 150ms |
| Focus-visible | Ring `0 0 0 2px var(--background), 0 0 0 4px var(--focus)` | same | same |
| Disabled | `text-disabled`, `fill-weak`, no hover | `text-disabled`, `border-light` | `text-disabled`, `border-light` |

Remove button: `text-description`, hover `text-title` and `fill` bg, radius 9999px. Transitions 100ms ease-out on color, background and border.

## Behavior

- **Overflow**: labels truncate with an ellipsis at a max width (160px for tags, 192px for a filter value) and expose the full text in `title` and the accessible name. IDs in mono chips truncate in the middle ("a1b2…9f0e") and offer copy.
- **Many tags**: show up to 3, then "+4" in `text-description` (plain text, not a pill) with a tooltip or popover listing the rest.
- **Removable**: only the `x` removes, not the chip body. In a multi-value input, Backspace in an empty text field removes the last chip. Removing moves focus to the next chip, or to the input.
- **Filter chips**: toggling applies immediately. A "Clear filters" text button appears once any filter is active. A counted filter shows "Errors 12" with the number in `text-description`.
- **Fallback chip**: use when a value is inherited or defaulted ("main · fallback"). It reads as "not set here" through the dashed border, not through color.

## Accessibility

- Static tags are plain text in a `<span>`; lists of tags use a `<ul>` when order or count matters.
- Toggle filter chips are `<button aria-pressed>`. Menu filter chips are buttons with `aria-haspopup` and `aria-expanded`; the clear `x` is a separate button with `aria-label="Clear model filter"`.
- Remove buttons have `aria-label="Remove English"`; icons are `aria-hidden="true"`.
- Clickable chips get a 24px minimum hit area (32px on touch) through padding or a pseudo-element.

## Do / Don't

**Do**
- Keep chips neutral; let the label carry the meaning.
- Use mono only for machine values (IDs, branches, versions).
- Use the dashed fallback for inherited or default values instead of graying out text.

**Don't**
- A different bright color per category or tag ("rainbow pills"); gradients or glow on chips.
- Status colors on chips that aren't statuses; use a status badge for state.
- Colored count pills; counts are plain numbers in `text-description`.
- Emoji as chip icons ("🔥 Popular"), ALL CAPS chip labels, or hype tags ("New ✨", "Pro").
- Brand `accent` for selected filters; selection uses `primary` border or `fill-strong`.
- Hover scale on chips.

## Example

```html
<span class="chip"><svg class="chip__icon" aria-hidden="true"><!-- lucide git-branch --></svg>web</span>
<span class="chip chip--fallback" title="Uses main because this branch has no changes">api · main</span>
<span class="chip chip--mono" title="sess_06dc69ca81f2">sess_06dc…81f2</span>
<span class="chip chip--remove">English<button type="button" class="chip__x" aria-label="Remove English">
  <svg aria-hidden="true" width="12" height="12"><!-- lucide x --></svg></button></span>
<button class="fchip" type="button" aria-pressed="true">Errors <span class="fchip__n">12</span></button>

<style>
.chip { display: inline-flex; align-items: center; gap: 4px; max-width: 160px; height: 22px; padding: 0 8px;
  border: 1px solid var(--border-light); border-radius: 9999px; background: var(--fill-weak);
  font: 500 12px/16px var(--font-body); color: var(--text-subtitle); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.chip__icon { width: 12px; height: 12px; flex: none; }
.chip--fallback { background: transparent; border: 1px dashed var(--border); color: var(--text-description); }
.chip--mono { font-family: var(--font-code); }
.chip--remove { gap: 2px; padding-right: 4px; }
.chip__x { display: grid; place-items: center; width: 16px; height: 16px; padding: 0; border: 0; border-radius: 9999px;
  background: none; color: var(--text-description); cursor: pointer; }
.chip__x:hover { background: var(--fill); color: var(--text-title); }
.fchip { display: inline-flex; align-items: center; gap: 6px; height: 32px; padding: 0 12px;
  border: 1px solid var(--border); border-radius: 9999px; background: var(--surface);
  font: 400 14px/20px var(--font-body); color: var(--text-subtitle); cursor: pointer;
  transition: background-color 100ms ease-out, color 100ms ease-out, border-color 100ms ease-out; }
.fchip:hover { background: var(--fill-weak); color: var(--text-title); }
.fchip[aria-pressed="true"] { border-color: var(--primary); background: var(--fill-weak); color: var(--text-title); }
.fchip__n { font: 500 12px/16px var(--font-body); color: var(--text-description); font-variant-numeric: tabular-nums; }
.chip__x:focus-visible, .fchip:focus-visible { outline: none; box-shadow: 0 0 0 2px var(--background), 0 0 0 4px var(--focus); }
</style>
```
