# Unslop

Purpose: recognize UI that looks AI-generated, score it, and clean it up in a fixed order until every element tells the user something.

## What slop is

Generic decoration standing in for decisions: gradients instead of hierarchy, emoji instead of icons, hype instead of facts, colored pills instead of numbers, charts instead of data. Each pattern alone is small; together they make a screen untrustworthy.

## Pattern catalog

### Spacing and layout

| Symptom | Fix |
|---|---|
| Arbitrary gaps (13, 18, 22, 30px); siblings spaced differently | Snap to 4, 8, 12, 16, 24, 32, 48; one gap per sibling set |
| Huge padding inside cards, tiny gaps between them | Card padding 16px, grid gap 12px; inner gaps < outer gaps |
| Hero "welcome" banner on top of a dashboard | Remove; the page title plus the most important data take the fold |
| Cards in cards, every block boxed | One level of cards; group inside with whitespace or dividers |
| Everything centered | Left-align product content to one edge |
| Bento grid of mismatched card sizes for no reason | Regular grid sized by content importance |

### Color

| Symptom | Fix |
|---|---|
| Purple/indigo/pink gradients on background, header, buttons | Neutral `background` and `surface`; primary is near-black (near-white in dark) |
| Glow, neon outlines, colored shadows | Faint black shadows from elevation.md, 1px `border-light` |
| Glassmorphism cards over blobs | Opaque `surface` on plain `background` |
| A different accent per card or nav item | Neutral; color only for action, selection, status, data |
| Gradient text headings | `text-title`, Onest 500 |
| Status colors used decoratively | Status roles only where there is a status |

### Icons

| Symptom | Fix |
|---|---|
| Emoji as icons (🚀 📈 💰 ✨ 👋) | Lucide line icons at 1.8 stroke, or nothing |
| Mixed icon sets, filled and outlined together | One set, one stroke |
| Icon in a colored circle on every card | Plain 16px icon in `text-description`, or remove |
| Sparkles to mean "AI" | Name the feature in words |

### Copy

| Symptom | Fix |
|---|---|
| "Welcome back, Alex! 👋" | Page title: "Overview" or the time range |
| ALL-CAPS labels with wide tracking | Sentence case, Body 14 or Description 12 |
| "+12%!!", "Amazing growth 🔥" | "+12% vs last month" |
| Hype: AI-powered, seamless, supercharge, unlock | Say what the feature does |
| "Search anything…" | "Search conversations" |
| Lorem-ish filler ("Lorem insights about your data") | Real labels or remove the block |

### Badges and counts

| Symptom | Fix |
|---|---|
| Colored count pills on every nav item and tab (red "12", green "3") | Plain number in `text-description` next to the label |
| "New", "Pro", "Beta" badges everywhere | Only on states that need attention, tinted status badge |
| Status as a solid colored pill with white text | 6px dot + neutral label |
| Badges on badges ("🔥 Hot" + "New") | One status at most |

### Data and charts

| Symptom | Fix |
|---|---|
| Decorative bar chart with no axes or units | Line or bar with axes, ticks, units, legend |
| One random bar highlighted in brand color | All bars one color; highlight only "today" or a selected item, and say so |
| Gradient area fills, glowing lines, 3D | Flat 1.5–2px line, no fill or one 8–10% neutral fill |
| Donut with a big number in the middle | The number alone, or a sorted list |
| Sparklines with fake random data | Real data or no sparkline |
| Every KPI with an up arrow in green | Comparison text with baseline; color only if direction has meaning |

### Typography and hierarchy

| Symptom | Fix |
|---|---|
| Everything bold, or five font sizes in one card | Title 500 in `text-title`, rest 400 in `text-description` |
| 48px numbers on every KPI | Head 3 (20/28) or Head 2 (24/32) |
| Several competing focal points | One focus per screen; demote the rest to muted text |
| Inter/Poppins with heavy weights | Onest / Lato / Geist Mono per typography.md |
| Proportional digits jumping in tables | `tabular-nums`, right-aligned |

### Assets and motion

| Symptom | Fix |
|---|---|
| Stock 3D illustrations, astronauts, abstract blobs | No illustration, or a real product screenshot |
| Generic avatars with fake names and stock faces | Initials avatars or real data |
| Fake logos ("Trusted by Acme, Globex") | Remove unless real and approved |
| Floating, pulsing, bouncing elements | Static; motion only for state changes |
| Number count-up and staggered card entrances | Render final values immediately |

### States

| Symptom | Fix |
|---|---|
| Only the happy path exists | Design empty, loading, error, partial, long-content states |
| Empty state with a big illustration and "Let's go! 🚀" | Muted icon, one sentence, one action |
| Full-screen spinner | Skeleton matching the layout |
| Error "Oops, something went wrong" | What happened + what to do + retry |
| Dark mode never checked | Check both themes |

