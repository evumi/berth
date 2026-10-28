# Components

Contracts for shared UI components. Each file follows the same template: purpose, anatomy, variants and sizes, states, behavior, accessibility, do / don't, and a minimal markup example. Read the global rules below first; a component file only adds what is specific to it.

## Index

### Actions and inputs

| File | Component |
|---|---|
| [button.md](button.md) | Pill buttons: primary, secondary, tertiary, outline, danger, icon-only; 24–48px heights |
| [link-text-button.md](link-text-button.md) | Inline links, quiet links and text-only buttons inside copy or rows |
| [input.md](input.md) | Single-line text input with icon slots, sizes 32/36/40 |
| [textarea.md](textarea.md) | Multi-line input, auto-grow limits, character count |
| [select.md](select.md) | Value picker for forms and filters, single and multiple |
| [form-field.md](form-field.md) | Label, control, helper and error text; field spacing and validation timing |
| [switch.md](switch.md) | On/off toggle that applies immediately |
| [radio-checkbox.md](radio-checkbox.md) | Radio groups and checkboxes, including indeterminate |
| [segmented-control.md](segmented-control.md) | 2–5 mutually exclusive options that filter or switch a view in place |
| [chip-tag.md](chip-tag.md) | Neutral chips for categories, repos, IDs; filter chips; dashed fallback chips |
| [status-badge.md](status-badge.md) | Status dot + neutral label, and tinted attention badges |

### Containers and structure

| File | Component |
|---|---|
| [card-panel.md](card-panel.md) | Card, section panel and recessed panel; header, body, footer |
| [divider.md](divider.md) | Horizontal and vertical 1px separators, labelled "or" divider |
| [table-list.md](table-list.md) | Data tables and list rows: header, row heights, selection, sorting, pagination, responsive collapse |
| [accordion.md](accordion.md) | Expandable rows for FAQs, settings groups and details |
| [tabs.md](tabs.md) | Underline navigation tabs, pill section tabs and fill tabs |
| [sidebar-navigation.md](sidebar-navigation.md) | App shell: 224px sidebar, icon rail, mobile drawer, top bar, breadcrumbs |

### Overlays

| File | Component |
|---|---|
| [dropdown-menu.md](dropdown-menu.md) | Action menu anchored to a trigger |
| [tooltip.md](tooltip.md) | Short non-interactive label or hint on hover or focus |
| [modal.md](modal.md) | Standard modal dialog; mobile bottom sheet |
| [confirmation-dialog.md](confirmation-dialog.md) | Confirm or cancel an action; destructive and typed confirmation |
| [drawer.md](drawer.md) | Edge-attached side sheet and mobile bottom drawer |
| [toast.md](toast.md) | Transient feedback at bottom center |

### Feedback

| File | Component |
|---|---|
| [alert.md](alert.md) | Persistent inline alert, page banner and short status message, in five tones |
| [empty-loading-error.md](empty-loading-error.md) | Empty, no-results, skeleton, spinner, error and permission states |

## Global component rules

### 1. Token-only styling

- Components consume semantic roles only (see SKILL.md): `background`, `surface`, `fill-*`, `border-light`, `border`, `text-*`, `primary`, `focus`, status `-bg` / `-border` / `-fg`, plus `divider`, `input-border`, `text-disabled`, `text-invert`, `overlay`, `on-primary`, `primary-hover` / `-pressed`, `secondary-hover`, `tertiary-hover` / `-pressed`, `danger-hover` / `-pressed`, `shadow-default` / `-card` / `-popover` / `-modal`.
- No hex, rgb or palette names in a component. No `dark:` branches: the same role names resolve per theme.
- Examples in these files write roles as CSS variables (`var(--surface)`, `var(--text-title)`) and assume three font variables: `--font-heading` and `--font-body` (Onest), `--font-description` (Lato), `--font-code` (Geist Mono). Map them onto the project's existing tokens if it has them.

### 2. One primary action per view

A page, card, modal or drawer has at most one `primary` button. Everything else is secondary, tertiary or a link. A destructive confirm replaces the primary in its dialog; it never sits next to another primary.

### 3. States every interactive component defines

| State | Rule |
|---|---|
| Default | Resting tokens from the component file |
| Hover | One step stronger fill or text (`fill-weak` → `fill`, `text-subtitle` → `text-title`); 100ms ease-out |
| Pressed | `-pressed` role or one more fill step; no scale above 0.98, no bounce |
| Focus-visible | The shared focus ring (below); never removed without a replacement |
| Disabled | `text-disabled`, transparent or `fill-weak` background, `cursor: default`, no hover change; keep native `disabled` |
| Loading | Keep the component's width and accessible name, show a 16px spinner, set `aria-busy="true"`, block repeat activation |
| Error / invalid | `danger-fg` text and `danger` border on the control plus a text message; color is never the only signal |
| Selected / current | `fill` background and `text-title`, or `primary` for the strongest selection; expose `aria-selected`, `aria-current` or `aria-checked` |

Non-interactive containers (card, alert, divider) have no hover or focus state unless the whole thing is a link.

### 4. Focus ring

`box-shadow: 0 0 0 2px var(--background), 0 0 0 4px var(--focus);` on `:focus-visible` only. The ring follows the element's radius. Inside a surface that is not `background`, the gap color is that surface. Menu items and listbox options show focus with their highlight fill instead of a ring.

### 5. Sizing scale

| Token | Height | Use |
|---|---|---|
| 24 | 24px | Inline actions inside chips, dense tables |
| 32 | 32px | Small buttons, toolbar controls, icon buttons in rows and headers, close buttons |
| 36 | 36px | Menu items, sidebar items, top bar controls |
| 40 | 40px | Default buttons, inputs, selects, segmented controls |
| 48 | 48px | Tab rows, card headers, table rows, large buttons |

Icons: 12px in chips and badges, 16px in rows, buttons and menus, 18px in toasts and 40px buttons, 20–24px in empty states. Touch targets are at least 40×40px on touch devices, even when the visible control is 32px.

### 6. Portals and z-index order

Floating surfaces render in a portal at the end of `body` (or the native top layer through `popover` / `<dialog>`), so a parent's `overflow` or theme scope never clips or restyles them. Each surface sets its own background, border, text color and shadow.

| Layer | z-index | Surfaces |
|---|---|---|
| Content | 0–10 | Page content, sticky table headers (10) |
| App chrome | 30 | Sticky top bar, sidebar |
| Overlay + modal | 50 | Backdrop, modal, confirmation dialog, drawer |
| Popover | 60 | Dropdown menu, select listbox, popover; sits above modals so menus inside dialogs work |
| Toast | 70 | Toast host |
| Tooltip | 80 | Tooltip |

A surface opened from inside another surface takes the next layer above its parent. Callers never lower a component's layer.

### 7. Composition rules

- **No nested cards.** Inside a card, group with whitespace, a `border-light` divider or a recessed `fill-weak` panel without shadow. Never a second bordered, shadowed card.
- **Caller owns layout, component owns internals.** The caller sets width, margin, grid placement and visibility. The component owns its padding, radius, typography, icon size, colors, states and focus treatment. Don't override internals with one-off classes; add a documented variant instead.
- Same-level siblings share one gap; gaps inside a group are smaller than gaps between groups.
- Every component is checked in light and dark, at 360px and desktop widths, with long and localized text.
- Text truncates with an ellipsis only where the full value is available elsewhere (tooltip, detail page). Errors and IDs wrap instead of truncating.
