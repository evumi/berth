# Link and text button

Moves the user somewhere (link) or triggers a minor action without a container (text button), inside copy, rows and footers.

## Anatomy

1. **Text**: the link label. Inline links inherit the surrounding paragraph's font; standalone links use Body.
2. **Underline**: inline links only. Always present, low contrast at rest, full contrast on hover.
3. **Icon** (optional): trailing chevron-right for "View all", external-link for another site, leading icon only when it aids recognition. Inherits `currentColor`.

## Variants and sizes

| Variant | Use | Font | Color | Decoration | Gap | Icon |
|---|---|---|---|---|---|---|
| Inline link | A link inside a sentence | Inherits (usually Description 14/20, 400) | `text-title` | Underline in `border`, 1px, offset 4px | — | 14px if any |
| Quiet link | Standalone navigation in rows, card headers ("View all", "Docs") | Body 14/20, 500 | `text-subtitle` | None | 2px | 16px |
| Quiet link small | Metadata rows, table cells | Body 12/16, 500 | `text-subtitle` | None | 2px | 12px |
| Text button | An action that looks like a link (Resend code, Clear filters) | Body 14/20, 500 | `text-title` | None at rest | 4px | 16px |

- Height is the line height (20px or 16px). No padding, no background. Focus radius 4px.
- When a text button sits in a 32–40px row, give it a hit area of at least 32px high with vertical padding that doesn't shift the text (negative margin of the same size).

## States

| State | Inline link | Quiet link | Text button |
|---|---|---|---|
| Default | `text-title`, underline `border` | `text-subtitle` | `text-title` |
| Hover | Underline `currentColor` | `text-title` | Underline `currentColor`, offset 4px |
| Pressed | Same as hover | `text-title` | Same as hover |
| Focus-visible | Shared ring `0 0 0 2px var(--background), 0 0 0 4px var(--focus)`, radius 4px | same | same |
| Disabled | Not applicable: remove the link and render plain text | — | `text-disabled`, no underline, `cursor: default` |
| Visited | Same as default. Product UI doesn't recolor visited links | — | — |

Transitions: color and text-decoration-color over 100ms ease-out.

## Behavior

- A link navigates (`<a href>`); a text button acts (`<button type="button">`). Never use `<a>` without `href` or a `<div>` with a click handler.
- External links open in the same tab by default. Open a new tab only when leaving would lose work, and add a trailing external-link icon plus an accessible hint.
- Links wrap with the text; they never truncate inside a sentence. A quiet link in a row truncates with an ellipsis only if its target is obvious from context.
- Keep a link label unique and meaningful on the page: "View billing history", not "Click here" or a bare "here".
- Middle-click and Cmd/Ctrl-click must work: render real `href`s even in client-routed apps.

## Accessibility

- Underline is the non-color cue for inline links; don't remove it. Quiet links stand alone, so their position and label carry the cue.
- New-tab links: add visually hidden "(opens in a new tab)" text or an `aria-label` that includes it.
- Icon-only links need `aria-label`; the icon is `aria-hidden="true"`.
- `text-subtitle` on `surface` and `background` meets 4.5:1 in both themes; don't use `text-helper` for links.

## Do / Don't

**Do**
- Use links for navigation and buttons for actions, even when they look alike.
- Keep inline link text short: the noun the user is going to.
- Use a quiet link for "View all" in a card header instead of a button.

**Don't**
- Brand `accent` or blue colored links scattered through product UI; links use text roles.
- Gradient text, glow or animated underlines that slide in.
- Hover scale or bold-on-hover (it shifts layout).
- ALL CAPS "LEARN MORE →", emoji arrows ("👉 Read more"), or exclamation marks.
- Arrows as decoration on every link; use a chevron only for "go to a list or page".
- Styling a primary action as a link to make it look lighter; if it is the main action, make it a button.

## Example

```html
<p class="desc">Usage resets on the 1st. See <a class="link" href="/billing/history">billing history</a> for past invoices.</p>

<div class="card-header">
  <h3 class="h5">Recent conversations</h3>
  <a class="link-quiet" href="/conversations">View all
    <svg aria-hidden="true" width="16" height="16"><!-- lucide chevron-right --></svg></a>
</div>

<button class="text-btn" type="button">Resend code</button>

<style>
.desc { font: 400 14px/20px var(--font-description); color: var(--text-description); }
.link { color: var(--text-title); text-decoration: underline; text-decoration-color: var(--border);
  text-decoration-thickness: 1px; text-underline-offset: 4px; transition: text-decoration-color 100ms ease-out; }
.link:hover { text-decoration-color: currentColor; }
.link-quiet { display: inline-flex; align-items: center; gap: 2px; color: var(--text-subtitle);
  font: 500 14px/20px var(--font-body); text-decoration: none; transition: color 100ms ease-out; }
.link-quiet:hover { color: var(--text-title); }
.text-btn { display: inline-flex; align-items: center; gap: 4px; padding: 0; border: 0; background: none;
  color: var(--text-title); font: 500 14px/20px var(--font-body); cursor: pointer; }
.text-btn:hover { text-decoration: underline; text-underline-offset: 4px; }
.text-btn:disabled { color: var(--text-disabled); text-decoration: none; cursor: default; }
.link:focus-visible, .link-quiet:focus-visible, .text-btn:focus-visible {
  outline: none; border-radius: 4px; box-shadow: 0 0 0 2px var(--background), 0 0 0 4px var(--focus); }
</style>
```
