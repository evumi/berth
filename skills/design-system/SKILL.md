---
name: design-system
description: >-
  General design system for building and reviewing product UI, with rules for removing AI slop.
  Use when creating, restyling or reviewing any visible screen, component or copy, or when a UI
  "looks AI-generated" (gradients, glow, emoji icons, all-caps labels, colorful pills, decorative charts).
---

# Design System

Restrained, warm-neutral, honest. Every element must tell the user something; if it doesn't, remove it or tone it down.

## How to use

1. Read this file completely. It is the summary every other file expands on.
2. Name the mode: **Build** (new screen or component), **Restyle** (change an existing one), **Review** (score and report), or **Unslop** (a screen that looks AI-generated).
3. Load only what the task needs:
   - A screen or page: [spacing-layout](references/spacing-layout.md), [responsive](references/responsive.md), [copy](references/copy.md), then the component files it uses.
   - A component: [components/README](components/README.md) for the global rules, then that component's file.
   - Colors, type, depth, icons, motion: the matching foundation file below.
   - Charts or KPIs: [data-viz](references/data-viz.md).
   - Unslop or Review: [unslop](references/unslop.md) first (pattern catalog, scoring, before/after example).
4. Before handing off, run [validation-checklist](references/validation-checklist.md) and take screenshots in light and dark, desktop and mobile widths.
5. Report: mode, surface changed, files loaded, issues found (with unslop pattern IDs for Review/Unslop), and what was verified.

## Files

Foundations (`references/`):

| File | Covers |
|---|---|
| [color](references/color.md) | Every semantic role with light/dark values, status sets, contrast, dark mode, missing tokens |
| [typography](references/typography.md) | Font stacks, full type scale, weights, numerals, casing, truncation, CJK |
| [spacing-layout](references/spacing-layout.md) | 4px scale, grouping, radius, app shell, workspaces, grids, density, scrolling |
| [responsive](references/responsive.md) | Breakpoints, desktop → mobile mapping, touch targets, safe areas |
| [elevation](references/elevation.md) | The four shadows, surface pairing, borders vs shadows, z-index |
| [icons](references/icons.md) | Icon set, sizes, color, aria, custom icons, category dots |
| [motion](references/motion.md) | Durations, easings, enter/exit, loading indicators, reduced motion |
| [copy](references/copy.md) | Voice, titles, labels, buttons, numbers, dates, errors, banned words, i18n |
| [data-viz](references/data-viz.md) | Chart choice, axes and legends, series palette, KPIs, tables vs charts |
| [accessibility](references/accessibility.md) | Contrast, focus ring, keyboard, aria, live regions, targets |
| [unslop](references/unslop.md) | AI-slop pattern catalog, scoring, cleanup order, worked example |
| [validation-checklist](references/validation-checklist.md) | Pre-ship checks |

Components (`components/`): [README](components/README.md) (index and global rules), [button](components/button.md), [link-text-button](components/link-text-button.md), [input](components/input.md), [textarea](components/textarea.md), [select](components/select.md), [form-field](components/form-field.md), [switch](components/switch.md), [radio-checkbox](components/radio-checkbox.md), [segmented-control](components/segmented-control.md), [chip-tag](components/chip-tag.md), [status-badge](components/status-badge.md), [card-panel](components/card-panel.md), [divider](components/divider.md), [table-list](components/table-list.md), [tabs](components/tabs.md), [sidebar-navigation](components/sidebar-navigation.md), [dropdown-menu](components/dropdown-menu.md), [tooltip](components/tooltip.md), [modal](components/modal.md), [confirmation-dialog](components/confirmation-dialog.md), [drawer](components/drawer.md), [toast](components/toast.md), [alert](components/alert.md), [accordion](components/accordion.md), [empty-loading-error](components/empty-loading-error.md).

When this summary and a detailed file disagree, the detailed file wins.

## Principles

1. One visual focus per screen.
2. Color means something: primary = main action or selection, status colors = status, data colors = data series. Everything else is neutral.
3. Hierarchy comes from text color and weight first, size second.
4. Layers are separated by lightness and a 1px border, never by glow or colored shadow.
5. Copy states facts. Numbers carry units and a comparison.

## Color

Use semantic roles only. Never add a raw color. Light and dark share the same role names; only the values change.

| Role | Light | Dark | Use |
|---|---|---|---|
| background | `#fbfaf9` | `#1d1d1c` | Page |
| background-medium | `#f6f0ec` | `#161616` | Recessed areas |
| surface (elevated-default) | `#ffffff` | `#242321` | Cards |
| surface-medium / strong | `#ffffff` | `#2b2a29` / `#333130` | Popovers, menus |
| fill-weak / fill / medium / strong | 3%–13% warm tint | 6%–15% warm tint | Hover, selected rows, neutral chips |
| border-light | `#60200010` | `#ffdcc61f` | Card and divider lines |
| border | `#49150031` | `#ffe8dc38` | Inputs, emphasis borders |
| text-title | `#161616` | `#e5dcd9` | Headings, key values |
| text-body | `#1d1d1c` | `#dcd2ce` | Body, controls |
| text-subtitle | `#554f4c` | `#d0c4c0` | Secondary labels |
| text-description | `#7a6f6b` | `#ab9e9a` | Captions, metadata, counts |
| text-helper | `#9f928e` | `#877a76` | Hints, placeholders |
| primary | `#1d1d1c` | `#faf7f7` | Main button, selected state |
| focus | `#1d1d1c` | `#faf7f7` | Focus ring |
| accent | `#f56138` | `#f56138` | Brand moments only, almost never in product UI |
| success / warning / danger / info | `#00b489` / `#ff8e1d` / `#f54b45` / `#027fff` | same | Status only, each with its own `-bg`, `-border`, `-fg` |

