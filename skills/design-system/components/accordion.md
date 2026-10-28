# Accordion

A vertical list of headers that each expand to reveal related content, used for FAQs, grouped settings and optional details.

## Anatomy

1. **List**: stacked items, no outer card required.
2. **Item**: one header row plus one content region; 1px bottom divider.
3. **Trigger**: full-width button with the title, optional metadata, and a 16px chevron at the end.
4. **Content**: the revealed region.

## Variants and sizes

| Variant | Trigger padding | Title style | Content padding | Divider | Chevron |
|---|---|---|---|---|---|
| Default (FAQ, page level) | 16px 0 | Head 4, 18/26, 500, `text-title` | 0 0 16px | 1px `border-light` per item | 16px, `text-description` |
| Compact (in cards, settings) | 12px 0 | Body 14/20 or Head 5 16/24, 500 | 0 0 12px | 1px `border-light` | 16px |
| Disclosure (single "Show details") | 4px 0, inline | Body 13–14/20, 500, `text-subtitle` | 8px 0 0 | none | 14px, before or after label |
| Inset (inside a card body) | 12px 16px | Body 14/20, 500 | 0 16px 12px | 1px `border-light`, inset 16px | 16px |

| Part | Spec |
|---|---|
| Trigger gap | 12px between title column and chevron; metadata Description 14/20 `text-description` right-aligned before the chevron |
| Content text | Description 16/24 `text-body` for reading (FAQ); Description 14/20 for compact; nested fields and buttons keep their own styles |
| Gap inside content | 8px between paragraphs, 16px between fields |
| Min trigger height | 48px default, 44px compact (touch target) |

## States

| Part | Default | Hover | Pressed | Focus-visible | Expanded | Disabled |
|---|---|---|---|---|---|---|
| Title | `text-title` | `text-title` | `text-title` | focus ring on the trigger (8px radius) | `text-title` | `text-disabled` |
| Chevron | `text-description`, pointing down | `text-title` | `text-title` | — | rotated 180° | `text-disabled` |
| Trigger background | transparent | transparent (inset variant: `fill-weak`) | — | — | unchanged | transparent |
| Divider | `border-light` | same | same | same | same | same |

Expanding does not change the row's shape, background or border. Only the chevron rotates and the content appears.

## Behavior

- **Single or multiple**: FAQs allow multiple open items. Settings groups that compete for space may allow one at a time. Choose one per list and keep it.
- **Default state**: collapsed, except an item linked by URL hash or containing a validation error, which opens on load.
- **Keyboard**: Tab moves between triggers; Enter / Space toggles. Optional Up / Down / Home / End between triggers in long lists.
- **Motion**: height and opacity 200ms ease-out to open, 150ms ease-in to close; chevron rotates 200ms ease-in-out. Reduced motion: instant. Animate with `grid-template-rows: 0fr → 1fr` or `interpolate-size`, never by animating `max-height` to an arbitrary large value.
- **Content**: hidden content is removed from the tab order (`hidden` or `inert`). Media in a collapsed item pauses.
- **Overflow**: long titles wrap; the chevron stays top-aligned with the first line. Content never scrolls inside the item.
- **Layer**: in the document flow, no portal.
- Use an accordion when most users need only some items. If users need everything, show it expanded with headings instead.

## Accessibility

- Native `<details>` / `<summary>` is preferred for simple disclosures.
- Custom: trigger is a `<button>` inside a heading element (`h3` etc.) with `aria-expanded` and `aria-controls`; content region has `role="region"` and `aria-labelledby` (only for up to about 6 items, to avoid landmark noise).
- The chevron is `aria-hidden="true"`.
- Use `<details name="group">` for exclusive accordions where supported.

## Do / Don't

- Do write titles as the question or the group name: "How is usage billed?", "Notifications".
- Do keep items flat, separated by dividers, on the surface they sit on.
- Don't wrap each item in its own card or add shadows per item.
- Don't use emoji or colored icons before titles, or plus/minus icons mixed with chevrons.
- Don't use ALL CAPS titles or colored count pills on headers.
- Don't add glass, gradient or glowing expanded states.
- Don't hide required form fields or errors inside collapsed items.

## Example

```html
<div class="acc">
  <details class="acc__item" name="faq">
    <summary class="acc__trigger"><h3 class="acc__title">How is usage billed?</h3>
      <svg class="acc__chev" aria-hidden="true"><!-- lucide chevron-down --></svg></summary>
    <div class="acc__content"><p>Usage is billed per second of generated audio at the end of each month.</p></div>
  </details>
  <details class="acc__item" name="faq">
    <summary class="acc__trigger"><h3 class="acc__title">Can I change plans?</h3>
      <svg class="acc__chev" aria-hidden="true">…</svg></summary>
    <div class="acc__content"><p>Yes. Changes apply from the next billing period.</p></div>
  </details>
</div>

<style>
.acc__item { border-bottom: 1px solid var(--border-light); }
.acc__trigger { display: flex; align-items: flex-start; gap: 12px; min-height: 48px; padding: 16px 0;
  cursor: pointer; list-style: none; border-radius: 8px; }
.acc__trigger::-webkit-details-marker { display: none; }
.acc__trigger:focus-visible { outline: none; box-shadow: 0 0 0 2px var(--background), 0 0 0 4px var(--focus); }
.acc__title { flex: 1; margin: 0; font: 500 18px/26px var(--font-heading); color: var(--text-title); }
.acc__chev { width: 16px; height: 16px; margin-top: 5px; color: var(--text-description);
  transition: transform 200ms ease-in-out; }
.acc__trigger:hover .acc__chev { color: var(--text-title); }
.acc__item[open] .acc__chev { transform: rotate(180deg); }
.acc__content { padding: 0 0 16px; font: 400 16px/24px var(--font-description); color: var(--text-body); }
.acc__content p + p { margin-top: 8px; }
@media (prefers-reduced-motion: reduce) { .acc__chev { transition: none; } }
</style>
```
