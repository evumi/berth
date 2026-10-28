# Responsive

Purpose: breakpoints and the rules for adapting layouts, overlays and controls to narrow, short and touch viewports.

## Principle

Mobile is a different composition, not a scaled-down desktop. Stack in task order, keep controls reachable, keep text readable, and never scroll the page sideways.

## Breakpoints

Mobile-first. Use min-width queries and keep ranges non-overlapping (767 / 768).

| Name | Min width | Typical changes |
|---|---|---|
| base | 0 | One column, drawer navigation, 12–16px gutters |
| sm | 640px | Standalone pages get side art; header padding 32px |
| md | 768px | Sidebar appears; dialogs instead of bottom drawers; tables show headers |
| lg | 1024px | Two-column detail pages; split auth layout |
| xl | 1280px | Full sidebar labels instead of icon rail; content hits its max width |
| 2xl | 1536px | Extra table columns (author, updated) can return |

Always test at 360, 390, 768, 1024, 1280 and 1440px wide, plus 767/768/769 around the main boundary.

## Gutters and widths

- App pages: 8–12px side padding on mobile, 12px on desktop inside the shell.
- Standalone pages (auth, status, empty landing): 16px side gutter on mobile, 32px from 640px.
- Content width on mobile = 100% − 2 × gutter. Do not set fixed pixel widths on content blocks.
- Use `100dvh`, not `100vh`, for full-height layouts so mobile browser bars don't cut content.

## Navigation and overlays

| Desktop | Mobile (< 768px) |
|---|---|
| Sticky 224px sidebar | Off-canvas drawer, 280px wide, max 85vw, modal shadow, opened from a menu button in the top bar |
| Breadcrumbs in the top bar | Hidden; show product mark and current page title |
| Popover menus and selects | Bottom drawer (sheet) with a handle, 16px padding, full-width items 44px high |
| Centered dialog (480px) | Bottom drawer or full-width dialog with 16px margin; actions full width, stacked or 50/50 |
| Tooltip on hover | Not available; put the information inline or behind a tap target |
| Toasts at bottom 48px | Bottom 24px, max width 100vw − 32px |

Short landscape heights (under 500px) also use the drawer pattern, and drawers cap at `calc(100dvh - 32px)` with their own scroller.

## What collapses and stacks

- Multi-column grids → one column in task order. Use `order` or a flattened grid so the most important block comes first, not whatever was on the left.
- Summary strips of 3–4 KPIs → horizontal snap rail (`scroll-snap-type: x mandatory`) or 2 × 2 grid. Cards keep a fixed width (240–272px) in rails; never squeeze them.
- Toolbars: search goes full width on its own row first; filter chips become one horizontally scrollable row that bleeds to the screen edge (negative margin = gutter).
- Page header actions go full width below the title; secondary actions move into an overflow menu.
- Tables → stacked rows: hide the header, render each row as a two-column grid (primary text left, status top-right, secondary info below). Drop low-value columns (author, updated) first.
- Forms: one column; paired fields stack; submit button full width.
- Headings: wrap first; step down one style (Head 2 24/32 → Head 3 20/28; Display 36/44 → 30/38) only if wrapping is still dense.

## Touch and safe areas

- Touch targets ≥ 44 × 44px on touch devices (40px minimum where layout is dense; pad the hit area with a pseudo-element, not by growing the visual).
- 8px minimum between adjacent targets.
- Respect `env(safe-area-inset-*)`: bottom padding on sticky footers, drawers and toast hosts, side insets in landscape.
- Inputs at 16px font size on iOS or the browser zooms on focus. Either use 16px text in mobile inputs or set the viewport accordingly; never block zoom.
- No hover-only affordances. Row actions that appear on hover on desktop are always visible (or in a menu) on touch.

## No horizontal scroll

- The page must never scroll sideways at 360px. Intentional rails and wide tables scroll inside their own container.
- Common culprits: fixed widths, long unbroken strings (IDs, URLs, emails) without `overflow-wrap: anywhere`, grid children without `min-width: 0`, `100vw` widths that include the scrollbar, negative margins without matching padding.
- Check with `document.documentElement.scrollWidth <= innerWidth` at every test width.

## State preservation

- Resizing or rotating keeps input, selection, scroll position, open panels and drafts.
- One measurement decides a layout; do not compute width and height from different sources.

## Don't

- Desktop layout shrunk to 0.5 scale or simply hidden on mobile ("best viewed on desktop").
- Popovers that open off-screen on mobile, or dropdowns taller than the viewport.
- Shrinking body text below 14px (or labels below 12px) to fit.
- Sticky header plus sticky filter bar plus sticky footer eating half a phone screen.
- Fixed bottom bars without safe-area padding.
- Carousels with auto-advance.
