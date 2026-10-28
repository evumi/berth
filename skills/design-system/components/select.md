# Select

Chooses one value (or several) from a list that is too long to show inline: a field value, a setting, a persistent filter.

## When to use

| Need | Use |
|---|---|
| 2–5 short options that should stay visible | Segmented control or radio group |
| 6–15 options, one value | Select |
| More than 15 options, or users know the name | Searchable select (search field at the top of the list) |
| Several values | Multi-select with checkmarks, or filter chips |
| Commands (Rename, Delete) | Dropdown menu, not a select |

## Anatomy

1. **Trigger**: same frame as an input; a truncating value slot, then a 16px Lucide `chevron-down` in `text-helper`.
2. **Listbox**: a popover anchored to the trigger, rendered in a portal.
3. **Option**: label, optional 12/16 description, optional 16px leading icon in a 20px slot, 16px `check` in a 20px slot on the right when selected.
4. **Group label** and **separator** (optional).
5. **Search field** (searchable only): 40px, borderless, 18px search icon, 1px `border-light` divider below.

## Sizes

Trigger (matches input sizes):

| Size | Height | Padding x | Gap | Radius | Font | Chevron |
|---|---|---|---|---|---|---|
| 32 | 32px | 12px | 8px | 8px | Body 14/20, 400 | 16px |
| 36 | 36px | 12px | 8px | 8px | Body 14/20, 400 | 16px |
| 40 (default) | 40px | 12px | 8px | 8px | Body 14/20, 400 | 16px |
| 48 | 48px | 16px | 8px | 8px | Body 16/24, 400 | 16px |

A borderless (ghost) trigger is allowed in toolbars and table headers: same geometry, pill radius, no border.

Listbox and options:

| Part | Value |
|---|---|
| Listbox | `surface-medium`, 1px `border-light`, popover shadow, radius 12px, padding 4px, max height 360px (or available viewport), min width = trigger width |
| Option row | 36px high, padding 0 8px, radius 8px, gap 8px, 2px between rows, Body 14/20, 400 (selected is not bold) |
| Option description | Description 12/16, `text-description`; row grows to fit, padding 8px vertical |
| Group label | Body 12/16, 500, `text-description`, padding 6px 8px 2px |
| Separator | 1px `border-light`, 8px horizontal inset, 2px vertical margin |

## States

Trigger:

| State | Border | Background | Value | Chevron |
|---|---|---|---|---|
| Default | `input-border` | `surface-medium` | `text-title`; placeholder `text-helper` | `text-helper`, pointing down |
| Hover | `input-border-hover` | `surface-medium` | unchanged | unchanged |
| Focus-visible | `focus` + ring `0 0 0 2px var(--background), 0 0 0 4px var(--focus)` | `surface-medium` | unchanged | unchanged |
| Open | `focus` (no ring) | `surface-medium` | unchanged | rotated 180°, 200ms ease-out |
| Invalid | `danger` in every state, including open | `surface-medium` | unchanged | unchanged |
| Disabled | `border-light` | `fill-weak` | `text-disabled` | `text-disabled` |
| Ghost trigger | none; hover, focus and open use `fill-weak` | transparent | `text-title` | `text-helper` |

Option:

| State | Background | Text / check |
|---|---|---|
| Unselected | transparent | `text-title`, check hidden |
| Hover or keyboard-active | `fill-weak` | `text-title` |
| Selected | `fill-weak` | `text-title`, check visible |
| Selected + hover / active | `fill` | `text-title`, check visible |
| Disabled | transparent | `text-disabled` |

Listbox enters with opacity 0→1 and translateY(-4px)→0 over 200ms ease-out; exits over 150ms ease-in.

## Behavior

