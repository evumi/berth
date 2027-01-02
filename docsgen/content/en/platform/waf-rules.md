---
nav: Custom rules
summary: "Write your own firewall rules: admin pages for the office only, sign-in limits, limits by country"
---
# Custom rules

The built-in rules know common attacks. What is special to your site goes in custom rules.

## Use a ready-made one {#presets}

1. Open the project's **Firewall → Rules** and switch to **Presets**.
2. Pick one, fill in what it asks and add it.

| Preset | What it does |
|---|---|
| Dotfile probes | Stops requests for `/.env` and `/.git` |
| WordPress probes | Safe to add if you do not use WordPress |
| Login rate limit | At most 10 sign-ins a minute from one address |
| Admin allowlist | Only listed addresses reach the admin pages. **A mistake locks you out** |

## Write your own {#write}

1. Select **Add rule** and give it a name.
2. Add conditions: path, method, User-Agent, client IP or country. They must **all** hold.
3. Under **When it matches** start with **Record**. Change it to **Block** after a few days without mistakes.

## The rule does nothing {#troubleshooting}

- **It is set to block, but requests get through.** The environment's **Mode** must be **Block** too.
- **A country condition never matches.** Turn on the [Geographic routing](/docs/platform/geo-routing) plugin first.
- **A rate limit is looser than you set.** Each ingress server counts on its own, so 3 servers may allow 3 times as much.
- **You only want to keep one address out.** You do not need a rule. [Block the IP](/docs/platform/waf-block-ip).
