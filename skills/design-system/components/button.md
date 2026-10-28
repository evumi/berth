# Button

Triggers an action in place: submit, save, create, open a dialog, delete.

## Anatomy

1. **Container**: pill, fixed height, 1px border that is transparent for every variant except outline, so switching variants never changes the size.
2. **Leading icon** (optional): Lucide, `currentColor`.
3. **Label**: one to three words, sentence case, a verb first ("Save changes", "Create agent").
4. **Trailing icon** (optional): chevron for a menu trigger, external-link for leaving the app. Never both a leading and a trailing icon.

Text-only buttons use the full horizontal padding. With a leading icon, the icon side uses the smaller padding and the label keeps a small inner padding, so text sits at the same optical inset as a text-only button.

## Variants

| Variant | Use | Default bg | Text / icon | Border |
|---|---|---|---|---|
| Primary | The one main action of a view | `primary` | `on-primary` | none |
| Secondary | Other actions with weight (Cancel in a dialog, Export) | `fill` | `text-title` | none |
| Tertiary | Low-emphasis actions in toolbars, rows, card headers | transparent | `text-subtitle` | none |
| Outline | A secondary action that needs an edge on a busy surface, option choices | transparent | `text-subtitle` | `border` |
| Danger | Delete, revoke, take offline, discard permanently | `danger` | `on-primary` | none |

Primary is near-black in light and near-white in dark. It is never the brand `accent`.

## Sizes

| Size | Height | Padding x (text only) | Padding x (icon side) | Icon–label gap | Radius | Font | Icon |
|---|---|---|---|---|---|---|---|
| 24 | 24px | 10px | 6px | 0 + 4px label padding | pill | Body 12/16, 500 | 12px |
| 32 (small) | 32px | 12px | 8px | 2px + 4px label padding | pill | Body 14/20, 500 | 16px |
| 40 (default) | 40px | 16px | 12px | 4px + 4px label padding | pill | Body 14/20, 500 | 18px |
| 48 (large) | 48px | 22px | 16px | 4px + 6px label padding | pill | Body 16/24, 500 | 20px |

- **Icon-only**: square (width = height), padding 0, same icon size as the row. 32px is the usual size in rows and headers; 40px in toolbars.
- **24** is for dense inline actions inside tables or chips only. **48** is for auth and landing pages, not product forms.
- **Full width on mobile**: below 640px, the actions of a form, dialog or bottom sheet stretch to 100% width and stack vertically with an 8px gap, primary on top. Keep the same height; don't switch sizes at breakpoints.

## States

| State | Primary | Secondary | Tertiary / outline | Danger |
|---|---|---|---|---|
| Default | `primary` bg, `on-primary` text | `fill` bg, `text-title` | transparent, `text-subtitle` (outline adds `border`) | `danger` bg, `on-primary` |
| Hover | `primary-hover` | `secondary-hover` | `tertiary-hover` bg, `text-title` | `danger-hover` |
| Pressed | `primary-pressed` | `secondary-pressed` | `tertiary-pressed` | `danger-pressed` |
| Focus-visible | Shared ring: `0 0 0 2px var(--background), 0 0 0 4px var(--focus)` | same | same | same |
| Disabled | `primary-disabled` bg, `on-primary` text | `fill-weak` bg, `text-disabled` | transparent, `text-disabled` (outline keeps `border-light`) | `primary-disabled` bg, `on-primary` text |
| Loading | Disabled visuals of the same variant, 16px spinner replaces the leading icon (or sits before the label), label stays | same | same | same |

Transitions: background, border and text color over 100ms ease-out. No transform on hover or press.

Selected (outline choices, pagination): outline gets a `primary` border and `fill-weak` bg; tertiary gets `fill-weak`. Pair with `aria-pressed` or `aria-current`.

## Behavior

