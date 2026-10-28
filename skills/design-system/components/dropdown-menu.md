# Dropdown menu

A temporary list of actions revealed from a trigger, for secondary or less frequent commands.

Menus perform commands, open closely related destinations or apply a lightweight setting. Choosing a form value is a select (select.md); filtering a list is a select or filter chips; right-click menus are context menus with the same visual contract.

## Anatomy

1. **Trigger**: caller-owned button (often a 32px tertiary icon button "More actions", or a labelled button with a chevron).
2. **Shell**: floating surface with 4px padding and a 2px gap between rows.
3. **Group label** (optional): short text naming the following items.
4. **Item**: optional 16px leading icon in a 20px slot, label, optional description, optional trailing slot (shortcut, check, submenu chevron).
5. **Separator**: inset 1px line between groups.
6. **Submenu** (rare): same shell, opens to the side.

## Variants and sizes

| Part | Size | Padding | Radius | Typography | Colors | Shadow |
|---|---|---|---|---|---|---|
| Shell | min 200px, max 320px; height content-driven, max available viewport height | 4px; 2px row gap | 12px | — | `surface-medium`, 0.5px `border-light` | `shadow-popover` |
| Item | min-height 36px, full width | 8px | 8px | Body 14/20, 400 | `text-title`; icon `text-subtitle` | — |
| Item with description | auto | 8px; 2px label-to-description | 8px | label Body 14/20; description Description 12/16 | description `text-description` | — |
| Leading icon | 16px in 20px slot | 8px gap to label | — | — | `currentColor` | — |
| Trailing slot | 20px min | pushed right, 8px gap | — | shortcut Description 12/16 or Code 12/16 | `text-description` | — |
| Group label | 24px | 6px 8px 2px | — | Body 12/16, 500 | `text-description` | — |
| Separator | 4px row, 1px line | 0 8px inset | — | — | `border-light` | — |
| Account / header block | auto | 0 8px 8px | — | name Body 14/20 500, meta Description 12/16 | `text-title` / `text-description` | — |

Width: use the trigger's width when the menu is a direct list under a wide trigger; otherwise size to content within 200–320px.

## States

| Item | Background | Label | Icon | Description |
|---|---|---|---|---|
| Default | transparent | `text-title` | `text-subtitle` | `text-description` |
| Highlighted (hover or keyboard) | `fill-weak` | `text-title` | `text-title` | `text-description` |
| Pressed | `fill-weak` | `text-title` | `text-title` | `text-description` |
| Checked / current | `fill-weak` + 16px check in trailing slot | `text-title` (weight unchanged) | `text-title` | `text-description` |
| Disabled | transparent | `text-disabled` | `text-disabled` | `text-disabled` |
| Destructive | transparent | `danger-fg` | `danger-fg` | `text-description` |
| Destructive highlighted | `danger-bg` | `danger-fg` | `danger-fg` | `text-description` |
| Destructive disabled | transparent | `text-disabled` | `text-disabled` | `text-disabled` |

Items show focus with the highlight fill, not a focus ring. The trigger keeps the standard ring.

## Behavior

- **Open**: click, Enter, Space or Down Arrow on the trigger. Focus moves to the first enabled item (Up Arrow opens on the last).
- **Keyboard**: Up / Down move and wrap; Home / End; typing a letter jumps to the next matching item; Enter / Space activate; Right opens a submenu, Left closes it; Escape closes and returns focus to the trigger; Tab closes the menu and moves on.
- **Dismissal**: selecting an item, Escape, clicking outside, or scrolling the page closes the menu. Checkbox-style items may keep it open.
- **Placement**: below the trigger, aligned to its start or end edge, 4–6px offset; flips above when space runs out; never leaves the viewport (8px margin).
- **Overflow**: long labels truncate before the trailing slot; a tall menu scrolls inside the shell with the separator and label rows scrolling too.
- **Layer**: portal, z-index 60 (above modals). A dialog opened from a menu item closes the menu first and returns focus to the trigger when the dialog closes.
- **Motion**: enter 200ms ease-out, opacity 0→1 and scale 0.95→1 from the trigger side, translate 4px; exit 150ms ease-in. No motion with reduced-motion.
- **Mobile** (< 768px): present the same items in a bottom drawer (drawer.md), keeping labels, groups and destructive styling.
- Destructive items go last, after a separator, and open a confirmation dialog when the result can't be undone.

