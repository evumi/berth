# Alert

Persistent, contextual information about a page, section or form: a notice, a success, a warning or an error that stays until the condition changes.

Transient feedback is a toast. A decision before an action is a confirmation dialog. An alert is not interactive itself.

## Anatomy

1. **Shell**: fills available width, height follows content.
2. **Icon** (optional): 16px glyph in a 20px slot aligned with the first text line.
3. **Title** (optional): one short line.
4. **Description**: the message; wraps.
5. **Actions** (optional): links or 32px buttons after the description.
6. **Dismiss** (optional, banners only): 32px tertiary icon button.

At least one of title or description is present. Omit unused parts.

## Variants and sizes

| Variant | Radius | Border | Padding | Use |
|---|---|---|---|---|
| Inline alert (card) | 12px | 1px | 8px 12px (7px 11px inside the border) | Inside a page, card, form or dialog |
| Banner | 0 | none | 8px 12px (8px 16px at page width) | Full-width strip above a page or app shell; not sticky by itself |
| Status message | 12px | 1px | 8px 12px | One line of plain text, no icon or title ("Changes are saved automatically.") |

| Part | Spec |
|---|---|
| Icon | 16px, 8px gap to text; status icon by default (info, circle-check, triangle-alert, circle-alert) |
| Title | Body 14/20, 500, zero tracking |
| Description | Description 14/20, 400, `text-body` in every tone; no gap after the title |
| Actions | 8px above, 8px between; links in `text-title` underlined, or secondary 32px buttons |
| Height | One line with icon: 36px card, 36px banner |

## States (tones)

Each tone is one complete status family. Never mix families.

| Tone | Background | Border | Title | Icon | Description |
|---|---|---|---|---|---|
| Neutral | `surface-strong` (or `fill-weak` on a surface) | `border-light` | `text-title` | `text-description` | `text-body` |
| Info | `info-bg` | `info-border` | `info-fg` | `info` | `text-body` |
| Success | `success-bg` | `success-border` | `success-fg` | `success` | `text-body` |
| Warning | `warning-bg` | `warning-border` | `warning-fg` | `warning` | `text-body` |
| Error | `danger-bg` | `danger-border` | `danger-fg` | `danger` | `text-body` |

The shell has no hover, pressed, focus, selected or disabled state. Nested links and buttons keep their own states and focus ring.

## Behavior

- **Placement**: directly above the content it concerns (form errors above the form or under the field group; page notices under the page header). Banners sit above the top bar or the page header.
- **Persistence**: an alert stays while its condition is true. Dismissible banners remember dismissal per user; error alerts are not dismissible, they disappear when fixed.
- **Wrapping**: long text and identifiers wrap (`overflow-wrap: anywhere`); never truncate an error.
- **Loading notices**: an in-progress notice may replace the icon with a 16px spinner and set `aria-busy="true"` on the region; keep the tone.
- **Layer**: in the document flow; no portal, no z-index, no own scrollbar. A containing page or dialog owns scrolling.
- **Mobile**: text expands vertically; actions wrap to a new row.
- **Motion**: appear with a 200ms opacity fade; no slide, no shake.

## Accessibility

- New errors that block the user: `role="alert"`. Persistent or nonurgent notices: `role="status"` or no role if present on page load.
- Don't put a tab stop on the shell.
- The icon is decorative (`aria-hidden="true"`); the words carry the tone ("Payment failed: …").
- Dismiss button: `aria-label="Dismiss"` plus the alert's subject.
- Form-level error alerts link to the invalid fields.

## Do / Don't

- Do say what happened and what to do: "Your card was declined. Update the payment method to keep the plan."
- Do use the neutral tone for general notices; reserve status tones for real status.
- Do show at most one alert per region; combine related messages.
- Don't use status colors as decoration or category colors.
- Don't use gradients, glow, thick colored left bars, glass backgrounds or big illustrations.
- Don't use emoji (⚠️, 🎉) or ALL CAPS ("WARNING:").
- Don't use exclamation marks or hype ("Unlock more with Pro!").
- Don't stack several alerts on a page load as a marketing area.

## Example

```html
<div class="alert alert--warning" role="status">
  <svg class="alert__icon" aria-hidden="true"><!-- lucide triangle-alert --></svg>
  <div class="alert__text">
    <p class="alert__title">Plan limit at 92%</p>
    <p class="alert__desc">460 of 500 hours used this month. Usage stops at the limit on Oct 31.</p>
  </div>
</div>

<style>
.alert { display: flex; gap: 8px; padding: 7px 11px; border: 1px solid var(--border-light);
  border-radius: 12px; background: var(--surface-strong); }
.alert--banner { border: 0; border-radius: 0; padding: 8px 16px; }
.alert__icon { width: 16px; height: 16px; margin: 2px; flex: none; color: var(--text-description); }
.alert__text { flex: 1; min-width: 0; overflow-wrap: anywhere; }
.alert__title { margin: 0; font: 500 14px/20px var(--font-body); color: var(--text-title); }
.alert__desc { margin: 0; font: 400 14px/20px var(--font-description); color: var(--text-body); }
.alert--info { background: var(--info-bg); border-color: var(--info-border); }
.alert--info .alert__title { color: var(--info-fg); }
.alert--info .alert__icon { color: var(--info); }
.alert--success { background: var(--success-bg); border-color: var(--success-border); }
.alert--success .alert__title { color: var(--success-fg); }
.alert--success .alert__icon { color: var(--success); }
.alert--warning { background: var(--warning-bg); border-color: var(--warning-border); }
.alert--warning .alert__title { color: var(--warning-fg); }
.alert--warning .alert__icon { color: var(--warning); }
.alert--error { background: var(--danger-bg); border-color: var(--danger-border); }
.alert--error .alert__title { color: var(--danger-fg); }
.alert--error .alert__icon { color: var(--danger); }
</style>
```
