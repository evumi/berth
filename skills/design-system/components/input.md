# Input

A single-line text field for names, emails, URLs, numbers, search queries and passwords.

## Anatomy

1. **Frame**: the element that paints border, background and radius. It wraps the native input and any slots.
2. **Leading icon** (optional): search, link, mail. Decorative, `text-helper`.
3. **Value / placeholder**: the native `<input>`, transparent, no border of its own.
4. **Trailing slot** (optional): clear button, unit ("ms", "%"), show-password toggle, or a 24px inline action.
5. Label, help and error text live outside the frame; see form-field.md.

## Sizes

| Size | Height | Padding x | Gap (icon ↔ text) | Radius | Font | Leading icon |
|---|---|---|---|---|---|---|
| 32 (compact) | 32px | 12px | 8px | 8px | Body 14/20, 400 | 16px |
| 36 | 36px | 12px | 8px | 8px | Body 14/20, 400 | 16px |
| 40 (default) | 40px | 12px | 8px | 8px | Body 14/20, 400 | 18px |
| 48 (auth, landing) | 48px | 16px | 8px | 8px | Body 16/24, 400 | 20px |

- Use 40px in forms and dialogs, 32–36px in toolbars and table filters, 48px only on sign-in and marketing pages. Keep one size per form.
- A search field in a toolbar may use a pill radius (9999px) to match neighboring pill buttons; form fields keep 8px.
- Width is owned by the layout: full width in a form column, or a fixed width (240–320px) for toolbar search.
- Inputs use 16px text on touch devices if the platform zooms on focus below 16px; otherwise keep 14px.

## States

| State | Frame border | Background | Text | Extra |
|---|---|---|---|---|
| Default, empty | `input-border` | `surface-medium` | placeholder `text-helper` | — |
| Default, filled | `input-border` | `surface-medium` | value `text-title` | — |
| Hover | `input-border-hover` | `surface-medium` | unchanged | — |
| Focus (focus-within) | `focus` | `surface-medium` | unchanged | 2px ring in `focus` with a 2px gap: `0 0 0 2px var(--background), 0 0 0 4px var(--focus)` |
| Invalid (`aria-invalid="true"`) | `danger` at rest, hover and focus | `surface-medium` | unchanged | Ring stays `focus` color; error message below in `danger-fg` |
| Disabled | `border-light` | `fill-weak` | value, placeholder and icon `text-disabled` | No opacity on the whole field, no hover change |
| Read-only | `border-light` | `fill-weak` | `text-title` | Selectable and copyable; no focus ring change beyond the shared ring |

Focus takes precedence over hover. Border color transitions over 100ms ease-out. The invalid border never turns neutral on hover.

## Clear and inline actions

- A search field with a value (including whitespace) shows one trailing 24×24px clear button with a 16px Lucide `x`: `text-helper`, hover `fill-weak` bg and `text-title`, radius 9999px. Empty fields show nothing.
- Clear is `type="button"`, focuses the input after clearing, and resets only the query, not other filters. Hide the browser's native search cancel button so there is only one.
- Password fields: a 24px eye toggle with `aria-label="Show password"` / "Hide password" and `aria-pressed`.
- Units sit in the trailing slot in `text-description`, Body 14/20, and are not part of the value.

## Behavior

- Use the right `type` and `inputmode` (`email`, `url`, `tel`, `numeric`) and `autocomplete` values so mobile keyboards and autofill work.
- Long values scroll horizontally inside the field; never truncate a value with an ellipsis while editing.
- Search fields filter as the user types with a 200–300ms debounce; Escape clears the query when the field has focus and a value, otherwise it bubbles.
- Respect IME composition: don't submit or filter on Enter while `isComposing` is true.
- Numbers: right-align only in table cells, use tabular figures, and don't use spin buttons for values with units like money.

## Accessibility

- Every input has a visible label connected with `for`/`id`. Placeholder is never the label.
- Connect help and error text with `aria-describedby`; set `aria-invalid="true"` only after validation fails.
- Leading icons are `aria-hidden="true"`. Clear and toggle buttons have their own `aria-label`.
- Required inputs carry `required` (or `aria-required`), not only an asterisk.
- Placeholder `text-helper` is hint text, so it may sit below 4.5:1; the value and label must meet it.

## Do / Don't

**Do**
- Keep placeholders as examples of format ("name@company.com"), not instructions.
- Keep the label visible while the user types.
- Show one trailing control at a time; combine clear and unit only if both are needed.

**Don't**
- Glowing or colored focus halos, gradient borders, or inner shadows.
- Brand `accent` focus color; focus uses the `focus` role.
- Floating labels that shrink into the border, or placeholder-only fields.
- Emoji in placeholders ("🔍 Search anything…") or chatty copy ("Type something magical").
- ALL CAPS labels above fields.
- Fading the whole field to 50% for disabled; use the disabled roles.
- Hover scale or lift on the field.

## Example

```html
<label class="field">
  <span class="field__label">Webhook URL</span>
  <span class="input">
    <svg class="input__icon" aria-hidden="true"><!-- lucide link --></svg>
    <input type="url" inputmode="url" autocomplete="url" placeholder="https://example.com/hook"
           aria-describedby="hook-help">
  </span>
  <span class="field__help" id="hook-help">We send a POST request when a call ends.</span>
</label>

<style>
.field { display: flex; flex-direction: column; gap: 4px; }
.field__label { font: 400 14px/20px var(--font-body); color: var(--text-title); }
.field__help { font: 400 12px/16px var(--font-description); color: var(--text-description); }
.input { display: flex; align-items: center; gap: 8px; height: 40px; padding: 0 12px; min-width: 0;
  border: 1px solid var(--input-border); border-radius: 8px; background: var(--surface-medium);
  transition: border-color 100ms ease-out; }
.input:hover { border-color: var(--input-border-hover); }
.input:focus-within { border-color: var(--focus); box-shadow: 0 0 0 2px var(--background), 0 0 0 4px var(--focus); }
.input:has(input[aria-invalid="true"]) { border-color: var(--danger); }
.input:has(input:disabled) { border-color: var(--border-light); background: var(--fill-weak); }
.input__icon { width: 18px; height: 18px; flex: none; color: var(--text-helper); }
.input input { flex: 1; min-width: 0; height: 100%; padding: 0; border: 0; outline: none; background: transparent;
  font: 400 14px/20px var(--font-body); color: var(--text-title); }
.input input::placeholder { color: var(--text-helper); }
.input input:disabled, .input input:disabled::placeholder { color: var(--text-disabled); }
</style>
```