Expose these as semantic tokens (CSS variables or utility classes) and consume only those. Components never reference the raw palette behind them. If a project already has its own semantic tokens, map these roles onto them instead of adding new ones.

## Typography

| Style | Font | Size / line | Weight | Use |
|---|---|---|---|---|
| Head 2 | Onest | 24 / 32 | 500 | Page title |
| Head 3 | Onest | 20 / 28 | 500 | Section title |
| Head 4 | Onest | 18 / 26 | 500 | Card title |
| Head 5 | Onest | 16 / 24 | 500 | Small title |
| Body | Onest | 14 / 20 | 400–500 | Controls, labels, values, navigation |
| Description | Lato | 14 / 20, 12 / 16 | 400 | Supporting text, captions |
| Code | Geist Mono | 13 / 20, 12 / 16 | 400–500 | IDs, branches, numbers in tables |

- Sentence case everywhere. No all-caps labels with wide tracking.
- Numbers use tabular figures; numeric columns align right.
- Display sizes (36–56px) are for landing pages, not product screens.

## Spacing, radius, elevation

- Spacing: multiples of 4 (4, 8, 12, 16, 24, 32, 48). Same-level siblings share one gap; gaps inside a group are smaller than gaps between groups.
- Radius: 8 (inputs, small controls), 12 (menus), 16 (cards), 20–24 (large panels, modals), pill (buttons, chips, status).
- Elevation, all black and faint:
  - default `0 1px 3px rgba(0,0,0,.04)`: resting card
  - card `0 2px 8px rgba(0,0,0,.02)`: inset surfaces
  - popover `0 12px 24px -4px rgba(0,0,0,.06), 0 0 1px rgba(0,0,0,.1)`: menus, tooltips
  - modal `0 12px 32px -4px rgba(0,0,0,.08), 0 0 1px rgba(0,0,0,.1)`: dialogs
- Don't nest cards. Group with whitespace or a divider first.

## Icons

- Lucide only, stroke 1.8, color inherits `currentColor`.
- 16px in rows and small buttons, 18px in 40px buttons, 12–13px in chips, 18px in toasts.
- No emoji as icons. Only add an icon when it helps recognition. Categories use a 6px dot plus text.

## Motion

- 100ms for hover and focus, 200ms for menus and tooltips, 300ms for structural changes.
- Ease-out to enter, ease-in to exit, ease-in-out to move.
- Animate opacity and transform only. No bounce, no hover scale, no long fades.

## Components

- **Button**: pill, 40px high (32px small). Primary is near-black in light and near-white in dark, not brand color. Secondary uses `fill`, tertiary is text-only with a hover fill.
- **Status**: a 6px colored dot plus a neutral label. Color lives only on the dot. In-progress states pulse the dot.
- **Badge**: only for states that need attention. Tinted `-bg`, `-border`, `-fg` of one status color, short text, optional 12px icon.
- **Chip**: neutral `fill` background for categories, repos and tags. Dashed border for fallback or inherited values. Monospace for IDs.
- **Count**: a plain number in `text-description`. No colored pill.
- **Card**: surface, `border-light`, default shadow, 16px radius. Header 48px with a 16px muted icon; body padding 16px; footer separated by `border-light`.
- **Input**: 8px radius, `border` that darkens on hover, a 2px focus ring in `focus` color with a 2px gap.
- **Empty state**: centered, a muted icon, one sentence saying what's missing and one action. Same restraint as the filled state.
- **Toast**: bottom center, surface with popover shadow, one status icon, one sentence.

## Copy

- Titles name the page, object or time range ("October 2026", "Conversations"), not greetings.
- Labels are short and specific: "Search", not "Search anything…".
- Numbers carry context: "+12% vs last month", not "+12%!!".
- No exclamation marks, no emoji, no "AI-powered", "Pro", "New ✨", "Supercharge", "Seamless", "Unlock".

## Charts

- Decide what the user should read first. Trend → line. Composition → stacked bar or sorted list. Single value → just the number.
- Always show axes, ticks, units and a legend. Series colors match their legend dots.
- No highlighted bar without meaning, no gradient fills, no glow.

## Unslop order

When a screen looks AI-generated, fix it in this order:

1. Normalize spacing to the 4px scale.
2. Remove gradients, glow, glass and colored shadows. Go neutral.
3. Take color back to primary, status and data only.
4. Replace emoji and mixed icons with Lucide. Remove icons that don't help.
5. Rewrite copy: factual titles, sentence case, numbers with context, no hype.
6. Fix hierarchy: one focus, muted secondary text.
7. Replace colored count pills with plain numbers.
8. Make charts readable: right chart type, axes, legend.
9. Use realistic assets or none.
10. Finish details: tabular numbers, truncation, empty, loading and error states, light and dark.

## Checklist before shipping

- [ ] No raw colors, gradients, glow or emoji icons
- [ ] Every color has a meaning (action, selection, status or data)
- [ ] Spacing on the 4px scale, consistent between siblings
- [ ] One visual focus; secondary text muted
- [ ] Sentence case, factual copy, numbers with units and context
- [ ] Empty, loading and error states designed
- [ ] Light and dark checked, desktop and mobile widths checked, no horizontal scroll
- [ ] Focus visible on every interactive element; icon-only buttons have an accessible name
