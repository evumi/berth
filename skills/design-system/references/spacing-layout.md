# Spacing and layout

Purpose: the spacing scale, grouping rules, page shell, workspace patterns, grids, density and scroll ownership.

## Spacing scale

Base unit 4px. Use only these steps.

| Token | px | Typical use |
|---|---|---|
| 1 | 4 | Icon to label inside a button, label to control to caption in a field |
| 2 | 8 | Between chips, buttons in a group, items in a toolbar |
| 3 | 12 | Grid gap between cards, page gutter on mobile, card body padding on mobile |
| 4 | 16 | Card padding, gap between rows of controls, mobile side gutter on standalone pages |
| 5 | 20 | Field list gap in forms, section padding |
| 6 | 24 | Gap between sections inside a page |
| 8 | 32 | Page top padding, gap between major regions |
| 12 | 48 | Empty-state vertical padding, large section breaks |
| 16–24 | 64–96 | Marketing sections only |

Odd values (2, 6, 10, 14px) exist only inside components to optically align text (for example a 10px chip padding). Never use them between components.

## Grouping

- Same-level siblings share one gap. Three cards in a row are all 12px apart, not 12/16/12.
- Gaps inside a group are smaller than gaps between groups: label→control 4px, field→field 20px, form section→section 32px.
- Group with whitespace first, then a `border-light` divider, and only then a container. Each level of boxing must be justified.
- Align to one left edge per region. Titles, body text and table first columns share it.
- Do not pad to fill. If a card has little content, it is short.

## Radius

| Radius | Use |
|---|---|
| 4–6px | Inline code, keyboard hints, tiny focus outlines |
| 8px | Tooltips, small controls |
| 12px | Menus and menu items, alerts, code blocks, row hover |
| 16px | Cards, dialogs |
| 20–24px | Large panels, workspace surfaces, toasts, mobile sections |
| pill | Buttons, inputs, chips, badges, status, segmented controls, table header |

## Page shell

| Region | Spec |
|---|---|
| Sidebar | 224px wide, sticky, full viewport height (`100dvh`), background = page `background`, its own scroller; collapses to a 64px icon rail between 768 and 1279px if needed |
| Top bar | 56px high, sticky at top, `background` (opaque), holds breadcrumb or page title and page actions; z-index above content |
| Main | `grid-template-columns: 224px minmax(0, 1fr)`; content padding 0 12px 12px on desktop, 0 8px 8px on mobile |
| Content width | Tables, lists and workspaces fill the width up to 1280px (1440px for data-heavy pages). Forms and settings max 640–720px. Reading text max 720px. Center the column. |
| Detail pages | Main column `minmax(0, 1fr)` plus a 320–360px side column, 12px gap |

Use `minmax(0, 1fr)` and `min-width: 0` on flex and grid children so long content shrinks instead of pushing the page wider.

## Two workspace families

**Card-based workspace.** One large surface card sits in the shell: `surface` or `fill-weak`, `border-light`, default shadow, 24px radius. It may have a header row (tabs, filters or a custom title bar) and a body. The page provides the content; the card provides structure. Use it for tools and list pages.

**Custom layout.** Content sits directly on `background` with its own composition (a landing page, a settings page with sections, an auth page). Use it when a single card would just be a frame around everything.

Pick one per page. Do not remove the workspace card's border and shadow per page to fake a custom layout, and do not wrap a custom layout in a card for "polish".

## Cards

- Card: `surface`, 1px `border-light`, default shadow, 16px radius.
- Header min 48px, padding 14px 16px 0, title Head 5 (or 15/22), optional 16px icon in `text-description`, actions right-aligned.
- Body padding 12px 16px 16px. Footer padding 10px 16px with a top `border-light`.
- No cards inside cards. Inside a card, use a `fill-weak` panel (16px radius, 12px padding) or a divider.

## Grids

- Summary strips: `repeat(3, minmax(0, 1fr))` or `repeat(4, …)`, 12px gap. More than four KPIs means some are not key.
- Card grids: `repeat(auto-fill, minmax(240px, 1fr))`, 12px gap.
- Forms: one column by default. Two columns only for short paired fields (first and last name, start and end date).
- Inline add forms: proportional columns (`1.3fr 1fr 168px auto`), collapsing to 2 then 1 columns.

## Density

| Element | Default | Compact |
|---|---|---|
| Table row | 52px | 44px |
| Table header | 36px | 32px |
| Button | 40px | 32px (24px for inline row actions) |
| Input | 40px | 36 or 32px |
| Menu item | 36px min | 32px |
| Tabs rail | 44px | 40px |

Choose one density per page. Mixing 52px rows with 32px buttons in the same table is fine; mixing two row heights is not.

## Scroll ownership

- Exactly one scroller per axis per region. The page scrolls, or the workspace body scrolls, never both.
- Sidebars scroll independently. Tables with many columns scroll horizontally inside their wrapper (`overflow-x: auto; overscroll-behavior-x: contain`), never the page.
- Fixed controls (search, filters, sort) sit outside the results scroller so they stay reachable.
- In a contained layout, the column is `display: flex; flex-direction: column; min-height: 0`, the header keeps its height and the body gets `flex: 1; min-height: 0; overflow: auto`.

## Sticky headers and footers

- Sticky top bar: opaque `background`, no blur, no shadow at rest; add a `border-light` bottom line only once content scrolls under it.
- Anchored links need `scroll-margin-top` equal to the top bar height (56px + 8px).
- Sticky table headers use the table header background so rows don't show through.
- Sticky action footers (forms, drawers): `surface`, top `border-light`, padding 12px 16px, plus `env(safe-area-inset-bottom)` on mobile.

## Don't

- Arbitrary spacing (13px, 18px, 22px, 30px) or a different gap for every sibling.
- Huge padding (48px+) inside product cards to look "premium".
- Hero banners on dashboards ("Welcome back" panels taking half the fold).
- Card in card in card, each with its own shadow.
- Full-bleed content with no max width on a 2560px screen.
- Content hidden under a sticky bar, or two nested scrollbars.