- Click, Enter, Space, ArrowDown or ArrowUp opens. Arrow keys move, Home/End jump, typing a letter jumps to the next match (it doesn't filter). Enter or click commits and closes; Escape or outside click closes without change and returns focus to the trigger.
- On open, the selected option is scrolled into view and active; if there's no value, nothing is highlighted until the first arrow press.
- Multi-select stays open while toggling; the trigger shows the value if one is chosen, or "3 selected", never a row of truncated chips that overflow.
- Long values truncate with an ellipsis in the trigger and wrap in the list. The full value is in a `title` or in the open list.
- Searchable lists show a "No results for "xyz"" row in `text-description` and keep the search query when reopening within the same view.
- On phones (below 640px), long lists may open as a bottom sheet with the same options and semantics.
- Native `<select>` is acceptable for simple forms; style its frame with the trigger tokens and keep the OS list.

## Accessibility

- Trigger is a `button` with `aria-haspopup="listbox"` and `aria-expanded`, or `role="combobox"` for searchable versions; the list is `role="listbox"`, options `role="option"` with `aria-selected`.
- Multi-select lists set `aria-multiselectable="true"`.
- The trigger has a visible label; its accessible name includes the current value.
- Selection is shown by a checkmark, not only by the row fill.

## Do / Don't

**Do**
- Default to the most common value when one exists; otherwise show a placeholder like "Select a model".
- Sort options meaningfully (frequency, alphabetical, or size), and say so with group labels if needed.
- Keep option labels short; put details in the 12/16 description line.

**Don't**
- Colored or gradient option highlights, glowing borders on open, or large colored shadows on the list.
- Brand `accent` checkmarks or selected rows.
- Emoji or flags as decoration when a text label is enough.
- ALL CAPS group labels with wide letter spacing.
- Colored count pills in options ("Models (12)" in a pill); write the count as plain `text-description` text.
- A select for 2–3 options that would fit as a segmented control.
- Hover scale on options.

## Example

```html
<div class="field">
  <label class="field__label" id="lang-label">Language</label>
  <button class="select" type="button" aria-haspopup="listbox" aria-expanded="true"
          aria-labelledby="lang-label lang-value">
    <span class="select__value" id="lang-value">English</span>
    <svg class="select__chev" aria-hidden="true"><!-- lucide chevron-down --></svg>
  </button>
  <ul class="listbox" role="listbox" aria-labelledby="lang-label">
    <li class="option" role="option" aria-selected="true">English
      <svg class="option__check" aria-hidden="true"><!-- lucide check --></svg></li>
    <li class="option" role="option" aria-selected="false">Japanese</li>
  </ul>
</div>

<style>
.select { display: flex; align-items: center; gap: 8px; width: 100%; height: 40px; padding: 0 12px;
  border: 1px solid var(--input-border); border-radius: 8px; background: var(--surface-medium);
  font: 400 14px/20px var(--font-body); color: var(--text-title); cursor: pointer; transition: border-color 100ms ease-out; }
.select:hover { border-color: var(--input-border-hover); }
.select:focus-visible { outline: none; border-color: var(--focus); box-shadow: 0 0 0 2px var(--background), 0 0 0 4px var(--focus); }
.select[aria-expanded="true"] { border-color: var(--focus); }
.select__value { flex: 1; min-width: 0; text-align: left; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.select__chev { width: 16px; height: 16px; color: var(--text-helper); transition: transform 200ms ease-out; }
.select[aria-expanded="true"] .select__chev { transform: rotate(180deg); }
.listbox { display: flex; flex-direction: column; gap: 2px; margin: 4px 0 0; padding: 4px; list-style: none;
  max-height: 360px; overflow: auto; border: 1px solid var(--border-light); border-radius: 12px;
  background: var(--surface-medium); box-shadow: var(--shadow-popover); }
.option { display: flex; align-items: center; gap: 8px; height: 36px; padding: 0 8px; border-radius: 8px;
  font: 400 14px/20px var(--font-body); color: var(--text-title); cursor: pointer; }
.option:hover, .option[aria-selected="true"] { background: var(--fill-weak); }
.option[aria-selected="true"]:hover { background: var(--fill); }
.option__check { width: 16px; height: 16px; margin-left: auto; }
</style>
```
