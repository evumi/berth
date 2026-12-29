---
nav: Login and multiple panels
summary: How to sign in, sign in without a browser, and switch between panels
---
# Login and multiple panels

`berth login` signs the CLI in to one panel. No password is entered in the terminal.

## Sign in {#login}

```bash
berth login --panel https://berth.example.com
```

Your browser opens a page to confirm. Approve it and you are signed in. The CLI can never do more than you can in your organizations.

To allow only some organizations or permissions, select **Customize access** on that page.

High-risk permissions, such as approving releases, are not included by default. Ask for them with `--scopes`, then tick them on the page:

```bash
berth login --panel https://berth.example.com --scopes deploy:approve
```

## Without a browser: --device {#device}

For SSH sessions and machines without a browser:

```bash
berth login --panel https://berth.example.com --device
```

Open the printed verification URL on another device and check that it shows the displayed code. A device login covers one organization by default and shows where the request came from. Both flows time out after ten minutes and can be canceled with Ctrl-C. A denied, expired or timed-out request ends with a message saying so, and `berth login` starts a new one.

## Multiple panels {#panels}

The first login becomes the saved default panel. Later commands reuse it without `--panel`, including in new terminals. Logging in to another panel does not change the default.

```bash
berth panel list                              # saved logins; current marks the default
berth panel use https://other.example.com     # switch once, remember for later commands
berth panel current                           # show the saved default
```

The selection is stored as `current_panel` in `config.json` in the CLI configuration directory, separately from per-panel credentials. On macOS this is `~/Library/Application Support/berth/config.json`. All panel commands accept `--config-dir` or `BERTH_CONFIG_DIR`.

## Environment overrides {#env}

The panel is chosen by `--panel`, then `BERTH_PANEL`, then the saved default. Neither a one-off `--panel` nor the environment changes the saved selection.

```bash
export BERTH_PANEL=https://berth.example.com   # optional panel override
export BERTH_ORG=org_example                   # optional defaults
```

`BERTH_PROJECT`, `BERTH_SERVICE` and `BERTH_ENV` work the same way. Organization, project, service and environment values are IDs, not display names; `--org`, `--project`, `--service` and `--env` fall back to these variables.

Unset `BERTH_PANEL` to follow the saved default again (`unset BERTH_PANEL` in bash and zsh, `set -eU BERTH_PANEL` for a fish universal variable).

## Sign out {#logout}

```bash
berth logout
```

Logout revokes the grant on the panel before it removes the local credentials. If the panel cannot be reached, the credentials are kept for a retry. `berth logout --local` removes only the local file and does not revoke the grant; revoke it in the panel's settings.

Only HTTPS panel origins are accepted, except HTTP on loopback addresses for local development.
