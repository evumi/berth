# Segmented control

Picks one value from 2–5 short, visible peer options (a mode, period, view or sort order) and updates the content in place.

## When to use

| Need | Use |
|---|---|
| One value from 2–5 short options, always visible | Segmented control |
| Each option owns a separate panel of content with its own URL | Tabs |
| More than 5 options or long labels | Select |
| Options that need descriptions | Radio group or option cards |
| An on/off setting | Switch |

## Anatomy

1. **Shell**: pill track with `fill-weak` and a 1px inset `border-light`.
2. **Items**: equal-height pills inside the shell; text, icon plus text, or icon only.
3. **Selected indicator**: a raised pill behind the selected item, sliding between items.
4. **Count** (optional): a plain number after the label.

## Sizes

| Size | Shell height | Shell padding | Item gap | Item height | Item padding x | Radius | Font | Icon | Icon ↔ text |
|---|---|---|---|---|---|---|---|---|---|
| 32 | 32px | 2px | 2px | 28px | 8px | pill | Body 12/16, 500 | 14px | 4px |
| 36 | 36px | 2px | 2px | 32px | 12px | pill | Body 14/20, 500 | 14px | 6px |
| 40 (default) | 40px | 2px | 2px | 36px | 12px | pill | Body 14/20, 500 | 14px | 6px |
| 48 | 48px | 2px | 2px | 44px | 16px | pill | Body 16/24, 500 | 16px | 6px |

- Icon-only items are square (min width = item height) and need an accessible name.
- Count: Body 12/16, 500, `text-description`, tabular figures, 6px after the label.
- **Distribution**: content width by default. "Equal" stretches to the caller's width and gives each item `flex: 1`; use it in narrow panels, dialogs and on mobile.
- Match the height of neighboring controls (a 40px segmented control beside 40px buttons).

## States

| State | Item text / icon | Item background |
|---|---|---|
| Default | `text-description` | transparent |
| Hover | `text-title` | transparent |
| Pressed | `text-title` | transparent |
| Selected | `text-title` | Indicator: `surface-strong` with `shadow-default` |
| Focus-visible | unchanged | Ring `0 0 0 2px var(--background), 0 0 0 4px var(--focus)` on the item |
| Disabled item | `text-disabled`, no hover change | transparent |
| Selected + disabled | `text-disabled` | Indicator stays |

Shell: `fill-weak` background, `border-light` 1px inset ring, in every state.

Motion: text color 100ms ease-out. The indicator slides to the new item over 150ms ease-out when the user clicks; it moves instantly on keyboard selection, programmatic changes and initial render. Reduced motion: instant everywhere. No spring.

## Behavior

- It's a radio group: one value is always selected. Clicking the selected item does nothing.
- Tab focuses the selected item; Left/Right arrows move and select (wrapping at the ends); Home/End select first/last. Disabled items are skipped. RTL reverses arrow direction.
- The change applies immediately to the content it controls; no Apply button.
- Labels never wrap or truncate. If labels don't fit at a width, switch to "equal" distribution with shorter labels, or use a select below 360px.
- Keep the option order stable; don't reorder by selection.

## Accessibility

- `role="radiogroup"` with `aria-label` or `aria-labelledby` ("Time range"); items are `role="radio"` with `aria-checked`. Use buttons with `aria-pressed` only for a toolbar view toggle.
- Icon-only items have `aria-label`; icons are `aria-hidden="true"`.
- Selection is shown by the raised indicator and the text change, not by color alone.
- Selected `text-title` on `surface-strong` meets 4.5:1; default `text-description` on `fill-weak` must meet 4.5:1 too, so don't lighten it to `text-helper`.

## Do / Don't

**Do**
- Use short, parallel labels: "Day / Week / Month", "List / Grid".
- Put counts as plain numbers: "Open 12".
- Show the controlled content directly under or beside the control.

**Don't**
- `primary` or brand `accent` filled selected segments, gradient indicators, or colored glow.
- Colored count pills inside segments.
- ALL CAPS segment labels or emoji icons.
- Hover scale or bounce on the indicator.
- Using it as page navigation between unrelated screens; use tabs.
- More than 5 segments, or segments with two-line labels.

## Example

```html
<div class="seg" role="radiogroup" aria-label="Time range">
  <button class="seg__item" role="radio" aria-checked="false" type="button">Day</button>
  <button class="seg__item" role="radio" aria-checked="true" type="button">Week</button>
  <button class="seg__item" role="radio" aria-checked="false" type="button">Month <span class="seg__count">3</span></button>
</div>

<style>
.seg { display: inline-flex; align-items: center; gap: 2px; height: 40px; padding: 2px;
  border-radius: 9999px; background: var(--fill-weak); box-shadow: inset 0 0 0 1px var(--border-light); }
.seg__item { display: inline-flex; align-items: center; justify-content: center; gap: 6px;
  height: 36px; min-width: 36px; padding: 0 12px; border: 0; border-radius: 9999px; background: transparent;
  font: 500 14px/20px var(--font-body); color: var(--text-description); white-space: nowrap; cursor: pointer;
  transition: color 100ms ease-out, background-color 150ms ease-out; }
.seg__item:hover { color: var(--text-title); }
.seg__item[aria-checked="true"] { color: var(--text-title); background: var(--surface-strong); box-shadow: var(--shadow-default); }
.seg__item:focus-visible { outline: none; box-shadow: 0 0 0 2px var(--background), 0 0 0 4px var(--focus); }
.seg__item:disabled { color: var(--text-disabled); cursor: default; }
.seg__count { font: 500 12px/16px var(--font-body); color: var(--text-description); font-variant-numeric: tabular-nums; }
@media (prefers-reduced-motion: reduce) { .seg__item { transition: none; } }
</style>
```

This example uses a background swap instead of a sliding indicator; a sliding indicator is an absolutely positioned pill with the same tokens that moves with `transform`.
