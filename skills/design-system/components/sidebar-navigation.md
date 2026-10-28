# Sidebar navigation and app shell

The persistent frame of a product: a left sidebar for top-level destinations, a top bar for location and global controls, and the content area.

## Anatomy

1. **Sidebar** (224px): brand row, scrolling navigation groups, footer with account.
2. **Brand row**: 56px high; logo lockup, optional environment marker.
3. **Group**: optional group title, then items.
4. **Item**: 20px icon slot (16px icon), label, optional trailing count or external-link icon.
5. **Sidebar footer**: account button (avatar, name, email), optional workspace switcher.
6. **Top bar** (56px, sticky): mobile menu button, breadcrumbs, search, theme toggle, account.
7. **Content**: page header (title + actions), then sections; 12px gap between sections.

## Variants and sizes

| Part | Size | Padding / gap | Typography | Colors | Radius |
|---|---|---|---|---|---|
| Sidebar, desktop (≥ 1280px) | 224px wide, 100dvh, sticky | 0 10px 10px | — | `background` (same plane as page) | — |
| Icon rail (768–1279px) | 64px wide | items centered | labels, counts, group titles hidden | same | — |
| Mobile drawer (< 768px) | 280px, max 85vw | 0 10px 10px | same as desktop | `background`, `shadow-modal`, `overlay` backdrop | 0 |
| Brand row | 56px | 0 8px, 8px gap | Head 5 or Body 14/20 500 | `text-title` | — |
| Group title | 24px row | 0 10px 4px | Body 12/16, 500 | `text-description` | — |
| Group spacing | — | 16px between groups (rail: 12px + 1px `border-light` separator) | — | — | — |
| Item | 36px (rail: 40×40px) | 8px, 8px gap; 2px between items | Body 14/20, 500 | see states | pill |
| Item icon | 16px in a 20px slot | — | — | `currentColor` | — |
| Item count | — | pushed right | Body 12/16, 500, `tabular-nums` | `text-description` | — |
| External-link icon | 14px | pushed right | — | `text-helper` | — |
| Account button | 44px | 6px 8px 6px 6px, 10px gap | name Body 14/20 500; email Code 12/16 | `text-title` / `text-description` | pill |
| Top bar | 56px, sticky, z-index 30 | 0 4px 0 8px, 12px gap | — | `background` | — |
| Breadcrumbs | 20px line | 6px gap, 14px chevron | Body 14/20, 500 | links `text-description`, current `text-title` | — |
| Top bar controls | 36px | — | — | `surface`, `border-light`, `shadow-default` | pill |
| Search field | 36px × 220–280px | 0 6px 0 12px | Body 13–14/20 | input roles | pill |
| Page title | — | 4px title-to-description | Head 2 24/32 | `text-title`; description Description 14/20 `text-description` | — |

## States

| Part | Default | Hover | Pressed | Focus-visible | Current page | Disabled |
|---|---|---|---|---|---|---|
| Item background | transparent | `fill-weak` | `fill-medium` | focus ring | `fill` | transparent |
| Item label / icon | `text-subtitle` | `text-title` | `text-title` | `text-title` | `text-title` | `text-disabled` |
| Count | `text-description` | same | same | — | same | `text-disabled` |
| Attention count | 6px `warning` dot + number in `text-description` | same | — | — | same | — |
| Breadcrumb link | `text-description` | `text-title` | — | ring | `text-title`, not a link | — |
| Top bar control | `surface` | `fill-weak` | `fill` | ring | — | `text-disabled` |

## Behavior

- **Current item**: exactly one item has `aria-current="page"`; nested routes highlight their parent item.
- **Counts**: plain numbers in `text-description`. Show a count only when it changes what the user does next (pending requests, failures). Unknown counts are omitted, not shown as 0.
- **Collapse**: at 768–1279px the sidebar becomes a 64px icon rail; every item gets a tooltip with its label (right side, 200ms delay). Below 768px the sidebar leaves the layout and opens as a left drawer from a 36px menu button in the top bar.
- **Mobile drawer**: slides in from the left in 200ms ease-out, closes in 150ms ease-in; backdrop click, Escape, and selecting an item close it; focus moves to the first item on open and returns to the menu button on close.
- **Scroll**: the navigation region scrolls on its own; brand row and footer stay fixed. The page content scrolls under the sticky top bar; in-page anchors use `scroll-padding-top: 72px`.
- **Breadcrumbs**: show the path from the section root; the last crumb truncates first. Hidden below 768px, where the page title carries location.
- **Account menu**: opens upward from the sidebar footer (desktop) or downward from the top bar avatar (mobile); see dropdown-menu.md.
- Keyboard shortcut for search (for example `/`) is shown in the field's tooltip, not as a decorative badge.

