# Modal

A blocking dialog for a focused task (a form, an edit, a short flow) that must finish or be cancelled before returning to the page.

For yes/no decisions use confirmation-dialog.md. For a side panel that keeps page context visible use drawer.md.

## Anatomy

1. **Backdrop**: full-viewport `overlay`.
2. **Shell**: centered surface; header and footer fixed, body scrolls.
3. **Header** (modal-owned): title, optional one-line description, 32px close button at top right.
4. **Body** (caller-owned): content; scrolls independently.
5. **Footer** (modal-owned slot, caller-provided buttons): right-aligned actions.

The modal owns surface, radius, shadow, header and footer spacing, title typography, close button and scrolling. The caller owns title text, body content and which buttons go in the footer.

## Variants and sizes

| Size | Width | Use |
|---|---|---|
| Small (default) | 480px | Short forms, single decisions |
| Medium | 720px | Multi-field forms, previews |
| Large | 1200px | Tables, side-by-side comparisons |
| Custom | 320–1200px | Only when content needs it |

All sizes: `max-width: calc(100vw - 32px)`, `max-height: calc(100dvh - 32px)`.

| Part | Spec |
|---|---|
| Shell | `surface`, 20px radius, 0.5px inset `border`, `shadow-modal` |
| Header | 16px top, 16px horizontal, 4px bottom padding; 16px gap between title column and close; items top-aligned; title column min-height 32px, content vertically centered |
| Title | Head 4, 18/26, 500, `text-title`; wraps, never truncates |
| Description | Description 14/20, `text-description`, 2px below title |
| Close | 32×32px tertiary icon button, 16px X icon, `text-subtitle` |
| Body | 4px 16px 16px padding (forms may use 8px 16px); 16px gap between fields |
| Footer | 4px top, 16px horizontal and bottom padding; 8px gap; right-aligned 40px buttons; no divider |
| Backdrop | `overlay`; optional 2px backdrop blur, never more |
| Mobile sheet (< 768px) | Full width, bottom-attached, 20px top radius, max-height 80svh, header 52px (12px 12px 8px padding), body 4px 12px, footer 8px 12px 12px + safe-area inset, single action full width |

A single-line desktop header is 52px high (16 + 32 + 4).

## States

| Part | Default | Hover | Pressed | Focus-visible | Disabled / loading |
|---|---|---|---|---|---|
| Close button | `text-subtitle`, transparent | `text-title` on `tertiary-hover` | `tertiary-pressed` | focus ring | hidden only if closing would lose work and a Cancel exists |
| Primary footer button | `primary` / `on-primary` | `primary-hover` | `primary-pressed` | ring | disabled until valid; loading keeps width, spinner, `aria-busy` |
| Secondary (Cancel) | `fill` / `text-title` | `secondary-hover` | one fill step stronger | ring | disabled while submitting |
| Body scroll edge | — | — | — | — | 1px `border-light` under header and above footer appears only while content is scrolled |

## Behavior

- **Open**: focus moves to the first form field, or to the shell/title when the body starts with reading content. Never autofocus a destructive button.
- **Focus trap**: Tab cycles inside the modal. On close, focus returns to the trigger (or a persistent entry point if the trigger is gone).
- **Dismissal**: Escape, close button, Cancel, and backdrop click. If the form has unsaved changes, Escape and backdrop ask to discard first; the close button does the same.
- **Scrolling**: the body scrolls; header and footer stay visible. The page behind does not scroll (`overflow: hidden` on `html` while open). Long titles grow the header.
- **Submit**: Enter in a single-line field submits the primary action. While submitting, buttons disable and Escape is ignored.
- **Layer**: z-index 50 with its backdrop. Menus, selects and tooltips opened inside sit above (60+). A nested modal is a last resort; it owns its own backdrop and closing it returns focus to the parent.
- **Motion**: backdrop fades 200ms; shell enters 200ms ease-out (opacity, scale 0.95→1, translateY 4px→0), exits 150ms ease-in. Mobile sheet slides up 300ms ease-out. Reduced motion: fade only.
- **Mobile**: below 768px the modal becomes a bottom sheet with the same header, body and footer; the software keyboard must not cover the focused field (use `visualViewport` / `dvh`).

## Accessibility

- Native `<dialog>` opened with `showModal()`, or `role="dialog"` with `aria-modal="true"`.
- `aria-labelledby` points to the visible title; `aria-describedby` to the description when present.
- Close button: `aria-label="Close"` (localized).
- Background content is inert while open.
- Loading footer button: `aria-busy="true"`, label unchanged or announced via a polite live region.

## Do / Don't

- Do title with the task and object: "Rename project", "Invite members".
- Do label buttons with the outcome ("Save changes", "Send invite"), Cancel on the left of the primary.
- Do keep one primary action.
- Don't put a card inside the modal body or a second shadowed panel; use spacing and dividers.
- Don't decorate with gradients, glass shells, heavy blur, glow or illustrations without purpose.
- Don't use emoji, ALL CAPS titles or hype ("Unlock Pro features ✨").
- Don't open a modal on page load for announcements; use an inline alert.
- Don't stack more than one modal level.

## Example

```html
<button class="btn" onclick="rename.showModal()">Rename</button>
<dialog id="rename" class="modal" aria-labelledby="rename-t">
  <form method="dialog" class="modal__inner">
    <header class="modal__head">
      <h2 id="rename-t" class="modal__title">Rename project</h2>
      <button class="icon-btn" value="cancel" aria-label="Close">…</button>
    </header>
    <div class="modal__body"><label>Name <input class="input" name="name" required></label></div>
    <footer class="modal__foot">
      <button class="btn btn--secondary" value="cancel">Cancel</button>
      <button class="btn btn--primary" value="save">Save changes</button>
    </footer>
  </form>
</dialog>

<style>
.modal { width: 480px; max-width: calc(100vw - 32px); max-height: calc(100dvh - 32px); padding: 0; border: 0;
  border-radius: 20px; background: var(--surface); color: var(--text-body);
  box-shadow: var(--shadow-modal), inset 0 0 0 0.5px var(--border); }
.modal::backdrop { background: var(--overlay); backdrop-filter: blur(2px); }
.modal__inner { display: flex; flex-direction: column; max-height: inherit; }
.modal__head { display: flex; align-items: flex-start; gap: 16px; padding: 16px 16px 4px; }
.modal__title { flex: 1; min-height: 32px; display: flex; align-items: center; margin: 0;
  font: 500 18px/26px var(--font-heading); color: var(--text-title); overflow-wrap: anywhere; }
.modal__body { flex: 1; min-height: 0; overflow-y: auto; padding: 4px 16px 16px; }
.modal__foot { display: flex; justify-content: flex-end; flex-wrap: wrap; gap: 8px; padding: 4px 16px 16px; }
@media (max-width: 767px) {
  .modal { width: 100%; max-width: none; max-height: 80svh; margin: auto 0 0; border-radius: 20px 20px 0 0; }
  .modal__head { padding: 12px 12px 8px; }
  .modal__body { padding: 4px 12px; }
  .modal__foot { padding: 8px 12px calc(12px + env(safe-area-inset-bottom)); }
}
</style>
```
