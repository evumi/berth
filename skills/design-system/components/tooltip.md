# Tooltip

A short, non-interactive label or hint that appears on hover or keyboard focus of a trigger.

## Anatomy

1. **Trigger**: any focusable element; icon-only buttons are the main case.
2. **Shell**: small floating surface, no arrow, hugs content.
3. **Text**: one phrase or up to three short lines.
4. **Shortcut tag** (optional): a `<kbd>` pill after the text.

## Variants and sizes

| Size | Radius | Padding (h / v) | Typography | One-line height | Max width | Shortcut tag |
|---|---|---|---|---|---|---|
| Small (default) | 8px | 8px / 4px | Description 12/16, 400 | 24px | 320px | 16px high, 4px h-padding, Code 12/16, 4px gap |
| Medium | 12px | 12px / 8px | Description 14/20, 400 | 36px | 320px | 20px high, 8px h-padding, Code 14/20, 8px gap |

| Part | Token |
|---|---|
| Background | `surface-strong` |
| Border | 0.5px inset `border-light` |
| Text | `text-body`; emphasis `text-title` 700 |
| Shortcut tag | `fill` background, `text-description`, pill radius, no border |
| Shadow | `shadow-popover` |
| Offset from trigger | 4px (6px for 40px+ triggers) |

## States

Tooltips have no hover, pressed or disabled states of their own. They are either hidden, entering, visible or exiting.

| Trigger state | Tooltip |
|---|---|
| Pointer hover | Opens after 200ms delay |
| Keyboard focus | Opens immediately |
| Sibling hover within 300ms of another tooltip closing | Opens immediately, no entrance animation |
| Trigger disabled | No tooltip, unless the disabled control is wrapped to explain why; prefer visible helper text instead |
| Touch | Tap toggles a help tooltip; outside tap closes it. Plain labels for icon buttons are not shown on touch |

## Behavior

- **Dismissal**: pointer leaves trigger and tooltip, focus leaves, Escape, or the trigger is activated. Closing is immediate.
- **Placement**: top by default; flips to bottom, then sides, to stay 8px inside the viewport. Icon rails use right.
- **Motion**: enter 125–200ms ease-out with opacity 0→1 and scale 0.97→1 from the trigger side; no exit animation. Reduced motion removes the transform.
- **Wrapping**: text wraps within 320px; the shortcut tag never splits and moves to a new line if needed. CJK text uses strict line breaking.
- **Overflow tooltips**: a truncated value (ID, filename) may reveal its full text in a tooltip; the same full value must also be copyable or visible on the detail view.
- **Layer**: portal, z-index 80, above every other surface. `pointer-events: none` on the shell.
- Never put links, buttons or form controls inside a tooltip. Use a popover (portal surface with the menu shell tokens, 16px radius, 16px padding) for interactive help.

## Accessibility

- Trigger gets `aria-describedby` pointing to the tooltip (`role="tooltip"`) when the tooltip adds information. For icon-only buttons, the label belongs in `aria-label`; the tooltip repeats it visually.
- The tooltip supplements an accessible name; it is never the only way to learn what an essential control does.
- The shortcut tag uses `<kbd>`; the real binding is declared on the trigger with `aria-keyshortcuts`.
- The tooltip stays open while the pointer moves from trigger onto it (WCAG 1.4.13: dismissible, hoverable, persistent).

## Do / Don't

- Do keep it under about 80 characters, sentence case, no final period for fragments.
- Do group related icon buttons so moving between them doesn't restart the delay.
- Do use tooltips for icon-only buttons and truncated values.
- Don't put essential instructions, errors or prices only in a tooltip.
- Don't add arrows, gradients, glow, blur or a dark "glass" shell.
- Don't use emoji or ALL CAPS in tooltip text.
- Don't show tooltips on every labelled button; a visible label needs no tooltip.
- Don't put interactive content in a tooltip.

## Example

```html
<button class="icon-btn" aria-label="Copy link" aria-describedby="tip-copy">…</button>
<div id="tip-copy" role="tooltip" class="tip" popover="manual">Copy link <kbd>⌘C</kbd></div>

<style>
.tip { margin: 0; inset: auto; max-width: 320px; padding: 4px 8px; border: 0; border-radius: 8px;
  background: var(--surface-strong); color: var(--text-body);
  box-shadow: var(--shadow-popover), inset 0 0 0 0.5px var(--border-light);
  font: 400 12px/16px var(--font-description); pointer-events: none; }
.tip:popover-open { display: inline-flex; flex-wrap: wrap; align-items: center; gap: 4px;
  animation: tip-in 150ms ease-out; }
.tip kbd { display: inline-flex; align-items: center; height: 16px; padding: 0 4px; border-radius: 9999px;
  background: var(--fill); color: var(--text-description); font: 400 12px/16px var(--font-code); }
.tip--md { padding: 8px 12px; border-radius: 12px; font-size: 14px; line-height: 20px; }
@keyframes tip-in { from { opacity: 0; transform: scale(.97); } }
@media (prefers-reduced-motion: reduce) { .tip:popover-open { animation: none; } }
</style>
<!-- Show/hide with a small script on pointerenter (200ms delay), focus, pointerleave, blur and Escape. -->
```
