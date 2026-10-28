# Switch

Turns one setting on or off, effective immediately.

## When to use

| Need | Use |
|---|---|
| A setting that applies as soon as it changes | Switch |
| An option that applies only when a form is submitted | Checkbox |
| A choice between two named alternatives ("Monthly / Yearly") | Segmented control |
| A tool or media toggle (mute, bold) | Icon button with `aria-pressed` |

## Anatomy

1. **Track**: pill, full radius.
2. **Thumb**: circle (oval at the 16px size), inset by the track padding, faint default shadow.
3. **Label** (beside it): describes the setting, same text in both states.
4. **Description** (optional): one line under the label.

## Sizes

| Size | Track W × H | Padding | Thumb | Travel | Label font | Row height | Use |
|---|---|---|---|---|---|---|---|
| 16 (compact) | 36 × 16px | 2px | 18 × 12px | 14px | Description 14/20 | 24px | Inline in dense rows, table cells |
| 24 (default) | 42 × 24px | 3px | 18 × 18px | 18px | Body 14/20, 400 | 32px | Forms and settings lists |
| 32 (large) | 56 × 32px | 4px | 24 × 24px | 24px | Body 16/24, 400 | 40px | A prominent single setting on a summary card |

- Label to switch gap: 8px, vertically centered. In settings lists, the label and description sit on the left and the switch is right aligned in a row with 12–16px vertical padding.
- Description: Description 12/16 or 14/20, `text-description`, 2px below the label.
- Sizes are fixed; they don't change at breakpoints or stretch in flex layouts (`flex: none`).

## States

| State | Track | Thumb |
|---|---|---|
| Off | `border` | `on-primary`, `shadow-default` (0 1px 3px, black 4%) |
| On | `primary` | `on-primary`, `shadow-default` |
| Hover | Unchanged color; cursor pointer | unchanged |
| Pressed | Unchanged | Scales to 0.96 for 100ms ease-out, then travels |
| Focus-visible | Ring `0 0 0 2px var(--background), 0 0 0 4px var(--focus)` | unchanged |
| Off, disabled | `fill` | `on-primary`, opaque (no whole-control fade) |
| On, disabled | `primary-disabled` | `on-primary`, opaque |
| Loading (saving) | Keeps its value color | 10px spinner inside the thumb, `text-description`; activation blocked |

Motion: track color 100ms ease-out; thumb travel 200ms ease-in-out, retargeting from its current position if toggled again mid-flight. Keyboard toggles skip the press scale. Reduced motion removes all transitions and the scale.

In RTL, "on" moves the thumb to the left.

## Behavior

- Click or tap on the switch or its label toggles it. The label is part of the hit area; for the 16px size this gives the required 24px+ target.
- Space toggles (Enter also, for parity with buttons). Toggling never submits a surrounding form.
- The change takes effect immediately. If it saves to a server, update optimistically, show loading only if the save takes over 300ms, and on failure revert the switch and show a toast with the reason.
- If turning a setting on needs confirmation (it costs money, it notifies people), open a confirmation dialog and only flip the switch after confirm.
- Don't put a Save button next to switches. If the screen has a Save button, use checkboxes.

## Accessibility

- `role="switch"` with `aria-checked="true|false"` (native `<button>` or a checkbox input with `role="switch"`).
- Named by a visible label (`<label for>` or `aria-labelledby`); description linked with `aria-describedby`.
- The label describes the setting ("Record calls"), not the state ("On"). Don't add "On/Off" text inside the track.
- `aria-busy="true"` while saving.
- The off track (`border`) against the surface plus the thumb position must be distinguishable without color; the thumb position is the primary cue.

## Do / Don't

**Do**
- Phrase labels positively: "Send email notifications", not "Disable email notifications".
- Group related switches in a list with dividers in `border-light`.
- Keep the switch at a consistent horizontal position in a list.

**Don't**
- Brand `accent`, green or gradient tracks for "on"; on is `primary`.
- Glowing thumbs, colored shadows, or icons (check/cross) inside the thumb.
- Bounce or spring overshoot on the thumb; hover scale.
- "ON"/"OFF" text in ALL CAPS inside or next to the track; emoji labels.
- Fading the whole switch to 40% for disabled.
- A switch whose effect waits for a Save button.

## Example

```html
<div class="setting">
  <div class="setting__text">
    <label class="setting__label" id="rec-label" for="rec">Record calls</label>
    <p class="setting__desc" id="rec-desc">Recordings are kept for 30 days.</p>
  </div>
  <button class="switch" id="rec" type="button" role="switch" aria-checked="true"
          aria-labelledby="rec-label" aria-describedby="rec-desc"><span class="switch__thumb"></span></button>
</div>

<style>
.setting { display: flex; align-items: center; gap: 16px; padding: 12px 0; border-bottom: 1px solid var(--border-light); }
.setting__text { flex: 1; min-width: 0; }
.setting__label { font: 400 14px/20px var(--font-body); color: var(--text-title); }
.setting__desc { margin: 2px 0 0; font: 400 12px/16px var(--font-description); color: var(--text-description); }
.switch { position: relative; flex: none; width: 42px; height: 24px; padding: 3px; border: 0;
  border-radius: 9999px; background: var(--border); cursor: pointer; transition: background-color 100ms ease-out; }
.switch[aria-checked="true"] { background: var(--primary); }
.switch:focus-visible { outline: none; box-shadow: 0 0 0 2px var(--background), 0 0 0 4px var(--focus); }
.switch:disabled { background: var(--fill); cursor: default; }
.switch[aria-checked="true"]:disabled { background: var(--primary-disabled); }
.switch__thumb { display: block; width: 18px; height: 18px; border-radius: 9999px; background: var(--on-primary);
  box-shadow: var(--shadow-default); transition: transform 200ms ease-in-out; }
.switch[aria-checked="true"] .switch__thumb { transform: translateX(18px); }
.switch:active:not(:disabled) .switch__thumb { scale: .96; }
@media (prefers-reduced-motion: reduce) { .switch, .switch__thumb { transition: none; } }
</style>
```
