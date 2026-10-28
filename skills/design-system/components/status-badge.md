# Status, badge and count

Three ways to show state on an object: a status (dot + neutral label) for the normal lifecycle, a badge (tinted) for states that need attention, and a count (plain number) for quantities.

## When to use which

| Situation | Use | Example |
|---|---|---|
| Every row has a lifecycle state, most are fine | Status | "● Running", "● Sleeping" in a table |
| One state needs the user to notice or act | Badge | "Missing credentials", "Payment failed", "Expires in 3 days" |
| A confirmed positive that matters on this screen (access granted, verified) | Success badge, sparingly | "Verified" |
| How many items | Count | "Conversations 128", "Errors 3" |
| Something new or unread | 6px dot only, or bold the row title | Unread row |
| A full sentence about a problem | Inline alert (separate component), not a badge | "Your trunk is not verified. Calls will fail." |

If more than a third of rows would show a badge, the state is normal: use a status instead.

## Anatomy

- **Status**: 6px colored dot, label in a neutral color. Optional pill container. Color lives only on the dot.
- **Badge**: pill with tinted background, border and text from one status family; optional 12px icon before the text; 1–3 words.
- **Count**: a number, optionally with a unit, in a neutral text color. No container.

## Variants and sizes

| Variant | Height | Padding | Gap | Radius | Font | Dot / icon | Colors |
|---|---|---|---|---|---|---|---|
| Status, bare (tables, lists) | 20px (line height) | 0 | 6px | — | Description 14/20 or 12/16, 400 | 6px dot | label `text-body` |
| Status pill | 24px | 3px 8px | 6px | pill | Description 12/16, 400 | 6px dot | `surface` bg, `border-light` border, label `text-body` |
| Status pill large (detail header) | 32px | 5px 12px | 6px | pill | Description 14/20, 400 | 6px dot | same |
| Badge | 20px | 0 8px | 4px | pill | Body 12/16, 500 | 12px icon | `{status}-bg`, 1px `{status}-border`, `{status}-fg` (text and icon) |
| Neutral badge | 20px | 0 8px | 4px | pill | Body 12/16, 500 | 12px icon | `fill-weak` bg, `border-light`, `text-subtitle` |
| Count | line height of context | 0 | 6px after a label | — | Body 12/16 or 14/20, 500, tabular figures | — | `text-description` |

### Status dot colors

| Meaning | Dot | Label |
|---|---|---|
| Healthy, running, active, completed | `success` | `text-body` |
| In progress (creating, deploying, waking) | `info`, pulsing | `text-body` |
| Needs attention, partial, degraded | `warning` | `text-body` |
| Failed, error, stopped unexpectedly | `danger` | `text-body` |
| Idle, sleeping, paused, draft | `text-description` | `text-body` |
| Archived, deleted, ended | `fill-strong` | `text-description` |

Pulse: dot opacity 0.2 → 1 → 0.2, 1.4s ease-in-out, infinite. Only in-progress states pulse. Reduced motion: no pulse, the dot stays at full opacity and the label ("Deploying…") carries the meaning.

## States

Status and badge are not interactive. If a badge links somewhere (to fix the problem):

| State | Treatment |
|---|---|
| Hover | Text underline, offset 2px; colors unchanged |
| Focus-visible | Ring `0 0 0 2px var(--background), 0 0 0 4px var(--focus)` |
| Pressed | Same as hover |

A count inside a selected tab or segment stays `text-description`; the label carries the selection.

## Behavior

- Labels never truncate; keep them to 1–3 words. Put details in a tooltip or the detail view.
- Status updates in place without layout shift: reserve the width of the longest common label in table columns, or let the column size to content.
- A badge appears next to the object name (8px gap) or right-aligned in a row; never stack more than one badge on one object. Pick the most urgent.
- Large counts use thousands separators ("12,480") or compact form with a unit in tables ("12.5k"), right aligned, tabular figures.
- Zero is a valid count: show "0", not an empty space, unless the whole column is empty.

## Accessibility

- The label text carries the state; the dot is `aria-hidden="true"`. Never ship a dot without a text label (except a documented unread dot with an accessible name on the row).
- Status changes that the user is waiting for are announced through `aria-live="polite"` on a nearby status line, not on every row.
- Badge text uses `{status}-fg` on `{status}-bg`, which meets 4.5:1 in both themes; don't put `{status}` base color text on `-bg`.
- Counts in navigation include context for screen readers: "Conversations, 128".

## Do / Don't

**Do**
- One status family per state, everywhere in the product.
- Neutral labels with a small dot; let the table stay calm.
- Plain numbers for counts, with units and comparisons where useful ("128 calls, +12% vs last week").

**Don't**
- Colored count pills ("12" in a red or brand-colored circle) on tabs, menus or headings.
- Solid saturated badges (white text on full red/green), gradient badges or glowing dots.
- Status colors for decoration or categories.
- ALL CAPS badges ("FAILED", "NEW"), emoji status icons (✅ ❌ 🔥), or hype badges ("Pro", "New ✨").
- Every row green with a badge saying "Active".
- Brand `accent` as a status color.
- Hover scale or bounce on badges; pulsing anything that isn't in progress.

## Example

```html
<span class="status status--running">Running</span>
<span class="status status--waking">Waking…</span>
<span class="badge badge--warning">
  <svg class="badge__icon" aria-hidden="true"><!-- lucide triangle-alert --></svg>Missing credentials</span>
<span class="tab-label">Conversations <span class="count">128</span></span>

<style>
.status { display: inline-flex; align-items: center; gap: 6px; padding: 3px 8px; border-radius: 9999px;
  border: 1px solid var(--border-light); background: var(--surface);
  font: 400 12px/16px var(--font-description); color: var(--text-body); white-space: nowrap; }
.status::before { content: ""; flex: none; width: 6px; height: 6px; border-radius: 9999px; background: var(--dot, var(--text-description)); }
.status--running { --dot: var(--success); }
.status--waking { --dot: var(--info); }
.status--waking::before { animation: pulse 1.4s ease-in-out infinite both; }
.status--failed { --dot: var(--danger); }
@keyframes pulse { 0%, 100% { opacity: .2; } 50% { opacity: 1; } }
@media (prefers-reduced-motion: reduce) { .status::before { animation: none; } }

.badge { display: inline-flex; align-items: center; gap: 4px; height: 20px; padding: 0 8px; border-radius: 9999px;
  border: 1px solid var(--border-light); background: var(--fill-weak); color: var(--text-subtitle);
  font: 500 12px/16px var(--font-body); white-space: nowrap; }
.badge__icon { width: 12px; height: 12px; flex: none; }
.badge--warning { background: var(--warning-bg); border-color: var(--warning-border); color: var(--warning-fg); }
.badge--danger { background: var(--danger-bg); border-color: var(--danger-border); color: var(--danger-fg); }

.count { margin-left: 6px; font: 500 12px/16px var(--font-body); color: var(--text-description); font-variant-numeric: tabular-nums; }
</style>
```