## Accessibility

- Sidebar: `<nav aria-label="Main">`; group titles are text, not headings, unless the sidebar is long enough to need heading navigation.
- Breadcrumbs: `<nav aria-label="Breadcrumb">` with an ordered list; current crumb has `aria-current="page"`.
- Rail items keep their text label as `aria-label` (or visually hidden) when the visible label is hidden.
- The mobile menu button has `aria-label="Open navigation"` and `aria-expanded`; the drawer is a modal dialog with a focus trap.
- Provide a "Skip to content" link as the first focusable element.

## Do / Don't

- Do keep the sidebar on the page background; the content cards carry the elevation.
- Do keep labels short nouns: "Environments", "Audit log", "Settings".
- Do group items by task, 3–7 items per group.
- Don't put colored count pills, "New" badges or sparkle icons on items.
- Don't use ALL CAPS group titles with letter spacing.
- Don't add a greeting ("Good morning, Sam") to the top bar or page title; name the page.
- Don't use a gradient, glass or blurred sidebar, or a glowing active indicator.
- Don't use emoji as nav icons or mix icon sets; Lucide 16px, stroke 1.8.
- Don't place a usage chart or upsell card in the sidebar footer.

## Example

```html
<div class="app">
  <aside class="sidebar">
    <div class="sb-brand"><a href="/">Product</a></div>
    <nav class="sb-nav" aria-label="Main">
      <div class="sb-group__title">Workspace</div>
      <a class="sb-item" href="/" aria-current="page"><span class="sb-ic" aria-hidden="true">…</span>
        <span class="sb-label">Projects</span><span class="sb-n">24</span></a>
      <a class="sb-item" href="/logs"><span class="sb-ic" aria-hidden="true">…</span>
        <span class="sb-label">Logs</span></a>
    </nav>
  </aside>
  <div class="main">
    <header class="topbar">
      <nav class="crumbs" aria-label="Breadcrumb"><a href="/">Projects</a> › <span aria-current="page">api</span></nav>
    </header>
    <main id="content">…</main>
  </div>
</div>

<style>
.app { display: grid; grid-template-columns: 224px minmax(0, 1fr); min-height: 100dvh; background: var(--background); }
.sidebar { position: sticky; top: 0; height: 100dvh; display: flex; flex-direction: column; padding: 0 10px 10px; }
.sb-brand { display: flex; align-items: center; height: 56px; padding: 0 8px; }
.sb-nav { flex: 1; min-height: 0; overflow-y: auto; }
.sb-group__title { padding: 0 10px 4px; font: 500 12px/16px var(--font-body); color: var(--text-description); }
.sb-item { display: flex; align-items: center; gap: 8px; height: 36px; padding: 8px; border-radius: 9999px;
  font: 500 14px/20px var(--font-body); color: var(--text-subtitle); text-decoration: none;
  transition: background-color 100ms ease-out, color 100ms ease-out; }
.sb-item + .sb-item { margin-top: 2px; }
.sb-item:hover { background: var(--fill-weak); color: var(--text-title); }
.sb-item[aria-current="page"] { background: var(--fill); color: var(--text-title); }
.sb-ic { display: flex; width: 20px; height: 20px; align-items: center; justify-content: center; }
.sb-label { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.sb-n { font: 500 12px/16px var(--font-body); color: var(--text-description); font-variant-numeric: tabular-nums; }
.topbar { position: sticky; top: 0; z-index: 30; display: flex; align-items: center; gap: 12px;
  height: 56px; padding: 0 4px 0 8px; background: var(--background); }
.crumbs { font: 500 14px/20px var(--font-body); color: var(--text-description); }
.crumbs [aria-current] { color: var(--text-title); }
@media (max-width: 1279px) { .app { grid-template-columns: 64px minmax(0, 1fr); } }
@media (max-width: 767px) { .app { grid-template-columns: minmax(0, 1fr); } .sidebar { display: none; } }
</style>
```
