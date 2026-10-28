# Form field

The wrapper that pairs a control with its label, help text and error message, and spaces fields into a form.

## Anatomy

1. **Label**: names the value. Optional trailing parts: "Optional" annotation, 14px info icon with a tooltip.
2. **Control**: input, textarea, select, switch, radio group, checkbox group. The field never restyles the control.
3. **Caption** (optional): help text, or the error message when invalid. Never both at once.
4. **Form**: a vertical list of fields, then a separate action row.

## Layout and sizes

| Part | Value |
|---|---|
| Label | Body 14/20, 400, `text-title`; small label Body 12/16 for dense filters |
| Optional annotation | Description 12/16, 400, `text-helper`, 4px after the label |
| Info icon | 14px Lucide `info`, `text-helper`, 4px after the label, 24×24px hit area |
| Label → control gap | 4px |
| Control → caption gap | 4px |
| Help text | Description 12/16, 400, `text-description` |
| Error text | Description 12/16, 400, `danger-fg`; optional 12px `circle-alert` icon with 4px gap |
| Gap between fields | 20px |
| Gap between field groups (sections) | 32px, with a Head 5 (16/24, 500) group title 8px above its first field |
| Form → action row | 24px; actions right aligned on desktop, full width and stacked below 640px |
| Max form width | 480px for single-column forms; side-by-side fields only for short related values (first/last name, min/max) with a 12px column gap |

### Horizontal layout

For settings pages wider than 768px: label column 200px (160px minimum), 24px column gap, control column fills the rest. The label is top aligned with a 10px top padding so its baseline matches a 40px control. Help and error text sit under the control, not under the label. Below 768px, collapse to the vertical layout.

## Required and optional

- Pick one convention per form. If most fields are required, mark the few optional ones with "Optional". If most are optional, mark required ones with a `*` in `text-description` after the label and add one line above the form: "Fields marked * are required."
- Never mark every field.
- The control still carries `required` or `aria-required="true"`.

## States

| State | Label | Control | Caption |
|---|---|---|---|
| Default | `text-title` | Control's default tokens | Help in `text-description`, or hidden |
| Focus | `text-title` (unchanged) | Control's focus ring | unchanged |
| Invalid | `text-title` (label never turns red) | `danger` border, `aria-invalid="true"` | Error replaces help, `danger-fg` |
| Disabled | `text-disabled` | Control's disabled tokens | `text-disabled` |
| Read-only | `text-title` | Control's read-only tokens | Help explains why, if it isn't obvious |

## Validation timing

1. **While typing the first time**: no errors. Don't flag an email as invalid after one character.
2. **On blur**, after the user changed the value: validate that field and show its error.
3. **Once an error is visible**: re-validate on every change, so the error disappears as soon as it's fixed.
4. **On submit**: validate everything, show all errors, move focus to the first invalid field, and keep entered values. For forms longer than one screen, also show an alert above the form that lists the errors as links.
5. **Server errors**: map them to fields when possible; otherwise show an alert above the action row. Never clear the form.
6. **Async checks** (name taken): run after 400ms of inactivity, show a 16px spinner in the trailing slot, and don't block typing.
7. The submit button stays enabled; disabling it hides why the form can't be sent. Disable only while submitting (loading state).

## Copy

- Labels are nouns: "Email", "Webhook URL", not "Enter your email".
- Help text explains format or consequence: "Used for invoices." "Between 8 and 64 characters."
- Error text says what's wrong and how to fix it: "Enter a URL that starts with https://", not "Invalid input" or "Oops!".

## Accessibility

- `<label for>` matches the control `id`; a group of radios or checkboxes uses `<fieldset>` with a `<legend>` styled as the label.
- Caption has an `id` referenced by the control's `aria-describedby`. When the error replaces help, update the reference.
- Error messages are announced: render them in a container with `aria-live="polite"`, or rely on focus moving to the field on submit.
- Color is never the only error signal: the message text is always present.

## Do / Don't

**Do**
- Keep labels above controls in narrow layouts and dialogs.
- Keep one control size per form.
- Group related fields with a title and whitespace, not a card per field.

**Don't**
- Red labels, red backgrounds behind invalid fields, shaking animations or glowing error borders.
- Green checkmarks and "Looks great!" on every valid field.
- ALL CAPS or letter-spaced labels; emoji in labels or errors ("⚠️ Required!").
- Placeholder text as the only label.
- Asterisks in brand `accent` or `danger` color.
- Wrapping each field in its own card or bordered box.

## Example

```html
<form class="form" novalidate>
  <div class="fields">
    <div class="field">
      <label class="field__label" for="name">Agent name</label>
      <span class="input"><input id="name" required aria-describedby="name-help"></span>
      <p class="field__help" id="name-help">Shown to callers in the transcript.</p>
    </div>
    <div class="field">
      <label class="field__label" for="hook">Webhook URL <span class="field__optional">Optional</span></label>
      <span class="input"><input id="hook" type="url" aria-invalid="true" aria-describedby="hook-err"></span>
      <p class="field__error" id="hook-err" aria-live="polite">Enter a URL that starts with https://</p>
    </div>
  </div>
  <div class="form__actions"><button class="btn" type="submit">Save</button></div>
</form>

<style>
.form { max-width: 480px; }
.fields { display: flex; flex-direction: column; gap: 20px; }
.field { display: flex; flex-direction: column; gap: 4px; min-width: 0; }
.field__label { font: 400 14px/20px var(--font-body); color: var(--text-title); }
.field__optional { margin-left: 4px; font: 400 12px/16px var(--font-description); color: var(--text-helper); }
.field__help, .field__error { margin: 0; font: 400 12px/16px var(--font-description); color: var(--text-description); }
.field__error { color: var(--danger-fg); }
.input:has([aria-invalid="true"]) { border-color: var(--danger); }
.form__actions { display: flex; justify-content: flex-end; gap: 8px; margin-top: 24px; }
@media (max-width: 639px) { .form__actions { flex-direction: column-reverse; } .form__actions .btn { width: 100%; } }
</style>
```

Input and button styles come from input.md and button.md.
