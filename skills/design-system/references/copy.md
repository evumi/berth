# Copy

Purpose: how interface text sounds and is formatted, from titles and buttons to errors, numbers and translation.

## Voice

- Plain, specific, calm. Say what is there and what to do. The UI is a tool, not a host.
- Write for someone mid-task: the shortest phrase that is still unambiguous.
- Use the user's words for objects ("voice", "environment", "invoice"), and the same word everywhere.
- Second person when addressing the user ("Your plan renews on…"), no first-person "we're so excited".

## Casing and punctuation

- Sentence case for titles, buttons, tabs, labels, menu items, table headers: "Create environment", not "Create Environment" or "CREATE ENVIRONMENT".
- No period on labels, buttons, titles or single-sentence toasts. Use periods in multi-sentence descriptions.
- No exclamation marks. No emoji. No ellipsis except on a command that opens a further step ("Rename…") or an in-progress state ("Saving…").
- Use real quotes and apostrophes, en dash for ranges (10–20), × for dimensions.

## Titles

- Name the page, object or time range: "Conversations", "Billing", "October 2026", "api-gateway".
- Never greetings or slogans: "Welcome back, Sam! 👋" → "Overview" (or no title, if the nav already says it).
- Detail page title = the object's name. Put its type and metadata below in `text-description`.

## Labels

- Nouns, short, specific: "Email", "Region", "Branch". Not "Enter your email address here".
- Placeholders show format, not instructions: "name@company.com", "Search environments". Never use a placeholder as the only label.
- Helper text explains consequences: "Used for invoices. Changes apply from the next billing cycle."

## Buttons and actions

- Verb first, naming the result: "Create environment", "Delete voice", "Download CSV", "Save changes".
- Avoid "OK", "Submit", "Yes", "Click here". In confirmations, the button repeats the action: "Delete 3 files" / "Cancel".
- Destructive actions name the object and say if they can't be undone: "Delete project? This removes 12 files and can't be undone."
- Links say where they go: "View invoice", not "Learn more" five times.

## Numbers

- Always with a unit and context: "1,284 calls", "3.2 s median", "+12% vs last month", "$48.20 this month".
- Comparisons name the baseline: "vs last 7 days", "vs September".
- Round for scanning (1.2k, 3.4 MB) in summaries; show exact values in tables and tooltips.
- Use the locale's number format; never build "1,234" by hand.
- Zero is a number: "0 errors", not "No errors found 🎉".
- Plurals through the i18n library, never `count + "s"`.

## Dates and times

| Context | Format |
|---|---|
| Within the last hour | "3 min ago" |
| Today / yesterday | "Today, 14:32", "Yesterday, 09:10" |
| This year | "Oct 12, 14:32" |
| Older | "Oct 12, 2025" |
| Exact (tooltip, logs, exports) | "2026-10-12 14:32:05 UTC+9" |
| Durations | "1 h 4 min", "2.4 s", "45 ms" |

Show the absolute time on hover for relative times. Always state the time zone where it matters (schedules, logs).

## Errors

Say what happened, then what to do. No blame, no codes alone, no "Oops".

| Bad | Good |
|---|---|
| "Error 500" | "Couldn't save changes. Try again in a moment." |
| "Invalid input" | "Enter a phone number with country code, for example +1 415 555 0100." |
| "Oops! Something went wrong 😢" | "Couldn't load conversations. Check your connection and retry." |
| "Payment failed!!" | "Your card was declined. Update your payment method to keep the plan active." |

- Inline field errors sit under the field in `danger-fg`, 12–14px, and appear on blur or submit, not on every keystroke.
- Include a request ID in `Code xs` when support may need it.

## Empty states

- One sentence about what is missing, one action: "No environments yet. Open a pull request to create one." + [Create environment].
- Filtered empty: "No results for “billing”." + [Clear filters].
- No illustrations of astronauts, no "Let's get started! 🚀", no fake sample data presented as real.

## Banned words and patterns

AI-powered, revolutionary, seamless, supercharge, unlock, unleash, elevate, effortless, magic, next-level, game-changing, cutting-edge, blazing fast, "Pro tip", "New ✨", "Insights" as a vague title, "Oops", "Whoops", "Yay", "Awesome!", "Let's", "Just", "Simply", "Easily".

Also banned: emoji anywhere in UI copy, exclamation marks, all-caps words for emphasis, "+12%!!" style numbers, fake urgency ("Only 2 left!").

## Internationalization

- Every string goes through the translation layer; no hard-coded text in components.
- Never concatenate fragments ("You have " + n + " new " + item). Use full sentences with placeholders and plural rules: "{count, plural, one {# file} other {# files}}".
- Plan for 30–40% expansion (German, French) and up to 200% for very short English labels. Buttons grow; layouts wrap; nothing truncates mid-word in a button.
- CJK text is shorter but taller; don't size containers to English text.
- Don't put text in images. Don't rely on word order for meaning in UI ("of", "by" between variables).
- Format dates, numbers, currency and lists with the locale APIs (`Intl.DateTimeFormat`, `Intl.NumberFormat`, `Intl.ListFormat`).

## Don't

- Greetings, cheerleading or celebration for routine actions ("Great job!", "You're all set! 🎉").
- Title Case Everywhere or ALL CAPS LABELS.
- Vague labels ("Insights", "Stuff", "Manage") or marketing taglines inside product screens.
- Numbers without units or baselines, percentages with exclamation marks.
- Error messages that only say "Something went wrong".
- The same action named three ways ("Remove", "Delete", "Trash") on one product.
