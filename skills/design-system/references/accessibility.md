# Accessibility

Purpose: the minimum accessibility contract every screen meets: contrast, focus, keyboard, names, announcements, motion and targets.

## Contrast

| Element | Minimum | Notes |
|---|---|---|
| Body text, labels, values | 4.5:1 | `text-title`, `text-body`, `text-subtitle`, `text-description` pass on background and surface in both themes |
| Large text (18px+, or 14px+ bold) | 3:1 | |
| Meaningful icons, status dots with no text, chart series | 3:1 | Pair dots with a text label anyway |
| Input borders, focus ring, control boundaries | 3:1 against adjacent colors | `input-border` alone is low; the label and fill carry the affordance, the focus ring must pass |
| Placeholders, disabled text | exempt | Never put required information in `text-helper` or `text-disabled` |

- Never convey meaning by color alone: status = dot + label; errors = icon + text; chart series = legend + pattern or direct label.
- Measure on the real surface and in both themes; dark tints of status `-bg` change the ratio.

## Focus

- Every interactive element shows a visible focus indicator on keyboard focus (`:focus-visible`).
- Spec: 2px ring in `focus` color with a 2px gap in the surrounding background color:
  `box-shadow: 0 0 0 2px var(--background), 0 0 0 4px var(--focus);` with the element's own radius.
- Inputs may instead switch their border to `focus` and add the ring outside.
- Never remove outlines without a replacement. Never show the ring on mouse click only (that is `:focus`, not `:focus-visible`).
- Focus order follows visual order. Opening a dialog or drawer moves focus into it; closing returns focus to the trigger.

## Keyboard

| Component | Keys |
|---|---|
| Buttons, links | Enter (and Space for buttons) |
| Menus, selects | Arrow keys move, Enter selects, Esc closes, typeahead jumps |
| Tabs, segmented controls | Arrow keys between items, Tab moves out |
| Dialogs, drawers | Focus trapped inside, Esc closes (unless destructive work would be lost) |
| Tables with row actions | Row is a link or has a focusable primary cell; actions reachable by Tab |
| Switch, checkbox | Space toggles |

- Everything reachable by mouse is reachable by keyboard. No `div` buttons without `role`, `tabindex` and key handlers; prefer native elements.
- Provide a "Skip to content" link when the sidebar has many items.

## Names and roles

- Icon-only buttons have an accessible name: `<button aria-label="Copy link">`. Decorative icons get `aria-hidden="true"`.
- Inputs have a visible `<label>`; placeholders are not labels. Helper and error text are linked with `aria-describedby`; invalid fields set `aria-invalid="true"`.
- Toggle buttons expose state with `aria-pressed`; tabs with `role="tab"` and `aria-selected`; current nav item with `aria-current="page"`.
- Headings form an outline: one `h1` per page, no skipped levels for styling.
- Tables use `<th scope="col">`; sortable headers are buttons announcing sort state with `aria-sort`.
- Images have meaningful `alt` or `alt=""` when decorative.

## Live regions

- Toasts render in a persistent container with `role="status"` (`aria-live="polite"`); errors use `role="alert"` (assertive).
- Async status changes (environment started, upload finished) update a polite live region with a short sentence.
- Don't announce every keystroke or progress tick; announce start and completion.
- Toasts with actions stay until dismissed or at least 10s, pause on hover and focus, and are reachable by keyboard.

## Reduced motion

- Honor `prefers-reduced-motion: reduce`: no movement, scale, parallax or loops; keep color changes. See motion.md for the CSS.
- Nothing flashes more than 3 times per second.

## Targets

- Pointer targets ≥ 24 × 24px with spacing (WCAG 2.2 minimum); product default 32–40px.
- Touch targets ≥ 44 × 44px (40px in dense desktop-first layouts); extend the hit area with padding or a pseudo-element.
- 8px between adjacent targets on touch.

## Zoom and text

- Layout works at 200% zoom and 320px width without horizontal scrolling.
- Use relative units for font sizes in the root; never block pinch zoom.
- Respect user text spacing overrides: no fixed heights on text containers.

## Don't

- Gray-on-gray low-contrast "elegant" text for real content.
- Removing focus rings for aesthetics, or glowing colored focus rings.
- Icon-only toolbars without names or tooltips.
- Click handlers on non-interactive elements.
- Status shown only by a colored pill or colored text.
- Auto-dismissing error toasts after 3 seconds.
