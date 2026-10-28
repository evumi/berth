# Data visualization

Purpose: how to choose, build and color charts, KPIs and tables so data is read correctly at a glance.

## Start from the question

Decide what the user should read first, then pick the simplest form that answers it.

| Question | Form |
|---|---|
| What is the value now? | A single number with unit and comparison |
| How did it change over time? | Line chart (area only for one cumulative series) |
| How do a few categories compare? | Horizontal bar chart, sorted by value |
| What is it made of? | Stacked bar (one bar per period) or a sorted list with percentages |
| How is it distributed? | Histogram or box plot |
| Do two measures relate? | Scatter plot |
| Exact values, many attributes | Table |
| Progress toward a limit | Progress bar with "used / total unit" text |

Avoid pie and donut charts beyond 3 slices, gauges, radar charts, and 3D anything. If the chart would have one bar or one point, show the number.

## Anatomy

Every chart has:

- A title that states the measure and range: "Calls per day, Oct 1–28".
- A y-axis with 3–6 ticks at round values starting at zero for bars, units in the tick labels or axis title ("ms", "$", "%").
- An x-axis with readable ticks (no 45° rotated labels; thin them out or abbreviate: "Oct 7").
- A legend whenever there are two or more series, placed top-left above the plot, with dots that match series colors exactly. With one series, the title is the legend.
- Gridlines: horizontal only, 1px `border-light`. No vertical gridlines, no chart border box.
- Tooltip on hover/focus: date, series name with dot, exact value with unit, in a popover surface.
- Text: tick labels Description 12/16 in `text-description`, tabular figures; values Body 14 in `text-title`.

## Series palette

Derive series colors from existing roles. Never add unrelated hues.

| Order | Role | Light | Dark |
|---|---|---|---|
| 1 | text-title (ink) | `#161616` | `#e5dcd9` |
| 2 | info | `#027fff` | `#027fff` |
| 3 | success | `#00b489` | `#00b489` |
| 4 | warning | `#ff8e1d` | `#ff8e1d` |
| 5 / "Other" | text-helper or fill-strong | `#9f928e` | `#877a76` |
| Comparison period | text-helper, dashed line | `#9f928e` | `#877a76` |

- `danger` is reserved for errors, failures and negative deltas. Don't use it as "series 5".
- When series have status meaning (succeeded / failed / pending), use the matching status colors regardless of order.
- Maximum 5 series in one chart. More → keep the top 4, group the rest as "Other", or use small multiples.
- Single-series charts use ink (or `text-subtitle` bars) only. Color is for distinguishing, not decorating.
- Lines 1.5–2px, no smoothing that invents peaks (monotone interpolation at most). Points only on hover or for sparse data.
- Bars: 2–4px top radius at most, gap ≥ 25% of bar width.
- Check every series against the background at 3:1 and do not rely on hue alone: different dash patterns or direct labels for colorblind users.

## Highlights

- Highlight only with meaning: the current period, a selected item, a threshold breach. Say why in the title or an annotation ("Today", "Over limit").
- Highlighted element uses ink; the rest uses `fill-strong`. One highlight per chart.
- Thresholds and targets are a dashed `border` line with a label.

## Single-number KPIs

Anatomy: label (Body 13–14, `text-subtitle`, optional 16px muted icon) → value (Head 3 20/28 or Head 2 24/32, `text-title`, tabular) → comparison (Description 12, `text-description`).

| Before | After |
|---|---|
| "REVENUE" / "$48K" / "+12%!!" in green with an up-arrow emoji | "Revenue" / "$48,210" / "+12% vs September" |

- The comparison names its baseline. Color the delta only if a direction is clearly good or bad for this metric, and use `success-fg` / `danger-fg` text, never a filled pill.
- A sparkline is allowed under the value if it has the same range as the comparison; no axes needed for sparklines, but no fake data either.
- 3–4 KPIs per row at most. Each must be a decision driver, not filler.

## Tables vs charts

- Use a table when users look up or compare exact values, sort, or act on rows.
- Use a chart when the shape (trend, outlier, proportion) matters more than exact values.
- Often both: a chart for the shape, the table below for detail. Don't repeat the same numbers in three cards, a chart and a table.
- Table numbers: right-aligned, tabular, consistent decimals per column, units in the header ("Duration (s)").

## States

- Loading: skeleton of the axes and plot area, not a spinner in a blank box.
- Empty: keep the axes, show "No calls in this range" centered, offer a wider range.
- Partial data: mark incomplete periods (dashed segment for "today so far").
- Error: one sentence and a retry; keep the card's size.

## Don't

- Decorative charts with random or placeholder data, or a randomly highlighted bar.
- Gradient fills, glowing lines, drop shadows on series, 3D bars, animated count-ups.
- Rainbow palettes, one color per bar for no reason, purple-to-pink ramps.
- Missing axes, units or legend; legends whose colors don't match the series.
- Dual y-axes (split into two charts).
- Truncated bar axes that exaggerate differences.
- Donut charts with a big number in the middle as the only content.
