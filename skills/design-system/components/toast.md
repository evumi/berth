# Toast

Brief, non-blocking feedback about something that just happened, shown at the bottom center and dismissed automatically.

Use an inline alert (alert.md) for anything the user must read later or act on to continue. Use a confirmation dialog when the user must decide before the action happens.

## Anatomy

1. **Host**: fixed at bottom center; stacks toasts.
2. **Card**: hugs content.
3. **Status indicator**: one 18px icon colored by tone.
4. **Message**: one sentence.
5. **Slot** (optional): an action button (Undo, Retry, View) or helper text, below or right of the message.
6. **Close button** (optional, default on): 32px tertiary icon button.

## Variants and sizes

| Part | Spec |
|---|---|
| Card | 20px radius, 12px padding, 4px gap between indicator, message, slot and close; max width `calc(100vw - 32px)` |
| Surface | `surface-strong`, 0.5px `border-light`, `shadow-popover`; the card never changes color by tone |
| Indicator | 18px Lucide icon centered in a 32px row; success `success`, info `info`, warning `warning`, error `danger`, loading 16px spinner `text-description` |
| Message | Body 14/20, 500, `text-body`; text box min 32px high, 32–300px wide, 8px horizontal padding; wraps, never truncates |
| Helper text | Description 14/20, `text-description` |
| Action slot | 32px secondary button(s), 8px gap; below the message (12px gap) by default, or to the right (4px gap) |
| Close | 32×32px tertiary icon button, 16px X, `text-subtitle` |
| Position | 48px above the viewport bottom on desktop, 24px on mobile; 8px between expanded toasts |

| Tone | Icon | Use |
|---|---|---|
| Success | circle-check | "Link copied", "Changes saved" |
| Info | info | "Export started. We'll email you when it's ready." |
| Warning | triangle-alert | "Saved, but 2 rows were skipped." |
| Error | circle-alert | "Couldn't save. Check your connection." with Retry |
| Loading | spinner | Long-running progress that updates in place to success or error |

## States

| Part | Default | Hover | Pressed | Focus-visible |
|---|---|---|---|---|
| Card | `surface-strong` | unchanged; pauses the timer | — | contains focused control; timer paused |
| Close | `text-subtitle` | `text-title` on `tertiary-hover` | `tertiary-pressed` | focus ring |
| Action button | `fill` / `text-title` | `secondary-hover` | stronger fill | focus ring |

## Behavior

- **Duration**: 3000ms for plain messages, 5000ms when the message is long (more than about 12 words). Toasts with an action stay until acted on or closed. Errors that need action stay. Loading toasts stay until they resolve.
- **Timer**: pauses on hover, on focus inside the toast, and while the window is hidden.
- **Stacking**: newest at the front (bottom); up to 3 visible; older ones collapse behind with the front card's size and expand upward on hover or focus. Replace a toast with the same id instead of adding a duplicate.
- **Dismissal**: close button, swipe on touch, Escape when focus is inside, action click (runs the action, then dismisses), timeout.
- **Motion**: enter 200ms ease-out, translateY 8px→0 and opacity; exit 300ms ease-in fade. Reduced motion: opacity only.
- **Layer**: z-index 70, above modals and drawers so feedback from a dialog is visible; below tooltips.
- **Focus**: toasts never steal focus. Provide a shortcut (for example Alt+T) to move focus to the newest actionable toast.
- **Wrapping**: messages use strict line breaking; long URLs or IDs wrap with `overflow-wrap: anywhere`.
- At most one toast per user action. Don't toast what the UI already shows (a row that just appeared).

## Accessibility

- Host is a live region: `role="status"` (`aria-live="polite"`) for success, info and loading; errors use `role="alert"` only when they need immediate attention.
- The indicator icon is `aria-hidden`; the tone must be clear from the words ("Couldn't save").
- Toasts with actions must keep the action reachable elsewhere too (for example Undo also in history), since timed content can be missed.
- Close button has a localized `aria-label` ("Dismiss notification").

## Do / Don't

- Do write one factual sentence in past tense: "Project deleted". Add the object when useful: "api-prod deleted".
- Do pair destructive actions with Undo instead of a confirmation when the action is reversible.
- Don't use exclamation marks, emoji, "Success!" titles or celebration copy.
- Don't tint the whole toast green or red, add colored glows or gradient borders.
- Don't use glass or blurred toast cards.
- Don't put more than one action or a paragraph in a toast.
- Don't place toasts at the top corners or let them cover primary actions on mobile.

## Example

```html
<div class="toast-host" role="status" aria-live="polite">
  <div class="toast">
    <svg class="toast__icon toast__icon--success" aria-hidden="true">…</svg>
    <div class="toast__body">
      <p class="toast__msg">Project deleted</p>
      <div class="toast__slot"><button class="btn btn--secondary btn--32">Undo</button></div>
    </div>
    <button class="icon-btn" aria-label="Dismiss notification">…</button>
  </div>
</div>

<style>
.toast-host { position: fixed; left: 50%; bottom: 48px; z-index: 70; transform: translateX(-50%);
  display: flex; flex-direction: column; align-items: center; gap: 8px; pointer-events: none; }
.toast { display: flex; align-items: flex-start; gap: 4px; max-width: calc(100vw - 32px); padding: 12px;
  border-radius: 20px; background: var(--surface-strong); border: 0.5px solid var(--border-light);
  box-shadow: var(--shadow-popover); pointer-events: auto; animation: toast-in 200ms ease-out; }
.toast__icon { width: 18px; height: 18px; margin: 7px; flex: none; }
.toast__icon--success { color: var(--success); }
.toast__icon--error { color: var(--danger); }
.toast__icon--warning { color: var(--warning); }
.toast__icon--info { color: var(--info); }
.toast__body { padding: 0 8px; min-width: 32px; }
.toast__msg { margin: 0; min-height: 32px; display: flex; align-items: center; max-width: min(300px, 100%);
  font: 500 14px/20px var(--font-body); color: var(--text-body); line-break: strict; overflow-wrap: anywhere; }
.toast__slot { display: flex; flex-wrap: wrap; gap: 8px; margin-top: 12px; }
@keyframes toast-in { from { opacity: 0; transform: translateY(8px); } }
@media (max-width: 767px) { .toast-host { bottom: 24px; } }
</style>
```