## Scoring

Score each catalog group (spacing/layout, color, icons, copy, badges/counts, data/charts, typography/hierarchy, assets/motion, states):

- 0 = no pattern from this group
- 1 = one or two isolated instances
- 2 = repeated, or the pattern defines the screen

| Total (0–18) | Verdict |
|---|---|
| 0–4 | Ship (fix the stray instances in passing) |
| 5–10 | Fix: run the cleanup procedure below |
| > 10 | Redo: restart from the user's question and the data, keep only content |

## Cleanup procedure

Work in this order. Earlier steps remove noise that makes later decisions look harder than they are.

1. **Normalize spacing.** Snap every gap, padding and radius to the scale. One gap per sibling set.
2. **Go neutral.** Remove gradients, glow, glass, colored shadows and tinted backgrounds. Page = `background`, cards = `surface`, `border-light`, default shadow.
3. **Color only for meaning.** Primary for the main action and selection, status colors for statuses, data colors for series. Everything else neutral.
4. **One line icon set.** Replace emoji and mixed icons with Lucide at 1.8 stroke. Delete icons that don't aid recognition.
5. **Factual copy.** Titles name things; sentence case; no hype, emoji or exclamation marks; numbers with units and baselines.
6. **Hierarchy.** Pick the one focus. Titles `text-title` 500, secondary text `text-description`, sizes from the scale.
7. **Plain counts.** Colored count pills become plain numbers; status pills become dot + label; drop decorative badges.
8. **Readable charts.** Right chart type for the question, axes, ticks, units, legend, no random highlight, no gradient.
9. **Realistic assets.** Real data, real screenshots, initials avatars, or nothing.
10. **Details.** Tabular numbers, truncation, focus rings, empty/loading/error states, light and dark, mobile width.

## Worked example: AI-generated analytics dashboard

Before score: spacing 2, color 2, icons 2, copy 2, badges 2, charts 2, hierarchy 2, assets 1, states 2 = 17 (redo-level, but the content is salvageable, so clean it up step by step).

| Step | Before | After |
|---|---|---|
| 1 Spacing | Card padding 28/32/24px, grid gaps 20 and 14px, 40px hero padding | Card padding 16px, grid gap 12px, sections 24px apart |
| 2 Neutral | Purple-to-pink gradient page, glassy cards, violet glow shadows | `background` page, `surface` cards, `border-light`, default shadow |
| 3 Color | Each KPI card a different tint (purple, teal, orange, pink) | All cards neutral; only the "Failed" status dot is `danger` |
| 4 Icons | 💰 📞 ⏱️ 🔥 on KPI cards, 🚀 in nav, ✨ next to "AI insights" | Lucide `wallet`, `phone`, `timer` at 16px in `text-description` on KPI labels; nav icons Lucide; sparkle removed |
| 5 Copy, title | "Welcome back, Alex! 👋 Here's what's happening" | "Overview" + range selector "Oct 1–28, 2026" |
| 5 Copy, labels | "TOTAL REVENUE", "CALLS HANDLED", tracking .12em | "Revenue", "Calls", "Median handle time" |
| 5 Copy, deltas | "+12%!!" "🔥 Amazing growth!" | "+12% vs September", "−0.4 s vs September" |
| 5 Copy, section | "AI-Powered Insights ✨" | "Calls per day" |
| 6 Hierarchy | 48px gradient numbers, bold labels, three CTAs ("Upgrade to Pro", "Explore", "Get started") | Values Head 3 20/28 in `text-title`, labels Body 14 `text-subtitle`, one primary action "Export CSV" |
| 7 Counts | Nav: red pill "12" on Conversations, green pill "3" on Agents; status column of solid colored pills | Nav: "Conversations 12" with the number in `text-description`; status = 6px dot + "Completed", "Failed", "In progress" (pulsing) |
| 8 Chart | 7 rounded gradient bars, no axes, the fourth bar highlighted bright purple for no reason | Line chart, x-axis Oct 1–28 weekly ticks, y-axis 0–400 calls with 4 ticks, legend "This month" (ink) and "Last month" (dashed `text-helper`), tooltip with exact values |
| 9 Assets | Stock 3D robot illustration, avatars of stock faces "Sarah J." | Illustration removed; table rows show phone numbers and agent names with initials avatars |
| 10 Details | Proportional digits, no empty or error states, dark mode = inverted gradient | `tabular-nums` right-aligned columns, empty state "No calls in this range" + [Change range], error with retry, both themes checked at 390 and 1440px |

After score: 0–1 in every group, total 2: ship.

## Don't

- Stop after step 2 because it "looks clean": copy, counts and charts still lie.
- Replace one decoration with another (gradient → colored border, emoji → colored icon blobs).
- Delete real information while decluttering. Remove decoration, keep data.
