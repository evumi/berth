# Color

Purpose: the full semantic color contract, exact light and dark values, and the rules for consuming, extending and checking them.

## Rules in one breath

- Components use semantic roles only. The raw palette behind a role is an implementation detail.
- Light and dark share role names. Only the values change, at the token layer, never in the component.
- Color carries meaning: primary = main action or selection, status colors = status, data colors = data. Everything else is neutral.

## Backgrounds and surfaces

Choose a surface by its stacking position, not by how it looks in light mode. In light, all three surfaces are white; in dark they step up in lightness, so collapsing them breaks dark mode.

| Role | Light | Dark | Use |
|---|---|---|---|
| background | `#fbfaf9` | `#1d1d1c` | Page, app shell, sticky top bar |
| background-medium | `#f6f0ec` | `#161616` | Recessed areas inside the page plane |
| surface | `#ffffff` | `#242321` | Cards, panels, editors, dialogs with a backdrop |
| surface-medium | `#ffffff` | `#2b2a29` | Floating layers without a backdrop: menus, popovers, inputs on a card |
| surface-strong | `#ffffff` | `#333130` | Toasts, tooltips, selected segment, a surface on a surface |
| surface-blur | `#ffffffcc` | `#242321cc` | Explicitly designed translucent bars only |
| overlay | `#00000099` | `#00000099` | Modal backdrop (60% black) |

A floating layer without a backdrop must be at least `surface-medium`. A dialog may use `surface` because the overlay already separates it.

## Fills (neutral state)

Warm-tinted translucent fills. Pick by interaction depth.

| Role | Light | Dark | Use |
|---|---|---|---|
| fill-weak | `#60000008` | `#ffdbb70f` | Row hover, chip and panel background, skeleton |
| fill | `#60200010` | `#ffdbc917` | Secondary button, selected row, progress track |
| fill-medium | `#661f0019` | `#ffdcc61f` | Hover on a fill, neutral status dot |
| fill-strong | `#58200020` | `#ffe4d326` | Pressed, strong neutral chip, archived dot |

## Borders

| Role | Light | Dark | Use |
|---|---|---|---|
| border-light | `#60200010` | `#ffdcc61f` | Cards, table rows, menu separators, tab rail |
| border | `#49150031` | `#ffe8dc38` | Outline buttons, emphasis boundaries, dashed fallback chips |
| divider | `#d0c4c0` | `#3e3b3a` | Opaque rules where a translucent line would double up |
| input-border | `#49150031` | `#ffe8dc38` | Resting input |
| input-border-hover | `#26090071` | `#ffeae168` | Hovered input |
| focus | `#1d1d1c` | `#faf7f7` | Focus ring, focused input border |

## Text

| Role | Light | Dark | Use | Contrast on background (L / D) |
|---|---|---|---|---|
| text-title | `#161616` | `#e5dcd9` | Headings, key values, input values | 17.4 / 12.5 |
| text-body | `#1d1d1c` | `#dcd2ce` | Body, controls | 16.2 / 11.4 |
| text-subtitle | `#554f4c` | `#d0c4c0` | Secondary labels, ghost buttons | 7.7 / 9.9 |
| text-description | `#7a6f6b` | `#ab9e9a` | Captions, metadata, counts | 4.7 / 6.5 |
| text-helper | `#9f928e` | `#877a76` | Placeholders, hints, muted icons | 2.9 / 4.1 |
| text-disabled | `#c4b7b4` | `#615a57` | Disabled labels | exempt |
| text-invert | `#ffffff` | `#ffffff` | Text on a fixed dark or photographic surface only | n/a |

`text-helper` is below 4.5:1 in light. Use it for placeholders and decorative hints, never for information the user must read.

## Actions

| Role | Light | Dark |
|---|---|---|
| primary | `#1d1d1c` | `#faf7f7` |
| primary-hover | `#333130` | `#f6f0ec` |
| primary-pressed | `#3e3b3a` | `#ebe3e0` |
| primary-disabled | `#c4b7b4` | `#615a57` |
| on-primary | `#ffffff` | `#000000` |
| on-primary-disabled | `#ffffff` | `#ffffff4d` |
| secondary / hover / pressed / disabled | `#60200010` / `#661f0019` / `#551a0027` / `#60000008` | `#ffdcc61f` / `#ffe4d326` / `#ffe9d52e` / `#ffdbb70f` |
| tertiary (transparent) hover / pressed | `#60000008` / `#60200010` | `#ffdbc917` / `#ffe4d326` |
| accent | `#f56138` | `#f56138` |

