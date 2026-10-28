# Validation checklist

Purpose: the pre-ship pass for any new or changed screen. Every item is checked on the rendered UI, not only in code.

## Tokens

- [ ] No raw hex, rgb, hsl or named colors in component code; every color is a semantic role.
- [ ] Surfaces follow the stack: background → surface → surface-medium (floating) → surface-strong.
- [ ] No gradients, glow, glassmorphism or colored shadows; shadows are one of default, card, popover, modal.
- [ ] Primary is near-black in light and near-white in dark; accent is not used for product actions.
- [ ] Status colors appear only for status; each element uses one family (`-bg`, `-border`, `-fg` together).
- [ ] Spacing, radius and sizes come from the scales (4px steps; 8/12/16/20–24/pill radii).
- [ ] Typography uses the defined styles; families match roles (Onest, Lato, Geist Mono); headings 500.
- [ ] Icons are Lucide at 1.8 stroke, sized per context, inheriting `currentColor`.
- [ ] Missing tokens were added at the token layer, not invented in a component.

## States

For every interactive element:

- [ ] Default, hover, pressed, focus-visible, disabled.
- [ ] Selected or checked, where applicable.
- [ ] Loading (spinner in button keeps width; skeletons match layout; indicator delayed 300ms).

For every data region:

- [ ] Empty (first use) and empty (filtered) with one sentence and one action.
- [ ] Loading, error with retry, partial or stale data.
- [ ] Long content: 60-character names, long IDs and URLs, 4-digit and 7-digit numbers, many rows, many tags.
- [ ] Minimal content: one row, zero values.

## Themes

- [ ] Light and dark both rendered and screenshotted.
- [ ] No component-level dark-mode color branches; values come from tokens.
- [ ] Floating layers separate from cards in dark mode; borders visible.
- [ ] Status badges and chart series still readable on dark surfaces.

## Viewports

- [ ] 360, 390, 768, 1024, 1280 and 1440px wide; 767/768/769 around the main breakpoint.
- [ ] A short height (about 600px desktop, 500px landscape phone).
- [ ] No horizontal page scroll at any width (`scrollWidth <= innerWidth`).
- [ ] Mobile: drawers instead of popovers, gutters 12–16px, full-width primary actions, safe-area padding.
- [ ] Sticky bars don't cover content or anchors; exactly one scroller per region.

## Accessibility

- [ ] Text contrast ≥ 4.5:1 (3:1 for large text, icons, focus rings), measured on the real surface in both themes.
- [ ] Focus ring visible on every interactive element (2px ring, 2px gap), in logical order.
- [ ] All actions keyboard reachable; dialogs trap and return focus; Esc closes overlays.
- [ ] Icon-only buttons have accessible names and tooltips; decorative icons hidden.
- [ ] Inputs have labels; errors linked via `aria-describedby`.
- [ ] Toasts and async status updates use live regions.
- [ ] `prefers-reduced-motion` removes movement; nothing flashes.
- [ ] Touch targets ≥ 44px (40px dense); 200% zoom works.

## Copy

- [ ] Sentence case; no all-caps labels.
- [ ] Titles name the page, object or time range; no greetings.
- [ ] Buttons start with a verb and name the result.
- [ ] Numbers have units and comparisons with a named baseline; tabular figures; locale formatting.
- [ ] Errors say what happened and what to do.
- [ ] No emoji, exclamation marks or banned hype words.
- [ ] All strings translatable; no concatenation; layout survives +40% text length.

## Data

- [ ] Chart type matches the question; axes, ticks, units and legend present.
- [ ] Series colors from the palette, ≤ 5 series, legend dots match.
- [ ] No decorative highlight, gradient, 3D or fake data.

## Unslop

- [ ] Unslop score is 0–4 (see unslop.md); any remaining pattern is a deliberate, documented exception.
- [ ] One visual focus per screen; secondary text muted.
- [ ] No nested cards; counts are plain numbers; status is dot + label.

## Screenshots

- [ ] Capture desktop (1440) and mobile (390) in light and dark for each changed screen, plus empty, loading and error.
- [ ] Capture open overlays (menu, dialog, drawer, toast) and the focus state of the primary action.
- [ ] Compare against the design or the previous version side by side; note intentional differences.
- [ ] Screenshots come from the running UI, not from static review.
