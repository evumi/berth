# Confirmation dialog

A small modal that asks the user to confirm or cancel one action, especially one that is destructive or hard to undo.

It reuses the modal shell (modal.md); this file covers only what differs.

## Anatomy

1. **Backdrop and shell**: as modal, small size.
2. **Title**: the question, naming the action and object.
3. **Body**: consequence in one or two sentences; optional typed-confirmation field.
4. **Footer**: Cancel (secondary) and the confirm button (primary or danger).
5. **Close button**: 32px, top right.

## Variants and sizes

| Variant | Width | Confirm button | Body | Extra |
|---|---|---|---|---|
| Standard | 480px | primary, 40px | Description 16/24, `text-body` | — |
| Destructive | 480px | danger (`danger` / `on-primary`), 40px | Description 16/24; second line Description 14/20 `text-description` for scope or recovery | Title names the object in Code style when it is an ID |
| Typed confirmation | 480px | danger, disabled until the typed value matches | as destructive + field | 40px input, label "Type **api-prod** to confirm", 12px above footer |
| With choice | 480px | primary | 16/24 copy + one checkbox ("Also delete 3 backups") | Checkbox defaults off |

Shared geometry from modal.md: 20px radius, `surface`, 0.5px inset `border`, `shadow-modal`; header 16px 16px 4px, 8px gap to close; title Head 4 18/26 500; body padding 4px 16px 16px (paragraph gap 8px); footer 16px padding with 0 top, 8px gap, right-aligned, buttons not stretched on desktop; on mobile buttons may wrap and fill width.

## States

| Part | Default | Hover | Pressed | Focus-visible | Disabled | Loading |
|---|---|---|---|---|---|---|
| Danger button | `danger`, text `on-primary` | `danger-hover` | `danger-pressed` | focus ring | `fill-weak` / `text-disabled` | width kept, 16px spinner, `aria-busy="true"`, Cancel disabled |
| Primary button | `primary` / `on-primary` | `primary-hover` | `primary-pressed` | ring | `fill-weak` / `text-disabled` | same as danger |
| Cancel | `fill` / `text-title` | `secondary-hover` | stronger fill | ring | `text-disabled` | disabled |
| Typed input | `input-border` | `border` darker | — | 2px `focus` ring | — | read-only |
| Typed input mismatch on submit attempt | `danger` border + `danger-fg` message | — | — | — | — | — |
| Error after confirm | Inline alert (error tone) above the footer; dialog stays open | — | — | — | — | — |

## Behavior

- **Focus on open**: Cancel for destructive dialogs, the typed field for typed confirmation, the confirm button for safe actions. Never the danger button.
- **Keyboard**: Enter activates the focused button; in the typed field Enter submits only when the value matches. Escape cancels unless the action is in progress.
- **Dismissal**: Escape, close button, Cancel and backdrop click all mean "cancel". During loading, all dismissal is blocked until the request settles.
- **Result**: on success the dialog closes, focus returns to a sensible place (the list, since the trigger row may be gone), and a toast confirms ("Project deleted"), with Undo when possible. On failure, show the error inside the dialog and keep the user's input.
- **When to use typed confirmation**: irreversible deletion of something with many dependents (a workspace, a production database). For ordinary deletes, a plain destructive dialog is enough; for reversible actions, skip the dialog and offer Undo in a toast.
- **Layer and motion**: as modal (z-index 50, 200ms ease-out enter, 150ms ease-in exit).
- Long titles wrap; object names that are IDs use `overflow-wrap: anywhere`.

## Accessibility

- `role="alertdialog"` with `aria-modal="true"`, `aria-labelledby` (title) and `aria-describedby` (consequence text).
- The typed-confirmation label includes the exact string; the comparison is case-sensitive and trims whitespace; state that in helper text if relevant.
- The danger button's accessible name repeats the action ("Delete project"), not "OK" or "Yes".
- Announce failures through the inline alert (`role="alert"`).

## Do / Don't

- Do ask a specific question: "Delete project api-prod?"
- Do state the consequence plainly: "Its 3 environments and all logs are removed. This can't be undone."
- Do label the confirm button with the verb and object: "Delete project", "Reset database".
- Don't use "Are you sure?" titles or "OK / Cancel" buttons.
- Don't use red backgrounds, warning-colored shells, glow, gradients or big emoji/warning illustrations; the red button is the only red.
- Don't use ALL CAPS ("WARNING") or exclamation marks.
- Don't place two primary-weight buttons side by side.
- Don't confirm reversible, low-risk actions; it trains users to click through.

## Example

```html
<dialog id="del" class="modal" role="alertdialog" aria-labelledby="del-t" aria-describedby="del-d">
  <form method="dialog" class="modal__inner">
    <header class="modal__head">
      <h2 id="del-t" class="modal__title">Delete project <code class="mono">api-prod</code>?</h2>
      <button class="icon-btn" value="cancel" aria-label="Close">…</button>
    </header>
    <div class="modal__body">
      <p id="del-d">Its 3 environments and all logs are removed. This can't be undone.</p>
      <label class="field">Type <b>api-prod</b> to confirm
        <input class="input" id="del-input" autocomplete="off" spellcheck="false"></label>
    </div>
    <footer class="modal__foot">
      <button class="btn btn--secondary" value="cancel" autofocus>Cancel</button>
      <button class="btn btn--danger" value="delete" id="del-go" disabled>Delete project</button>
    </footer>
  </form>
</dialog>

<style>
/* Shell, head, body and foot: see modal.md */
.modal__body { font: 400 16px/24px var(--font-description); color: var(--text-body); }
.modal__body p + p { margin-top: 8px; }
.field { display: flex; flex-direction: column; gap: 4px; margin-top: 12px;
  font: 400 14px/20px var(--font-body); color: var(--text-title); }
.mono { font-family: var(--font-code); font-size: 16px; overflow-wrap: anywhere; }
.btn--danger { background: var(--danger); color: var(--on-primary); }
.btn--danger:hover { background: var(--danger-hover); }
.btn--danger:active { background: var(--danger-pressed); }
.btn--danger:disabled { background: var(--fill-weak); color: var(--text-disabled); }
</style>
<script>
  const input = document.getElementById("del-input");
  input.addEventListener("input", () => { document.getElementById("del-go").disabled = input.value.trim() !== "api-prod"; });
</script>
```
