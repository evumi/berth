# Card and panel

Groups related content on its own surface so it reads as one unit above the page background.

## Anatomy

1. **Shell**: `surface` background, 1px `border-light`, `shadow-default`, 16px radius.
2. **Header** (optional): 48px minimum height. Optional 16px leading icon in `text-description`, title, optional trailing actions.
3. **Body**: caller content.
4. **Footer** (optional): actions or metadata, separated from the body by a 1px `border-light` top line.

Related containers:

- **Section panel**: a larger page-level region (a whole list, a settings group) on `surface`, 24px radius, 20px padding.
- **Recessed panel**: a quiet inset area *inside* a card (code sample, key-value block, preview). `fill-weak` background, `border-light`, no shadow, 12–16px radius.

## Variants and sizes

| Variant | Radius | Padding | Background / border | Shadow | Title style | Gap |
|---|---|---|---|---|---|---|
| Card | 16px | Header 12px 16px 0 (min-height 48px); body 12px 16px 16px; footer 12px 16px | `surface` / `border-light` | `shadow-default` | Head 5, 16/24, 500, `text-title` | 8px in header |
| Card, compact (< 768px) | 16px | Header 12px 12px 0; body 12px | same | same | Head 5 | 8px |
| Card with Head 4 title | 16px | Header 16px 16px 0; body 16px | same | same | Head 4, 18/26, 500 | 8px |
| Section panel | 24px (20px below 768px) | 20px (16px 12px below 768px) | `surface` / `border-light` | `shadow-default` | Head 3 or Head 5 | 16px between children |
| Recessed panel | 12px (small) / 16px | 12px | `fill-weak` / `border-light` | none | Body 14/20, 500 | 8px |
| Interactive card | 16px | as Card | as Card | `shadow-default` | as Card | as Card |
| Stat tile | 16px | 14px 16px | as Card | `shadow-default` | Label Body 14/20 500 `text-subtitle`; value Head 3 20/28 | 4px |

- Header icon: 16px Lucide, stroke 1.8, `text-description`. Header actions: 32px tertiary icon buttons, 4px apart, pushed right.
- Supporting copy in a card: Description 14/20 Lato, `text-description`. Reading content: Description 16/24, `text-body`.
- Nested controls keep their own typography. The card does not set a font for its whole body.

## States

| Part | Default | Hover (interactive only) | Focus-visible | Selected | Disabled |
|---|---|---|---|---|---|
| Shell background | `surface` | `fill-weak` layered over `surface` | `surface` + focus ring | `surface`, border `primary` 1px | `surface`, content `text-disabled` |
| Border | `border-light` | `border` | `border-light` | `primary` | `border-light` |
| Title | `text-title` | `text-title` | `text-title` | `text-title` | `text-disabled` |
| Icon | `text-description` | `text-subtitle` | — | `text-title` | `text-disabled` |
| Danger card (rare) | border `danger-border` | — | — | — | — |

Use the danger card only for a destructive-zone section ("Delete project"). The background stays `surface`.

## Behavior

- Cards fill the width they are given. Height follows content; in a grid, rows align with `align-items: start` unless equal heights carry meaning.
- An interactive card is a single link or button: wrap it in `<a>` or put a stretched link on the title. No nested interactive elements, except trailing actions placed above the stretched link (`position: relative; z-index: 1`).
- Long titles truncate on one line in the header; body text wraps. Set `min-width: 0` on the shell so grid children can shrink.
- Overflowing content (tables, code) scrolls inside the body with `overflow-x: auto`; the card never causes page-level horizontal scroll.
- Hover transition: background 100ms ease-out. No lift, no scale, no shadow growth.

## Accessibility

- Use `<section aria-labelledby>` when the card is a landmark-worthy region, otherwise a `<div>` with a heading element (`h2`–`h4`) matching the page outline.
- Decorative header icons get `aria-hidden="true"`.
- An interactive card has one accessible name (the title). Icon-only header actions need `aria-label`.

## Do / Don't

- Do separate layers by lightness and a 1px `border-light`, nothing else.
- Do group inside a card with spacing or a divider first; use a recessed panel only when content is a distinct object (code, preview).
- Do give every card a factual title: "Usage this month", "API keys".
- Don't nest a card in a card. A bordered, shadowed box inside another is the most common AI-slop tell.
- Don't use glass, blur, gradients, glow, colored shadows or tinted card backgrounds for emphasis.
- Don't put an emoji or a colorful icon tile in the header; a 16px muted Lucide icon or none.
- Don't use ALL CAPS eyebrow labels with wide tracking above titles.
- Don't title cards with greetings ("Welcome back, Alex!") or hype ("Your AI insights").
- Don't fill an empty card with a decorative chart or sparkline that has no axes or values.
- Don't put colored count pills in the header; write the count as plain `text-description` text.

## Example

```html
<section class="card" aria-labelledby="keys-title">
  <header class="card__head">
    <svg class="card__icon" aria-hidden="true"><!-- lucide key-round --></svg>
    <h3 id="keys-title" class="card__title">API keys</h3>
    <span class="card__count">3</span>
    <div class="card__actions">
      <button class="icon-btn" aria-label="Create key"><!-- lucide plus --></button>
    </div>
  </header>
  <div class="card__body">…</div>
  <footer class="card__foot">Keys expire after 90 days.</footer>
</section>

<style>
.card { background: var(--surface); border: 1px solid var(--border-light);
  border-radius: 16px; box-shadow: var(--shadow-default); min-width: 0; }
.card__head { display: flex; align-items: center; gap: 8px; min-height: 48px; padding: 12px 16px 0; }
.card__icon { width: 16px; height: 16px; color: var(--text-description); }
.card__title { margin: 0; font: 500 16px/24px var(--font-heading); color: var(--text-title); }
.card__count { font: 400 14px/20px var(--font-description); color: var(--text-description);
  font-variant-numeric: tabular-nums; }
.card__actions { margin-left: auto; display: flex; gap: 4px; }
.card__body { padding: 12px 16px 16px; }
.card__foot { padding: 12px 16px; border-top: 1px solid var(--border-light);
  font: 400 14px/20px var(--font-description); color: var(--text-description); }
.panel { background: var(--fill-weak); border: 1px solid var(--border-light);
  border-radius: 12px; padding: 12px; }
</style>
```
