# Motion

Purpose: durations, easings and patterns for interface motion, plus loading indicators and reduced-motion behavior.

## Principles

1. Motion explains a change (something appeared, moved, finished). It never decorates.
2. Fast and direct. Nothing in product UI takes longer than 300ms, except progress and loading loops.
3. Animate `opacity` and `transform` only. Color transitions on hover are the one exception.

## Durations

| Token | Value | Use |
|---|---|---|
| instant | 100ms | Hover and pressed colors, focus ring, link underline, chip toggle, press scale |
| fast | 200ms | Menus, popovers, tooltips (150ms is fine), dialogs, toasts in, switch thumb |
| structural | 300ms | Drawers, accordions, page section reveals, toast out |
| progress | 400ms | Progress bar width updates |

## Easings

| Token | Curve | Use |
|---|---|---|
| ease-out | `cubic-bezier(0, 0, .2, 1)` | Entering, expanding, appearing |
| ease-in | `cubic-bezier(.4, 0, 1, 1)` | Exiting, collapsing, dismissing |
| ease-in-out | `cubic-bezier(.4, 0, .2, 1)` | Moving on screen, color changes, height changes |
| linear | `linear` | Spinners and continuous loops only |

Do not invent other curves. No spring, bounce or overshoot.

## Patterns

| Element | Enter | Exit |
|---|---|---|
| Button hover | background/color 100ms ease-in-out | same |
| Button press | `scale(.98)` 100ms | release |
| Menu, popover | `opacity 0→1`, `scale(.95) translateY(-4px) → none`, 200ms ease-out | opacity 150ms ease-in |
| Tooltip | `opacity 0→1`, `translateY(6px) → none`, 150ms ease-out, 300–500ms hover delay | instant or 100ms |
| Dialog | backdrop fade 200ms; panel `scale(.95)` + fade 200ms ease-out | 150ms ease-in |
| Drawer | `translateX(-100%)` or `translateY(100%) → 0`, 300ms ease-out | 200ms ease-in |
| Toast | `translateY(6px)` + fade, 200ms ease-out | fade 300ms ease-in after 6s (errors stay until dismissed) |
| Accordion | `grid-template-rows: 0fr → 1fr`, 300ms ease-in-out, content fades in | reverse |
| New list item | fade + `translateY(6px)`, 200ms ease-out, no stagger beyond 3 items | fade |

Clickable cards change border or background on hover. A 2px lift (`translateY(-2px)`, 200ms ease-out) is acceptable for media cards only.

## Loading indicators

| Wait | Indicator |
|---|---|
| Under 300ms | Nothing. Avoid flashes. Delay any indicator by 300ms. |
| A button action | Spinner (16px Lucide `loader-2`, `rotate 1s linear infinite`) replaces or precedes the label; button keeps its width and is disabled |
| A known region loading | Skeleton blocks in `fill-weak`, matching the real layout's sizes |
| A background or remote state | Pulsing status dot (opacity .2 → 1 → .2, 1.4s ease-in-out infinite) next to a label like "Starting" |
| Measurable work | Determinate progress bar (6px, `fill` track, `primary` bar, width transition 400ms); add moving stripes only while waiting on an unknown step |
| Whole page | Skeleton of the shell; never a full-screen spinner over existing content |

Skeleton rules:

- Skeletons pulse opacity (2s ease-in-out) or stay static. No sweeping shimmer gradient across the screen.
- Show at most one screen of skeletons; 3–5 rows for a list, not 20.
- Same radius and size as the content they stand in for. Text lines use pill shapes at the line's height minus 6–8px.
- Replace skeletons in place without layout shift.

## Reduced motion

```css
@media (prefers-reduced-motion: reduce) {
  *, *::before, *::after {
    animation-duration: 1ms !important;
    animation-iteration-count: 1 !important;
    transition-property: color, background-color, border-color !important;
  }
}
```

- Keep color feedback; drop movement, scale and loops.
- Spinners become a static icon plus text ("Loading…"); pulsing dots become solid.
- Never auto-play video or parallax for these users.

## Don't

- Bounce, elastic or spring easing; wobble on error.
- Hover scale on cards or buttons (`scale(1.05)`).
- Long fades (500ms+) on page load, staggered cascades of every card.
- Animated gradients, glowing pulses, floating blobs, confetti for routine success.
- Animating `width`, `height`, `top`, `left`, `box-shadow` or `filter` for effects.
- Typewriter effects on static text or numbers counting up from zero on every visit.
- Infinite animations on anything that is not actively loading.
