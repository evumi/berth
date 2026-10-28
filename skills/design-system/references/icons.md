# Icons

Purpose: which icons to use, how to size and color them, and when an icon should not be there.

## Source

- Lucide is the only general-purpose set. One family, one stroke, one corner style.
- Stroke width 1.8 for every Lucide icon, set once globally (`stroke-width: 1.8; stroke-linecap: round; stroke-linejoin: round; fill: none`). Never vary stroke with size.
- Pick by meaning, not by looks: `trash-2` for delete, `pencil` for edit, `external-link` for leaving the app, `copy` for copy.
- The same action uses the same icon everywhere.

## Sizes

| Context | Size |
|---|---|
| Chips, badges, inline with 12px text | 12px (13px if optical weight is too light) |
| Buttons 24px high | 12px |
| Buttons 32–36px, table rows, menu items, card header icons, inputs (compact) | 16px |
| Buttons 40px, input leading icons, toasts | 18px |
| Buttons 48px | 22px |
| Feature tiles (56px square) | 24px |
| Empty states | 24–32px in a tile, never larger |

Use a square frame and center it optically. Fix alignment with layout (`align-items: center`, a 2px top offset next to multi-line text), not with stroke changes.

## Color

- Icons inherit `currentColor` from the text role they sit with.
- Muted decoration: `text-description` (card header icons, menu item icons use `text-subtitle`).
- Input leading icons and placeholders: `text-helper`.
- Status icons take the status color (`success`, `danger-fg`…) only when the icon itself conveys the status (toast, alert).
- Never multicolor or gradient icons in product UI.

## Meaningful vs decorative

| Type | Example | Markup |
|---|---|---|
| Decorative (next to visible text) | Icon in a labeled button, card header icon | `aria-hidden="true"`, `focusable="false"` |
| Meaningful, standalone | Icon-only button (close, more, copy) | Accessible name on the control: `aria-label="Close"`; icon stays hidden |
| Status conveyed by icon | Error icon in a toast | The text states the status too; icon hidden |

Icon-only buttons need a tooltip on desktop with the same label, and a 40px (44px touch) hit area even when the visual is 32px.

## When to add an icon

- Add one when it speeds recognition: navigation items, common actions (copy, delete, download), file types, status.
- Do not add one to every heading, every KPI card or every list item. If removing it loses nothing, remove it.
- One icon per element at most. No icon pairs ("sparkle + rocket").

## Custom icons

- Only when Lucide has no icon with the right meaning (a product-specific concept).
- Draw on a 24 × 24 grid, 2px padding, 1.8 stroke, round caps and joins, `currentColor`, no fills unless the Lucide equivalent uses one.
- Keep one shared implementation; never copy SVG paths into feature code.
- Logos, flags, avatars and illustrations are not icons and follow their own assets.

## Categories: dots, not icons

- Categories, environments, tags and status use a 6px round dot plus a neutral text label (7px for the large status variant).
- Dot colors come from status roles for states, or from the data palette for categories in charts.
- Pulse the dot (opacity 0.2 → 1, 1.4s) only for in-progress states.

## Don't

- Emoji as icons (🚀 ✨ 📈 🔥 👋 ✅), in nav, headings, buttons, empty states or toasts.
- Mixing Lucide with Heroicons, Material, Font Awesome or filled variants in one screen.
- Colored circular backgrounds behind every icon ("icon in a purple blob").
- Sparkle icons to mean "AI".
- Oversized decorative icons (48px+) as filler in cards or empty states.
- Icons with different stroke weights side by side.