## Accessibility

- Trigger: `aria-haspopup="menu"`, `aria-expanded`, `aria-controls`. Icon-only triggers have `aria-label` ("More actions for production-api").
- Shell: `role="menu"` with `aria-label` or `aria-labelledby`. Items: `role="menuitem"`, `menuitemcheckbox` or `menuitemradio` with `aria-checked`. Separators: `role="separator"`. Disabled: `aria-disabled="true"`.
- Group labels are `role="presentation"` text or the `aria-label` of a `role="group"`.
- Roving focus: only the highlighted item is focusable.

## Do / Don't

- Do use verb-first labels: "Rename", "Copy link", "Delete…" (ellipsis when a dialog follows).
- Do keep a frequently used or primary action visible outside the menu.
- Do keep menus short: up to about 8 items, grouped.
- Don't use emoji or multicolor icons for items; 16px Lucide or none, consistent within a menu.
- Don't use glass/blur shells, glow or colored shadows.
- Don't put inputs, filters, multi-step flows or long explanations in a menu.
- Don't use ALL CAPS group labels.
- Don't hide the only path to a destructive action in hover-only UI.

## Example

```html
<button class="icon-btn" popovertarget="row-menu" aria-haspopup="menu" aria-label="More actions for api">…</button>
<div id="row-menu" popover class="menu" role="menu" aria-label="Actions for api">
  <div class="menu__label">api</div>
  <button class="menu__item" role="menuitem"><svg aria-hidden="true">…</svg>Rename</button>
  <button class="menu__item" role="menuitem"><svg aria-hidden="true">…</svg>Copy link
    <span class="menu__hint">⌘C</span></button>
  <div class="menu__sep" role="separator"></div>
  <button class="menu__item menu__item--danger" role="menuitem"><svg aria-hidden="true">…</svg>Delete…</button>
</div>

<style>
.menu { margin: 0; inset: auto; min-width: 200px; max-width: 320px; padding: 4px; border: 0;
  border-radius: 12px; background: var(--surface-medium); color: var(--text-title);
  box-shadow: var(--shadow-popover), 0 0 0 0.5px var(--border-light); }
.menu:popover-open { display: flex; flex-direction: column; gap: 2px; animation: menu-in 200ms ease-out; }
.menu__label { padding: 6px 8px 2px; font: 500 12px/16px var(--font-body); color: var(--text-description); }
.menu__item { display: flex; align-items: center; gap: 8px; min-height: 36px; padding: 8px; border: 0;
  border-radius: 8px; background: none; text-align: left; cursor: pointer;
  font: 400 14px/20px var(--font-body); color: var(--text-title); }
.menu__item svg { width: 16px; height: 16px; color: var(--text-subtitle); }
.menu__item:is(:hover, :focus-visible) { outline: none; background: var(--fill-weak); }
.menu__item:disabled { color: var(--text-disabled); background: none; cursor: default; }
.menu__item--danger, .menu__item--danger svg { color: var(--danger-fg); }
.menu__item--danger:is(:hover, :focus-visible) { background: var(--danger-bg); }
.menu__hint { margin-left: auto; font: 400 12px/16px var(--font-description); color: var(--text-description); }
.menu__sep { height: 1px; margin: 1.5px 8px; background: var(--border-light); }
@keyframes menu-in { from { opacity: 0; transform: scale(.95) translateY(-4px); } }
</style>
```