- Action roles are state machines: background and foreground come from the same family. Never pair `primary` with `text-invert`; `on-primary` flips with the theme, `text-invert` does not.
- Secondary text is `text-title`; tertiary text is `text-subtitle`, rising to `text-title` on hover.
- `accent` is for brand moments (a logo, a marketing hero). It is not a button color and not a status.

## Status

Base is the saturated color for dots, icons and solid danger buttons. `-bg`, `-border`, `-fg` are the tinted set for badges, alerts and danger cards.

| Status | Base | -bg (L / D) | -border (L / D) | -fg (L / D) | hover | pressed |
|---|---|---|---|---|---|---|
| success | `#00b489` | `#ebf9f6` / `#052e24` | `#ccf0e7` / `#0f3e33` | `#13725c` / `#009471` | — | — |
| warning | `#ff8e1d` | `#fff6e5` / `#432507` | `#ffe3b2` / `#7c4712` | `#c2670c` / `#d17b12` | — | — |
| danger | `#f54b45` | `#ffefeb` / `#450f0a` | `#fdd0c6` / `#7f251d` | `#b9241c` / `#f76e66` | `#f76e66` / `#99261b` | `#b9241c` |
| info | `#027fff` | `#f0f7ff` / `#173654` | `#cce5ff` / `#1e548a` | `#1d7bd8` / `#9accff` | — | — |

- Base colors are the same in both themes.
- Status color lives on the smallest meaningful element: a 6px dot, a 16px icon, a badge. Labels stay neutral.
- Map by meaning, not hue. "Sleeping" is not warning just because it is orange-ish in a mock; use a neutral dot (`text-description`).
- Solid danger buttons use white text on `danger` (3.5:1, acceptable for 14px medium button labels only). Prefer a tinted danger badge or `danger-fg` text elsewhere.

## Consuming tokens

1. Define the raw palette once (CSS variables on `:root`, dark overrides on `.dark` or `[data-theme="dark"]`, and `@media (prefers-color-scheme: dark)` when following the OS).
2. Expose semantic roles as variables or utilities: `--background`, `--surface`, `--text-title`, `--danger-fg`, and so on.
3. Components reference only those roles: `background: var(--surface); border: 1px solid var(--border-light);`.
4. If the project already has semantic tokens, map these roles onto its names. Do not run two parallel systems.

## When a token is missing

1. Stop. Do not pick a visually close role or paste a hex.
2. Check whether an existing role already means the same thing (a "muted label" is `text-description`; a "card line" is `border-light`).
3. If the meaning is genuinely new, add a semantic role at the token layer with light and dark values, and document it here.
4. Never create feature-prefixed colors (`--billing-green`) or expose the raw palette to unblock one component.

## Contrast requirements

- Body text and anything the user must read: 4.5:1 against its actual surface.
- Large text (18px+ or 14px+ bold), icons that carry meaning, input borders, focus rings: 3:1.
- Tinted badge text: `danger-fg` and `success-fg` pass 4.5:1 in light. `warning-fg` (3.7:1) and `info-fg` (4.0:1) on their own `-bg` do not, so keep badge labels short and bold, or put long copy in `text-body` with the status color only on the icon and title (the alert pattern).
- Check contrast against the real surface (card vs page), in both themes.

## Dark mode rules

- Same role names; the token layer swaps values. No per-component `dark:` color branches.
- Depth comes from lighter surfaces (`surface` → `surface-medium` → `surface-strong`), not from stronger shadows.
- Primary inverts (near-white with black text). Status `-bg` become deep tints; check the `-fg` still reads.
- Never pure `#000000` page backgrounds or pure `#ffffff` text. Use the warm values above.
- Theme-specific images are fine; theme-specific colors in components are not.

## Don't

- Raw hex, rgb or named colors in component code, including "just this once" for a chart or badge.
- Gradients on buttons, cards, headers or text. No `background-clip: text` rainbow headings.
- Purple or indigo as a default "AI" brand color.
- Opacity hacks on tokens (`opacity: .6` on a status color, `color-mix` to invent a 90% primary). Use the defined fill or `-bg` role.
- Colored or glowing shadows (`0 0 24px rgba(124,58,237,.5)`). Shadows are faint black.
- Glassmorphism and backdrop blur on ordinary cards.
- A different color per card, per KPI, per nav item "for variety".
- Status colors for decoration, or the same green meaning both "success" and "selected".
