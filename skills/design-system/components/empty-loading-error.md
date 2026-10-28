# Empty, loading and error states

What a region shows when it has no data, is waiting for data, failed to load, or is off-limits to the user. These states get the same restraint and layout as the filled state.

## Anatomy

**Empty / error / permission block**

1. **Icon**: 24px Lucide icon in a 56px tile, or a bare 24px icon in `text-description`.
2. **Title**: one line saying what's missing or what went wrong.
3. **Description** (optional): one sentence with the reason or next step.
4. **Action** (optional): one button, or one link.

**Loading**: skeleton shapes that match the final layout, or a spinner for short, unpredictable waits.

## Variants and sizes

| Variant | Layout | Icon | Title | Description | Action |
|---|---|---|---|---|---|
| Empty, region (card, table) | centered column, 8px gap, 48px 16px padding | 56px tile: `surface`, 1px `border-light`, `shadow-default`, 16px radius; 24px icon `text-title` | Head 5 16/24 (Head 4 18/26 for full-page), `text-title` | Description 14/20 `text-description`, max 400px | secondary 36px button, 8px above |
| Empty, first use | as region | same | names the object: "No projects yet" | what it is and how to start | primary button allowed when it is the view's only primary |
| No results | as region, 32px padding | `search` icon | "No results for "api-prod"" | "Try another name or clear the filters." | secondary "Clear filters" |
| Inline empty (small lists) | single line, left-aligned, 12px 16px | none | — | Description 14/20 `text-description`: "No webhooks." | optional link |
| Error, region | as region | tile with `danger-bg`, `danger-border`, icon `danger-fg` | "Couldn't load usage" | cause in plain words + error code in Code 12/16 | secondary "Retry" |
| Error, page | centered in content area, 64px top padding | as error region | Head 2 24/32 | Description 14/20 | primary "Retry" or "Go to dashboard" |
| Permission | as region | `lock` icon, neutral tile | "You don't have access to billing" | who can grant access | secondary "Request access" or link to owner |
| Skeleton | real layout | — | bars 8px high in text rows, 12px for titles; circles for avatars | — | — |
| Spinner | inline or centered | 16px (buttons, inline), 20px (regions), 24px (page) | optional label Description 14/20 `text-description`: "Loading usage…" | — | — |

Skeleton tokens: `fill-weak` background, pill radius for bars, 8–16px radius for media blocks; 4 to 6 rows; bar widths vary between 40% and 80%. Spinner: 1.8px stroke ring, `text-description` (inside a primary button: `on-primary`), 1s linear rotation.

## States

| Part | Token |
|---|---|
| Neutral icon tile | `surface` + `border-light` + `shadow-default`; icon `text-title` (or `text-description` for a bare icon) |
| Small tile (32px, inline) | `fill-weak`, 10px radius, 16px icon `text-subtitle`, no shadow |
| Error tile | `danger-bg`, `danger-border`, icon `danger-fg` |
| Title | `text-title` |
| Description | `text-description` |
| Skeleton | `fill-weak`, pulsing opacity 1 → 0.5 → 1 over 2s ease-in-out |
| Spinner | `text-description` |
| Error code / request ID | `text-description`, Code 12/16, selectable |

Action buttons follow button.md states.

## Behavior

- **Choose the right state**: empty (nothing exists), no results (filters hide everything), error (request failed), permission (exists but not allowed), loading (not known yet). Never show "No data" while a request is still pending or after it failed.
- **Loading timing**: show nothing for the first 200ms; then skeletons. Keep a skeleton for at least 300ms once shown to avoid flicker. Waits longer than about 10s show a progress message or determinate progress bar (6px, `fill` track, `primary` bar).
- **Refresh**: when data already exists, keep it visible and show a 16px spinner in the toolbar or header, not a full skeleton.
- **Skeleton shape**: match the final row heights (48/56px rows, 48px card header) so the layout doesn't jump. Keep real headers, tabs and toolbars visible.
- **Error recovery**: Retry re-runs the request in place and shows the spinner in the button. Keep user input and filters. After 3 failures, add a link to status or support.
- **Partial failure**: one failing card shows its own error block; the rest of the page renders normally.
- **Permission**: hide navigation to areas the user can never reach; show the permission state only for direct links or shared URLs.
- **Layout**: blocks sit in the region they replace (inside the card, spanning the table body), not in a separate modal. The region keeps a sensible min-height (160–240px) so the page doesn't collapse.
- **Motion**: content fades in over 200ms when it replaces a skeleton. Reduced motion: no pulse, static `fill-weak` blocks.

## Accessibility

- Loading regions set `aria-busy="true"`; announce completion or failure through a polite live region ("Usage loaded", "Couldn't load usage").
- Spinners have an accessible label (`role="status"` with visually hidden "Loading usage") unless a visible label exists.
- Skeleton shapes are `aria-hidden="true"`.
- Error blocks use `role="alert"` only when they appear after a user action; on initial load use normal content.
- Icons in empty and error blocks are decorative.

## Do / Don't

- Do say exactly what's missing: "No API keys yet", "No conversations in October 2026".
- Do offer the one action that fixes it.
- Do keep the empty state as quiet as the filled one.
- Don't use cartoon illustrations, mascots with speech bubbles, emoji or confetti.
- Don't use gradient icon tiles, glowing circles or colored blobs behind the icon.
- Don't write cheerful filler ("Nothing to see here! 🎉", "It's lonely in here…") or greetings.
- Don't fill empty dashboards with placeholder or decorative charts.
- Don't show a full-page spinner for a region that loads on its own.
- Don't use ALL CAPS error titles or show raw stack traces; give a code the user can copy.

## Example

```html
<div class="empty">
  <span class="empty__tile"><svg aria-hidden="true"><!-- lucide key-round --></svg></span>
  <p class="empty__title">No API keys yet</p>
  <p class="empty__desc">Create a key to call the API from your server.</p>
  <button class="btn btn--secondary btn--36">Create key</button>
</div>

<div class="skeleton-rows" aria-hidden="true">
  <div class="sk sk--w60"></div><div class="sk sk--w40"></div><div class="sk sk--w80"></div>
</div>
<span role="status" class="sr-only">Loading API keys</span>

<style>
.empty { display: flex; flex-direction: column; align-items: center; gap: 8px; padding: 48px 16px;
  min-height: 200px; justify-content: center; text-align: center; }
.empty__tile { display: flex; align-items: center; justify-content: center; width: 56px; height: 56px;
  border-radius: 16px; background: var(--surface); border: 1px solid var(--border-light);
  box-shadow: var(--shadow-default); color: var(--text-title); }
.empty__tile svg { width: 24px; height: 24px; }
.empty__tile--error { background: var(--danger-bg); border-color: var(--danger-border); color: var(--danger-fg); box-shadow: none; }
.empty__title { margin: 8px 0 0; font: 500 16px/24px var(--font-heading); color: var(--text-title); }
.empty__desc { margin: 0; max-width: 400px; font: 400 14px/20px var(--font-description); color: var(--text-description); }
.empty .btn { margin-top: 8px; }
.skeleton-rows { display: flex; flex-direction: column; }
.sk { height: 8px; margin: 20px 16px; border-radius: 9999px; background: var(--fill-weak);
  animation: sk-pulse 2s ease-in-out infinite; }
.sk--w40 { width: 40%; } .sk--w60 { width: 60%; } .sk--w80 { width: 80%; }
@keyframes sk-pulse { 50% { opacity: .5; } }
@media (prefers-reduced-motion: reduce) { .sk { animation: none; } }
</style>
```