- Enter and Space activate. A button inside a form is `type="button"` unless it submits.
- Loading keeps the button's width (measure it or keep the label), blocks repeat clicks and keyboard activation, and restores focus to the button when done.
- Labels never wrap. If a label doesn't fit, shorten the copy or let the caller go full width; never truncate a button label.
- Order in a footer: tertiary/secondary on the left, primary on the right (desktop). Destructive confirm replaces the primary; it never sits beside one.
- Touch: icon-only buttons smaller than 40px get a 40×40px hit area through padding or a pseudo-element.

## Accessibility

- Text buttons are named by their label. Icon-only buttons need `aria-label` ("Close", "More actions"); the icon gets `aria-hidden="true"`.
- Loading sets `aria-busy="true"` and `aria-disabled="true"`; announce completion through the page (toast, status text), not by changing the label to "Done!".
- Use `<a>` styled as a button for navigation, `<button>` for actions.
- Text contrast is at least 4.5:1 in every enabled state, both themes.

## Do / Don't

**Do**
- One primary per view; the rest secondary, tertiary or links.
- Use danger for destructive actions even if the mockup forgot to.
- Keep icon size from the size table; let the icon inherit text color.

**Don't**
- Gradient fills, glow, colored or large shadows, or "shine" overlays.
- Brand `accent` as the primary button color, or several colored buttons in a row.
- Hover scale, lift, bounce or pulse; pressed shrink effects.
- ALL CAPS or letter-spaced labels; emoji in labels ("🚀 Launch").
- Hype labels ("Get started now!", "Unlock Pro"). Say what happens.
- Danger styling for Cancel or Back.
- A spinner that replaces the whole label and collapses the width.

## Example

```html
<div class="actions">
  <button class="btn btn--secondary" type="button">Cancel</button>
  <button class="btn" type="submit" aria-busy="true" aria-disabled="true">
    <svg class="btn__icon spin" aria-hidden="true"><!-- lucide loader-circle --></svg>
    <span class="btn__label">Save changes</span>
  </button>
  <button class="btn btn--tertiary btn--icon" type="button" aria-label="More actions">
    <svg class="btn__icon" aria-hidden="true"><!-- lucide ellipsis --></svg>
  </button>
</div>
<style>
.btn { --h: 40px; display: inline-flex; align-items: center; justify-content: center; gap: 4px;
  height: var(--h); padding: 0 16px; border: 1px solid transparent; border-radius: 9999px;
  font: 500 14px/20px var(--font-body); white-space: nowrap; cursor: pointer;
  background: var(--primary); color: var(--on-primary);
  transition: background-color 100ms ease-out, color 100ms ease-out, border-color 100ms ease-out; }
.btn:hover { background: var(--primary-hover); }
.btn:active { background: var(--primary-pressed); }
.btn:focus-visible { outline: none; box-shadow: 0 0 0 2px var(--background), 0 0 0 4px var(--focus); }
.btn[disabled], .btn[aria-disabled="true"] { background: var(--primary-disabled); cursor: default; }
.btn:has(.btn__icon + .btn__label) { padding-left: 12px; }
.btn__label { padding: 0 4px; }
.btn__icon { width: 18px; height: 18px; flex: none; }
.btn--secondary { background: var(--fill); color: var(--text-title); }
.btn--secondary:hover { background: var(--secondary-hover); }
.btn--secondary:active { background: var(--secondary-pressed); }
.btn--tertiary { background: transparent; color: var(--text-subtitle); }
.btn--tertiary:hover { background: var(--tertiary-hover); color: var(--text-title); }
.btn--tertiary:active { background: var(--tertiary-pressed); }
.btn--danger { background: var(--danger); color: var(--on-primary); }
.btn--danger:hover { background: var(--danger-hover); }
.btn--icon { width: var(--h); padding: 0; }
.spin { animation: spin 1s linear infinite; }
@keyframes spin { to { transform: rotate(360deg); } }
.actions { display: flex; gap: 8px; justify-content: flex-end; }
@media (max-width: 639px) {
  .actions { flex-direction: column-reverse; }
  .actions .btn:not(.btn--icon) { width: 100%; }
}
@media (prefers-reduced-motion: reduce) { .spin { animation-duration: 2s; } }
</style>
```
