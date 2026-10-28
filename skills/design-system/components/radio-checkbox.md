# Radio group and checkbox

Radio: pick exactly one option from a short visible list. Checkbox: turn an option on or off, or pick any number from a list, applied on submit.

## Anatomy

1. **Control**: 16px. Radio is a circle with a 6px dot; checkbox is a 4px-radius square with a 12px Lucide `check` (or `minus` when indeterminate).
2. **Label**: to the right, Body 14/20, 400, `text-body`.
3. **Description** (optional): Description 12/16, `text-description`, under the label, aligned with the label's left edge.
4. **Group**: a `fieldset` with a legend styled as a form label (Body 14/20, 400, `text-title`), 8px above the first option.

Option card (variant): a whole bordered row is the hit area, with the control on the left, label and description in the middle.

## Variants and sizes

| Part | Value |
|---|---|
| Control size | 16 × 16px, 1px border |
| Radio dot | 6px circle |
| Checkbox radius / icon | 4px / 12px `check` or `minus`, stroke 2 |
| Control ↔ label gap | 8px |
| Row min height | 32px (label 20px + 6px vertical padding), control aligned to the first label line (2px top offset) |
| Vertical group gap | 8px between rows (4px when rows have no descriptions and the list is long) |
| Horizontal group gap | 24px; only for 2–3 short options |
| Option card | min height 44px, padding 12px, radius 12px, gap 8px between cards, 1px border |

## States

| State | Unchecked control | Checked control |
|---|---|---|
| Default | border `border`, bg `surface` | border and bg `primary`; dot / check `on-primary` |
| Hover | border `input-border-hover`, bg `fill-weak` | bg `primary-hover` |
| Pressed | border `focus`, bg `fill` | bg `primary-pressed` |
| Focus-visible | Ring `0 0 0 2px var(--background), 0 0 0 4px var(--focus)` on the control | same |
| Disabled | border `border-light`, bg `fill-weak`; label `text-disabled` | bg `primary-disabled`, border `border-light`; mark `on-primary`; label `text-disabled` |
| Indeterminate (checkbox) | — | Same as checked, with `minus` |
| Invalid (group) | border `danger` on each unchecked control; error text below the group in `danger-fg` | unchanged |

Option card states: rest border `border-light`, bg transparent; hover border `input-border-hover` (no fill); checked border `primary`; disabled checked border `primary-disabled`, label `text-disabled`. Border transitions 100ms ease-out.

Colors change over 100ms ease-out. The check mark appears without a draw-on animation.

## Behavior

**Radio group**
- Tab enters the group on the checked option (or the first one); arrow keys move and select at once; Tab leaves the group.
- Always have one option selected by default when a sensible default exists. A radio can't be unchecked by clicking it again.
- Use for 2–6 options. More than 6: use a select. Short peer values in a toolbar: use a segmented control.

**Checkbox**
- Space toggles. Each checkbox is its own tab stop.
- A single checkbox works as an opt-in ("Send me a copy"). A list of checkboxes lets users pick any subset.
- "Select all" is indeterminate when some but not all children are checked; clicking it checks all, clicking again clears all.
- Checkboxes apply on submit. For instant settings, use a switch.

**Both**
- The label (and the whole option card) is part of the hit area.
- Labels wrap; never truncate an option label. The control stays aligned to the first line.

## Accessibility

- Native `<input type="radio">` / `<input type="checkbox">` styled with `appearance: none`, or `role="radio"` / `role="checkbox"` with `aria-checked` (`"mixed"` for indeterminate).
- Group with `<fieldset>` + `<legend>`, or `role="radiogroup"` with `aria-labelledby`.
- Descriptions are linked with `aria-describedby`. Group errors are linked from the fieldset.
- Selection is visible through the dot or check, not only through the card border.

## Do / Don't

**Do**
- Order options logically (by frequency, size or natural order), not randomly.
- Write labels as parallel phrases of similar length.
- Use option cards when each choice needs a sentence of explanation or a price.

**Don't**
- Brand `accent` or green checked states, gradient fills, glowing focus.
- Custom shapes (hearts, stars), emoji as markers, or animated check drawing.
- Colored backgrounds on selected option cards; selection is a `primary` border plus the control.
- ALL CAPS legends; exclamation marks in labels.
- Round checkboxes (they read as radios) or square radios.
- Hover scale on option cards.

## Example

```html
<fieldset class="group">
  <legend class="group__legend">Voicemail behavior</legend>
  <label class="option">
    <input class="radio" type="radio" name="vm" value="hangup" checked>
    <span class="option__text">Hang up</span>
  </label>
  <label class="option">
    <input class="radio" type="radio" name="vm" value="message">
    <span class="option__text">Leave a message
      <span class="option__desc">Speaks the message, then hangs up.</span></span>
  </label>
</fieldset>
<label class="option"><input class="checkbox" type="checkbox"> <span class="option__text">Send me a copy</span></label>

<style>
.group { display: flex; flex-direction: column; gap: 8px; margin: 0; padding: 0; border: 0; }
.group__legend { margin-bottom: 8px; padding: 0; font: 400 14px/20px var(--font-body); color: var(--text-title); }
.option { display: flex; align-items: flex-start; gap: 8px; min-height: 32px; padding: 6px 0; cursor: pointer; }
.option__text { font: 400 14px/20px var(--font-body); color: var(--text-body); }
.option__desc { display: block; font: 400 12px/16px var(--font-description); color: var(--text-description); }
.radio, .checkbox { appearance: none; flex: none; width: 16px; height: 16px; margin: 2px 0 0;
  border: 1px solid var(--border); background: var(--surface); display: grid; place-content: center;
  transition: background-color 100ms ease-out, border-color 100ms ease-out; cursor: pointer; }
.radio { border-radius: 9999px; }
.checkbox { border-radius: 4px; }
.radio:hover, .checkbox:hover { border-color: var(--input-border-hover); background: var(--fill-weak); }
.radio:checked, .checkbox:checked { border-color: var(--primary); background: var(--primary); }
.radio:checked::after { content: ""; width: 6px; height: 6px; border-radius: 9999px; background: var(--on-primary); }
.checkbox:checked::after { content: ""; width: 12px; height: 12px; background: var(--on-primary);
  mask: url("data:image/svg+xml,<svg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 24 24' fill='none' stroke='black' stroke-width='2.5' stroke-linecap='round' stroke-linejoin='round'><path d='M20 6 9 17l-5-5'/></svg>") center / contain no-repeat; }
.radio:focus-visible, .checkbox:focus-visible { outline: none; box-shadow: 0 0 0 2px var(--background), 0 0 0 4px var(--focus); }
.radio:disabled, .checkbox:disabled { border-color: var(--border-light); background: var(--fill-weak); cursor: default; }
.radio:checked:disabled, .checkbox:checked:disabled { background: var(--primary-disabled); }
.option:has(:disabled) .option__text { color: var(--text-disabled); }
</style>
```
