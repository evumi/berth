# Tabs

Switches between sibling views of the same object or page without leaving the context.

Choose by behavior: tabs swap panels or routes. A control that filters one list by value is a segmented control or filter chips (see segmented-control.md, chip-tag.md), even if it looks similar.

## Anatomy

1. **Tab list**: a row of triggers; scrolls horizontally when it overflows.
2. **Trigger**: label, optional 16px leading icon, optional count in `text-description`.
3. **Indicator**: underline (navigation tabs) or filled pill (section tabs).
4. **Panel**: the content for the selected trigger.

## Variants and sizes

| Variant | Row height | Trigger padding | Gap | Typography | Indicator | Container |
|---|---|---|---|---|---|---|
| Underline (navigation) | 48px (44px dense) | 0 2px | 24px (20px below 768px) | Body 16/24, 500 (15/24 dense) | 20×2px bar, `primary`, 2px radius, centered under label, overlapping the 1px row border | Transparent; 1px `border-light` bottom on the row |
| Pill (section) | 40px group, 32px triggers | 0 12px | 4px, group padding 4px | Body 14/20, 500 | Selected trigger `fill` background | `fill-weak` group, pill radius |
| Fill (compact panels, code languages) | 36px triggers | 8px 12px | 12px | Body 14/20, 500 | Selected trigger `fill` background | Transparent |
| Vertical (settings) | 36px items | 8px 12px | 2px | Body 14/20, 500 | Selected item `fill`; optional 2px `primary` bar on the leading edge | Transparent, 200–240px column |

- Count after a label: Body 12/16, 500, `text-description`, `tabular-nums`, 6px after the label. Plain number, no pill.
- Leading icon: 16px, `currentColor`, 6px gap.
- Underline tabs as a page or card header: 8px vertical and 20px horizontal padding around the 48px row (64px total).

## States

| Part | Default | Hover | Pressed | Focus-visible | Selected | Disabled |
|---|---|---|---|---|---|---|
| Underline label | `text-description` | `text-title` | `text-title` | focus ring around trigger | `text-title` + indicator | `text-disabled` |
| Pill / fill label | `text-subtitle` (fill: `text-description`) | `text-title`, background `fill-weak` | background `fill-medium` | ring | `text-title` on `fill` | `text-disabled`, no hover |
| Vertical item | `text-subtitle` | `text-title` on `fill-weak` | `fill-medium` | ring | `text-title` on `fill` | `text-disabled` |
| Count | `text-description` | same | same | — | same | `text-disabled` |

Selected labels do not change weight; only color and indicator change, so widths stay stable.

## Behavior

- **Keyboard**: Tab moves into the list onto the selected trigger; Left / Right (Up / Down for vertical) move between triggers; Home / End jump to the ends. Automatic activation (select on arrow) for cheap panels; manual activation (Enter / Space) when panels load data.
- Disabled triggers are skipped by arrow keys and cannot activate.
- **Route tabs**: when each tab is a URL, render links with `aria-current="page"`; browser back/forward must work and each tab keeps its scroll position.
- **Motion**: the underline slides between triggers in 200ms ease-in-out on pointer selection only. Initial render, keyboard and programmatic changes are immediate. Panels swap without fades longer than 150ms. Respect `prefers-reduced-motion`.
- **Overflow**: the list scrolls horizontally with the scrollbar hidden; the selected trigger scrolls into view. Never wrap tabs onto two lines.
- Panels that hold media or polling work pause it when hidden.
- Keep 2–7 tabs. More than 7 means the content needs navigation, not tabs.

## Accessibility

- In-page tabs: `role="tablist"` (with `aria-label`), `role="tab"` with `aria-selected` and `aria-controls`, `role="tabpanel"` with `aria-labelledby` and `tabindex="0"` when the panel has no focusable content. Roving `tabindex` (selected = 0, others = -1).
- Route tabs: a `<nav aria-label>` with links; don't apply tab roles to links.
- Counts are read as part of the name ("Failed 3"); add a visually hidden word if the number alone is ambiguous.

## Do / Don't

- Do label tabs with nouns: "Overview", "Logs", "Settings".
- Do keep one tab style per level: underline for page sections, pill or fill inside a card.
- Don't use colored count pills or red badges on tabs; plain numbers, and a 6px status dot only for a real alert.
- Don't use emoji, ALL CAPS labels or gradient indicators.
- Don't add glow or a shadowed floating "glass" pill behind the selected tab.
- Don't use tabs as a filter for one list or as step navigation in a wizard.
- Don't nest underline tabs inside underline tabs.

## Example

```html
<div class="tabs" role="tablist" aria-label="Project">
  <button class="tab" role="tab" id="t-ov" aria-selected="true" aria-controls="p-ov">Overview</button>
  <button class="tab" role="tab" id="t-logs" aria-selected="false" aria-controls="p-logs" tabindex="-1">
    Logs <span class="tab__n">128</span>
  </button>
  <button class="tab" role="tab" aria-selected="false" tabindex="-1" disabled>Billing</button>
</div>
<div class="panel" role="tabpanel" id="p-ov" aria-labelledby="t-ov" tabindex="0">…</div>

<style>
.tabs { display: flex; gap: 24px; height: 48px; border-bottom: 1px solid var(--border-light);
  overflow-x: auto; scrollbar-width: none; }
.tab { position: relative; display: inline-flex; align-items: center; gap: 6px; flex: none;
  padding: 0 2px; border: 0; background: none; cursor: pointer;
  font: 500 16px/24px var(--font-body); color: var(--text-description); transition: color 100ms ease-out; }
.tab:hover { color: var(--text-title); }
.tab[aria-selected="true"] { color: var(--text-title); }
.tab[aria-selected="true"]::after { content: ""; position: absolute; left: 50%; bottom: -1px;
  width: 20px; height: 2px; margin-left: -10px; border-radius: 2px; background: var(--primary); }
.tab:disabled { color: var(--text-disabled); cursor: default; }
.tab:focus-visible { outline: none; border-radius: 8px;
  box-shadow: 0 0 0 2px var(--background), 0 0 0 4px var(--focus); }
.tab__n { font: 500 12px/16px var(--font-body); color: var(--text-description); font-variant-numeric: tabular-nums; }

.pills { display: inline-flex; gap: 4px; padding: 4px; border-radius: 9999px; background: var(--fill-weak); }
.pill { height: 32px; padding: 0 12px; border: 0; border-radius: 9999px; background: none;
  font: 500 14px/20px var(--font-body); color: var(--text-subtitle); }
.pill:hover { background: var(--fill-weak); color: var(--text-title); }
.pill[aria-selected="true"] { background: var(--fill); color: var(--text-title); }
</style>
```
