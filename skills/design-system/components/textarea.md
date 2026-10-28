# Textarea

A multi-line text field for prompts, descriptions, notes and message bodies.

## Anatomy

1. **Field**: the native `<textarea>`; paints its own border, background and radius. No wrapper is required.
2. **Value / placeholder**.
3. **Resize handle** (optional): vertical only.
4. **Footer row** (optional, outside the field): help or error text on the left, character count on the right, 4px below the field.

## Sizes

| Property | Value |
|---|---|
| Default height | 80px (about 3 lines) |
| Minimum height | 56px (2 lines) |
| Auto-grow maximum | 240px, then the field scrolls |
| Padding | 8px top/bottom, 12px left/right |
| Radius | 8px |
| Font | Body 14/20, 400 |
| Footer row | Description 12/16, 400; 4px above, 8px gap between help and count |

- Width fills the form column. Feature layouts may set a taller minimum (96–160px for long prompts); they never change padding, radius or font.
- Explicit `rows` overrides the default height. Auto-grow measures `scrollHeight` and clamps between the minimum and maximum.
- On touch devices, use 16px text if the platform zooms on focus below 16px.

## States

| State | Border | Background | Text |
|---|---|---|---|
| Default, empty | 1px `input-border` | `surface-medium` | placeholder `text-helper` |
| Default, filled | 1px `input-border` | `surface-medium` | value `text-body` |
| Hover | `input-border-hover` | `surface-medium` | unchanged |
| Focus | `focus`, plus ring `0 0 0 2px var(--background), 0 0 0 4px var(--focus)` | `surface-medium` | unchanged |
| Invalid (`aria-invalid="true"`) | `danger` at rest, hover and focus | `surface-medium` | unchanged; error text `danger-fg` |
| Over limit | `danger` | `surface-medium` | count turns `danger-fg` and shows "512 / 500" |
| Disabled | `border-light` | `fill-weak` | value and placeholder `text-disabled`, no whole-field opacity |
| Read-only | `border-light` | `fill-weak` | `text-body`, selectable |

Border transitions over 100ms ease-out. Entering or leaving focus never changes the field's size.

## Character count

- Show a count only when there is a limit. Format "128 / 500" in Description 12/16, `text-description`, tabular figures, right aligned.
- From 90% of the limit, keep the same color; only exceeding it turns the count and border to danger. Don't silently truncate pasted text; let it exceed and block submit with a message.
- Announce the remaining count politely (`aria-live="polite"`) only when crossing 90% and 100%, not on every keystroke.

## Behavior

- Enter inserts a new line. If Enter submits (chat composer), Shift+Enter inserts a new line, and the hint says so once; don't submit while an IME is composing.
- Scrolling happens inside the textarea; use a thin neutral scrollbar that matches the theme.
- Resize: `resize: vertical` for free-form fields, `resize: none` when auto-grow is on.
- Preserve whitespace and line breaks when the value is displayed elsewhere.
- Paste of rich text arrives as plain text.

## Accessibility

- Visible label connected with `for`/`id`. Help, error and count are linked through `aria-describedby`.
- `aria-invalid="true"` only after validation fails; the error message says how to fix it ("Description must be under 500 characters").
- Keep native keyboard behavior; don't trap Tab.
- Value text meets 4.5:1 on `surface-medium` in both themes.

## Do / Don't

**Do**
- Size the default height to the expected content: 3 lines for a description, 6–8 for a prompt.
- Put examples of good input in the help text, not in a long placeholder.
- Keep the count and error on one footer row.

**Don't**
- Gradient or glowing borders, or "AI sparkle" icons inside the field.
- Colored backgrounds to signal focus; focus uses the border and ring.
- Emoji or exclamation marks in placeholders ("✨ Describe your dream voice!").
- A count that is always red, or a colored pill around the count.
- Fixed-height fields that hide content without a scrollbar.
- ALL CAPS labels.

## Example

```html
<div class="field">
  <label class="field__label" for="desc">Description</label>
  <textarea class="textarea" id="desc" rows="3"
            aria-describedby="desc-help desc-count"
            placeholder="Warm, mid-pitch, speaks slowly"></textarea>
  <div class="field__footer">
    <span class="field__help" id="desc-help">Shown on the public profile.</span>
    <span class="field__count" id="desc-count">128 / 500</span>
  </div>
</div>

<style>
.field { display: flex; flex-direction: column; gap: 4px; }
.field__label { font: 400 14px/20px var(--font-body); color: var(--text-title); }
.textarea { display: block; width: 100%; min-height: 56px; height: 80px; padding: 8px 12px;
  border: 1px solid var(--input-border); border-radius: 8px; background: var(--surface-medium);
  font: 400 14px/20px var(--font-body); color: var(--text-body); resize: vertical;
  transition: border-color 100ms ease-out; }
.textarea::placeholder { color: var(--text-helper); }
.textarea:hover { border-color: var(--input-border-hover); }
.textarea:focus { outline: none; border-color: var(--focus);
  box-shadow: 0 0 0 2px var(--background), 0 0 0 4px var(--focus); }
.textarea[aria-invalid="true"] { border-color: var(--danger); }
.textarea:disabled { border-color: var(--border-light); background: var(--fill-weak); color: var(--text-disabled); }
.field__footer { display: flex; justify-content: space-between; gap: 8px;
  font: 400 12px/16px var(--font-description); color: var(--text-description); }
.field__count { font-variant-numeric: tabular-nums; margin-left: auto; }
</style>
```
