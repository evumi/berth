# Drawer

A panel that slides in from a viewport edge: a **side sheet** for detail or editing while the page stays in view, and a **bottom drawer** for mobile menus, pickers and sheets.

## Anatomy

1. **Backdrop**: `overlay` (optional for non-modal side sheets).
2. **Shell**: edge-attached surface.
3. **Header** (fixed): title, optional description or status, 32px close button.
4. **Content** (scrolls): caller-owned.
5. **Footer** (fixed, optional): right-aligned actions (side sheet) or full-width action (bottom drawer).

The drawer owns surface, shadow, header, close, scrolling and safe areas. The caller owns content and footer buttons.

## Variants and sizes

| Variant | Size | Shell | Header | Content | Footer |
|---|---|---|---|---|---|
| Side sheet, small | 480px wide, full height, right edge | `surface`, `shadow-modal`, no border, square corners | 16px 16px 4px padding, 16px gap; Head 4 18/26 title | 12px 16px padding | 4px top, 16px sides and bottom; 8px gap; 40px buttons right-aligned |
| Side sheet, medium | 720px | same | same | same | same |
| Side sheet, large | 1200px (clamped to viewport − 48px) | same | same | same | same |
| Bottom drawer (mobile) | full width, height by content, max 80svh | `surface`, `shadow-modal`, 20px top radius, `overflow: hidden` | 52px: 12px top, 12px sides, 8px bottom; 12px gap; title Head 4 truncates | 4px 12px padding | 8px top, 12px sides, 12px + safe-area bottom; single action fills width |
| Navigation drawer (mobile) | 280px, max 85vw, left edge | `background`, `shadow-modal` | brand row 56px | nav items (see sidebar-navigation.md) | account button |

Custom side-sheet widths stay within 320–1200px. Description under the title: Description 14/20, `text-description`, 2px gap. Close: 32×32px tertiary icon button with 16px X. No grabber handle on bottom drawers; the close button and backdrop are the dismissal affordances.

## States

| Part | Default | Hover | Pressed | Focus-visible | Disabled |
|---|---|---|---|---|---|
| Close button | `text-subtitle`, transparent | `text-title` on `tertiary-hover` | `tertiary-pressed` | focus ring | — |
| Backdrop | `overlay` | — | — | — | — |
| Content scroll edge | — | — | — | — | 1px `border-light` under header / above footer only while scrolled |
| Footer buttons | per button.md | | | | primary disabled until valid |
| Drawer menu items (mobile menus) | as dropdown items, 44px min-height | `fill-weak` | `fill-weak` | `fill-weak` | `text-disabled` |

## Behavior

- **Open / close motion**: side sheet translates from 100% to 0 in 300ms ease-out, exits 200ms ease-in; bottom drawer slides up 300ms ease-out; backdrop fades 200ms. Reduced motion: fade only.
- **Focus**: modal drawers trap focus, move it to the first field or the title on open, and return it to the trigger on close. If there was no trigger, return to the element focused before opening, if it still exists.
- **Dismissal**: Escape, close button, backdrop click; bottom drawers also close on swipe down when supported. Unsaved changes ask before discarding.
- **Non-modal side sheet**: allowed for inspectors next to a list (no backdrop, page still interactive); it must then not trap focus and needs a visible close button.
- **Scrolling**: only the content region scrolls; the page behind is locked for modal drawers. Bottom drawers respect `env(safe-area-inset-bottom)` and shrink above the software keyboard (`visualViewport`).
- **Header**: one title and the close button. Commands like "Add" go in the content or footer, not next to the close button. A bottom drawer may replace the title with one control (for example a pair of tabs) while keeping an accessible name.
- **Nesting**: a drawer opened from a drawer stacks above it with its own single backdrop; closing it restores the parent. Avoid more than two levels.
- **Layer**: z-index 50 with backdrop; menus and tooltips inside sit above.
- **Responsive**: side sheets wider than the viewport become full width below 768px, or switch to the bottom drawer when content is short. Menus and selects on mobile present their items in a bottom drawer with the same groups and labels.

## Accessibility

- Modal drawers: `<dialog>` with `showModal()` or `role="dialog"` + `aria-modal="true"`, labelled by the title (still provide a name when the visible title is replaced).
- Close button has a localized `aria-label`.
- Mobile navigation drawer is opened by a button with `aria-expanded` and `aria-controls`.
- Content behind a modal drawer is inert.

## Do / Don't

- Do use a side sheet for viewing or editing one record while the list stays visible.
- Do keep the title factual: the object name or the task ("Environment api-prod", "Edit webhook").
- Do use a bottom drawer on mobile instead of a tiny popover.
- Don't put cards inside the drawer content; separate groups with spacing and dividers.
- Don't use translucent glass drawers, heavy blur, gradient headers or glowing edges.
- Don't add a decorative grabber, emoji or ALL CAPS section labels.
- Don't put a second close or title inside the content.
- Don't use a drawer for a two-button confirmation; use the confirmation dialog.

## Example

```html
<button class="btn btn--secondary" onclick="details.showModal()">View details</button>
<dialog id="details" class="drawer" aria-labelledby="details-t">
  <header class="drawer__head">
    <div class="drawer__titles"><h2 id="details-t" class="drawer__title">Webhook settings</h2>
      <p class="drawer__desc">Sends events to your endpoint.</p></div>
    <button class="icon-btn" aria-label="Close" onclick="details.close()">…</button>
  </header>
  <div class="drawer__body">…</div>
  <footer class="drawer__foot">
    <button class="btn btn--secondary" onclick="details.close()">Cancel</button>
    <button class="btn btn--primary">Save changes</button>
  </footer>
</dialog>

<style>
.drawer { position: fixed; inset: 0 0 0 auto; width: 480px; max-width: 100vw; height: 100dvh; max-height: none;
  margin: 0; padding: 0; border: 0; border-radius: 0; background: var(--surface); color: var(--text-body);
  box-shadow: var(--shadow-modal); }
.drawer[open] { display: flex; flex-direction: column; animation: sheet-in 300ms ease-out; }
.drawer::backdrop { background: var(--overlay); backdrop-filter: blur(2px); }
.drawer__head { display: flex; align-items: flex-start; gap: 16px; padding: 16px 16px 4px; }
.drawer__titles { flex: 1; min-width: 0; min-height: 32px; display: flex; flex-direction: column; justify-content: center; gap: 2px; }
.drawer__title { margin: 0; font: 500 18px/26px var(--font-heading); color: var(--text-title); }
.drawer__desc { margin: 0; font: 400 14px/20px var(--font-description); color: var(--text-description); }
.drawer__body { flex: 1; min-height: 0; overflow-y: auto; padding: 12px 16px; }
.drawer__foot { display: flex; justify-content: flex-end; gap: 8px; padding: 4px 16px 16px; }
@keyframes sheet-in { from { transform: translateX(100%); } }
@media (max-width: 767px) {
  .drawer { inset: auto 0 0 0; width: 100%; height: auto; max-height: 80svh; border-radius: 20px 20px 0 0; overflow: hidden; }
  .drawer[open] { animation-name: sheet-up; }
  .drawer__head { align-items: center; gap: 12px; padding: 12px 12px 8px; }
  .drawer__title { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .drawer__body { padding: 4px 12px; }
  .drawer__foot { padding: 8px 12px calc(12px + env(safe-area-inset-bottom)); }
  .drawer__foot .btn:only-child { flex: 1; }
}
@keyframes sheet-up { from { transform: translateY(100%); } }
</style>
```
