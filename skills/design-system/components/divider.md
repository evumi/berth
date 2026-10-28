# Divider

A 1px line that separates groups inside one surface when whitespace alone is not enough.

## Anatomy

1. **Line**: 1px, full width (horizontal) or full height (vertical) of its container.
2. **Inset** (optional): horizontal margin so the line aligns with the content edge instead of the surface edge.
3. **Label** (optional, labelled divider only): short text centered between two lines, such as "or".

## Variants and sizes

| Variant | Size | Color | Spacing around | Use |
|---|---|---|---|---|
| Horizontal | 1px × 100% | `border-light` | 12px above and below inside cards; 16px between page sections | Between groups in a card, card footer, list rows |
| Horizontal, inset | 1px, inset 8px or 16px each side | `border-light` | 4px row in menus (line centered) | Menu groups, list rows that align with text |
| Vertical | 1px × 16–20px (or 100% of row) | `border-light` | 8px left and right | Between toolbar groups, between header meta items |
| Strong | 1px | `divider` | as above | Only where `border-light` disappears on a `fill` or `background-medium` area, or where a design explicitly asks for a stronger rule |
| Labelled ("or") | Two 1px lines, flex 1, 12px gap to label | `border` lines; label Description 12/16 `text-description` | 16–24px above and below | Between alternative sign-in or input methods |
| Section break | 1px | `border-light` | 24–32px | Between unrelated groups on a settings page |

Default to `border-light`. It matches card borders, so lines and edges read as one system. The opaque `divider` role is the exception.

## States

Dividers are not interactive and have no hover, focus, selected or disabled state. In dark theme the same role names resolve to their dark values; do not raise opacity by hand.

## Behavior

- Prefer spacing first. Add a divider only when two adjacent groups would otherwise read as one, or when a list has more than about five rows.
- Don't place a divider directly against a card edge: the card's border already separates. The last row of a list has no bottom divider.
- A card footer uses a top divider; a card header does not need one when the body starts with a clear title gap.
- Vertical dividers center on the row's cross axis and never exceed the row's text height by more than 4px.
- Dividers never animate.

## Accessibility

- A purely visual line is a CSS border or an element with `aria-hidden="true"`; screen readers don't need it.
- Use `<hr>` (implicit `role="separator"`) only between content sections that are semantically distinct. In menus use `role="separator"` on the divider row.
- Labelled dividers expose their text normally; the lines are decorative.

## Do / Don't

- Do use one divider style per surface.
- Do align inset dividers with the text column of the rows they separate.
- Do remove dividers that duplicate a border or a large gap.
- Don't use gradient or fading dividers, glowing lines or colored rules.
- Don't stack a divider and a 24px gap and a heading; pick one separator.
- Don't use dividers as decoration around a hero or page title.
- Don't draw a divider with `border` (the input role) in body content; it reads as a form control edge.
- Don't wrap divided groups in nested cards instead of dividers.

## Example

```html
<div class="card">
  <div class="group">…</div>
  <hr class="divider">
  <div class="group">…</div>
</div>

<div class="toolbar">
  <button class="icon-btn" aria-label="Bold">…</button>
  <span class="vdivider" aria-hidden="true"></span>
  <button class="icon-btn" aria-label="Insert link">…</button>
</div>

<div class="or" role="separator" aria-label="or"><span>or</span></div>

<style>
.divider { height: 1px; margin: 12px 0; border: 0; background: var(--border-light); }
.divider--inset { margin-inline: 16px; }
.vdivider { width: 1px; height: 16px; margin: 0 8px; background: var(--border-light); flex: none; }
.or { display: flex; align-items: center; gap: 12px; margin: 16px 0;
  font: 400 12px/16px var(--font-description); color: var(--text-description); }
.or::before, .or::after { content: ""; flex: 1; height: 1px; background: var(--border); }
</style>
```
