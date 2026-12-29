# Berth CLI

A standalone Go module for the Berth panel's public HTTP/OAuth API. It does not import the panel, agent, or application SDK packages. Requires a panel with CLI OAuth support (v0.0.34 or newer).

## Build and install

From this directory:

```bash
go build -o berth ./cmd/berth
```

Or from the repository root:

```bash
make build-cli
```

Tagged releases include `berth-{linux,darwin,windows}-{amd64,arm64}` (Windows binaries end in `.exe`) and their checksums in `SHA256SUMS`. Download the matching binary, verify its checksum, rename it to `berth` (or `berth.exe`) and place it on PATH. Public binaries and signed checksums are available from `https://releases.evumi.dev/berth/<tag>/`.

## Sign in

```bash
berth login --panel https://berth.example.com
```

The default flow opens the browser and uses authorization code + PKCE with a random-port callback bound to `127.0.0.1`. The browser shows a one-click review: the default permissions in every organization you belong to, with your role in each (`--device` covers one organization by default and shows where the request came from). You approve it yourself; no one else is asked, because the CLI can never do more than your role allows in an organization. **Customize access** narrows organizations or permissions, or adds others, including high-risk ones. No password is entered in the terminal.

For SSH sessions and machines without a browser:

```bash
berth login --panel https://berth.example.com --device
```

Open the printed verification URL on another device and check that it shows the displayed code. While waiting, the CLI says when the request expires. Both flows time out after ten minutes and can be canceled with Ctrl-C; a denied, expired or timed-out request ends with a message saying so, and `berth login` starts a new one. `--name` sets the machine label. `--scopes` accepts comma- or space-separated permissions; the browser consent page remains the final authority. High-risk permissions are not requested by default.

The first login becomes the persisted default panel. Later commands reuse it without
`--panel`, including in new terminals. Logging in to another panel does not change the default.

```bash
berth panel list                              # saved logins; current marks the default
berth panel use https://other.example.com     # switch once, remember for later commands
berth panel current                           # show the saved default
```

The selection is stored as `current_panel` in `config.json` in the CLI configuration directory,
separately from per-panel credentials. On macOS this is
`~/Library/Application Support/berth/config.json`; all panel commands accept `--config-dir`
or `BERTH_CONFIG_DIR`. The file is written atomically with mode 0600 and configuration writes
are serialized across CLI processes.

**Upgrading an existing installation:** existing credentials are reused without signing in
again. If there is one old login and no configuration, the CLI automatically saves that panel
as the default. If there are multiple old logins, run `panel list` and `panel use <URL>` once;
the CLI does not guess. A saved default stays selected until you explicitly switch it, even
after logout; commands then ask you to sign in, rather than falling back to another panel.

The precedence for ordinary commands is `--panel`, then `BERTH_PANEL`, then the saved default.
Neither a one-off `--panel` nor the environment changes the saved selection. `panel current`
shows the persisted selection; `panel use` warns if `BERTH_PANEL` still overrides it.
Unset that environment variable to follow the saved default (`set -eU BERTH_PANEL` for a
fish universal variable, or `unset BERTH_PANEL` in bash/zsh).

Optional overrides and resource defaults:

```bash
export BERTH_PANEL=https://berth.example.com  # optional panel override
export BERTH_ORG=org_example        # optional defaults, also BERTH_PROJECT, BERTH_SERVICE, BERTH_ENV
```

## Commands

Commands are `berth <group> <verb> [flags]`. `berth help` lists the groups and `berth help <group>` every command of a group with its route, flags and the OAuth scope it needs. Organization, project, service and environment values are IDs, not display names; `--org`, `--project`, `--service` and `--env` fall back to `BERTH_ORG`, `BERTH_PROJECT`, `BERTH_SERVICE` and `BERTH_ENV`.

`berth link --org org_example --service svc_example --env env_example` saves the same defaults for a directory in `.berth/project.json`. The CLI looks for it up to the repository root or your home directory; flags and `BERTH_*` variables come first, and for `berth publish` an existing `.berth/site.json` does too. The file can come from someone else's repository, so it is limited:

- Its panel is used only when you are signed in to that panel, and never with `BERTH_TOKEN`. Otherwise the CLI says so and uses your default panel.
- Its IDs apply only next to matching ones. `--service svc_other` does not use the linked environment.
- Commands that change or remove something in place (`service delete`, `variable set`, `sql --write`) need their target as a flag or `BERTH_*` variable.

`berth ci setup`, run in a clone of a repository, writes a GitHub, GitLab or Gitea pipeline that runs the tests and then deploys the service built from that repository. It fills in the panel and all IDs, shows a plan and asks before it changes anything (`berth ci setup --help`).

`berth status` shows the instances, recent deployments and domains of the default or given service, as text or with `--json`. `berth completion bash|zsh|fish` prints a completion script (`berth completion --help`).

| Group | What it covers |
|---|---|
| `org` | organization, quota, members, invitations, audit log, notifications, deployment `regions`, backup target, default release policy (`release-policy`, `-set`, `-delete`), releases waiting for approval (`approvals`) |
| `project`, `environment`, `preview`, `template` | projects and their settings, project release policy (`release-policy`, `-set`, `-delete`), environments, fork approval, resume, share links, compose and template imports |
| `service` | create, update (every service field as a flag, `--autoscale` JSON for autoscaling), `scale` (saves replicas, CPU or memory), `scale-now` (applies a replica count to the running service without a redeploy), `scale-events`, `pause` and `resume` (stop a service everywhere without deleting anything, and start it again), delete, readiness `check`, instances, `terminal` (shell in a running instance, by `--instance` or the newest healthy one of `--service`), metrics, links, backups, preview database mode, deployment regions (`placement`, `placement-check`), volume moves between nodes (`node-migrations`, `node-migrate`, platform admin), `migrate-backend`, database volume size (`storage`, `storage-set`), `org-share`, edge `cache` (`cache-set`, `cache-purge`), `geo` routing, `backup-schedule-preview` |
| `publish`, `static` | Publish a directory, archive, single file or inline JSON. Patch files, compare versions and fork artifacts. Inspect snapshots with `static files` and `static file-read`. |
| `deployment`, `logs` | queue (`deploy`, `--wait` follows the build to its outcome), list, inspect, roll back (`--wait` too), cancel, `approvals`, `approve` and `reject` for releases held by a release policy, build `log`, `watch` a deployment, stream container logs |
| `variable`, `config` | environment variables (hidden by default, `reveal` with `secrets:reveal`), configuration documents and versions |
| `org-variable` | organization variables inherited by services (`set`, `update`, `delete` print the services to redeploy; `affected`; `reveal` with `secrets:reveal`); `variable inherited` shows what a service inherits |
| `domain`, `https`, `registry`, `github` | custom domains, DNS providers and certificates, image pull credentials, GitHub App connections |
| `git` | GitLab and Gitea connections: `connections`, `connect`, `rotate` (new token), `rename`, `disconnect`, `repos`; `service create/update` and `worker create` take `--git-connection` and `--git-repo` |
| `database`, `d2`, `sql` | connection metadata and credential reveal, external access, members, workbench browse and one-shot SQL (`database query`), imports from a URL (`import-url`, `import-start`, `import-cancel`; file uploads go through the web UI); `sql` runs a statement, a file, piped stdin or an interactive prompt |
| `cron`, `kv`, `queue`, `alarm`, `capability`, `api-token`, `storage`, `worker` | platform capabilities of a project, the project Valkey's members and regions (`capability valkey-members`, `valkey-regions`), managed storage standbys and their read roles (`storage standbys --read-nodes`), storage clusters (`storage cluster-set`, `member-remove`, `member-replace`, `cluster-repair`), migrating single-node storage into a cluster (`storage migrate`, `migrate-cancel`, `archive-rollback`, `archive-delete`) and a bucket's CDN cache (`storage bucket-cache`, `bucket-cache-set`, `bucket-cache-purge`); `queue` and `kv` commands take `--region` for the Valkey cell of a regional project, and `queue create` / `update` take `--route-to-consumers` |
| `node`, `platform`, `update` | platform administration (`platform:admin`): nodes (including `--runner`, `--dedicated-ci`, `--cost-tier`), ingress promotion (`node ingress*`), edge logs, panel moves (`node panel-move*`), accounts, mail, GitHub App (including `--enable-runners`), trusted Git hosts (`git-trusted-hosts`, `-set`), HTTPS, node cleanup, storage cleanup, panel domain, WAF (`platform waf*`, including `waf-events` across organizations), JavaScript runtime (`moe`), geo routing, edge cache and overview, panel and agent self-update |
| `cloud` | multi-cloud elastic compute (`platform:admin`): cloud providers (`provider-list`, `provider-create` / `provider-update` with `--credentials-file`, `provider-validate`, `provider-regions`, `provider-instance-types`), machine pools (`pool-*`), elastic VMs (`machine-list`, `machine-provision`, `machine-drain`, `machine-delete`), and emergency `kill-switch` / `kill-switch-set` |
| `runner` | organization GitHub Actions self-hosted runners: routing profiles (`profile-list`, `profile-create`, `profile-update`, `profile-delete`) and job history (`job-list`, `job-cancel`) |
| `waf` | a project's web application firewall: settings, rule presets (`presets`, `preset-apply`), custom rules (`rule-add`, `rule-update`, `rule-remove`), rule exclusions, events and stats |
| `script` | JavaScript extensions: project script versions, bindings, tests and signed webhooks; organization notification templates |
| `alert`, `uptime`, `log-drain` | alert rules and incidents, uptime monitors, OpenTelemetry log drains |
| `api` | any `/api/v1` route |
| `self-update` | install the latest signed release of this CLI (`--check`, `--version vX.Y.Z`) |

Single-word shortcuts remain: `projects`, `services`, `environments`, `deploy`, `logs`, `ssh`, `nodes`, `templates`, `updates`, `approvals`.

```bash
berth services --project prj_example
berth deploy --service svc_example --env env_example --ref 0123abc --wait
berth deployment watch --deployment dep_example --plain
berth logs --service svc_example --env env_example --follow --plain
berth ssh --service svc_example
berth sql --service svc_database --query "select count(*) from users"
berth projects --table
berth variable set --env env_example --key API_KEY --value-file ./api-key.txt
berth service scale --service svc_example --replicas 2 --memory 1024
berth service scale-now --service svc_example --replicas 4
berth service pause --service svc_example
berth service resume --service svc_example
berth service update --service svc_example --autoscale '{"min":2,"max":6,"cpu_percent":70}'
berth deployment approve --deployment dep_example --comment "checked the diff"
berth cron create --project prj_example --service svc_example --name nightly --schedule "0 3 * * *" --command node,scripts/cleanup.js
berth kv set --project prj_example --env env_example --key flag --value on
berth storage upload --project prj_example --bucket bkt_example --key img/a.png --file ./a.png --content-type image/png
berth service create --project prj_example --name files --image ghcr.io/x/y:1 --registry-credential cred_example --volume data:/data --stateful
berth worker save --project prj_example --dir ./worker --revision abc123
berth node drain --node node_example
```

`deploy` queues a build and prints the deployment JSON. With `--wait` (also on `deployment rollback`) it writes the build log to stderr until the deployment reaches a final status, prints the final deployment JSON and exits non-zero unless it went live; a dropped stream is reopened and the log continues where it stopped; Ctrl-C stops following, not the deployment. `--ref` selects a commit SHA (7 to 40 lowercase hexadecimal characters); branch and tag names must be resolved to a SHA first. `--mode redeploy` reuses the live image and cannot be combined with `--ref`. `--image repository@sha256:digest` deploys that image of the repository the service already uses.

Flags map one to one onto the route's JSON fields; bodies that are easier to write as a file take `--data-file FILE` (`-` for stdin), on which body flags are merged. Boolean flags are sent only when given (`--enabled`, `--enabled=false`), so a PATCH changes nothing you did not name. Lists take comma-separated values; JSON-valued flags (`--protection`, `--document`, `--items`, `--cors`, `--headers`) take a JSON literal. A secret value can usually be read from a file instead of the command line: `--value-file` (variables), `--token-file`/`--key-secret-file` (`https provider-set`, `platform https-provider-set`); `-` reads stdin. `--token`/`--token-file` and `--key-secret`/`--key-secret-file` are exclusive.

Git access tokens (`git connect`, `git rotate`) have no `--token` flag at all. Pass `--token-env VAR` (the variable's name), `--token-file FILE` (`-` for stdin), or give neither: a terminal gets a hidden prompt and piped stdin is read as the token. `berth git connect --provider gitlab --url https://gitlab.com` asks for the token; `echo "$TOKEN" | berth git rotate --connection gcn_example` replaces one. `git connections --table` shows each token as `••••` and its last four characters; `git repos --table` marks repositories where Berth cannot create the webhook. These commands, and `git rename` (same route as `rotate`), are never offered over MCP, so a token cannot reach a model; MCP can list connections and repositories and disconnect one.

### Pause and resume

`service pause` stops a service's containers in every environment (production and previews) and keeps them stopped. Nothing is deleted: settings, variables, domains, volumes, backups and deployment history stay, and its hostnames answer `503 SERVICE_PAUSED`. It prints the service and what was stopped (`containers_stopped`, `containers_queued`, `deployments_cancelled`). While a service is paused, `deploy`, `service scale-now` and `deployment rollback` are refused with `409 service_paused`; pushes, previews, cron jobs and autoscaling do not start it.

`service resume` clears the pause and queues one deployment (trigger `resume`) per active environment the service ran in, from the image of its last live deployment, without a rebuild. It prints the service and those deployments; follow one with `berth deployment watch --deployment ID`. Resuming a service that is not paused is a `409`. Both commands need the `deploy` scope and the member role, and both are available over MCP through `berth_write`.

### Scaling and release controls

`service scale-now --replicas N [--env ID]` saves a fixed replica count (1-20) and adds or removes instances of the live production version at once, without a redeploy. It applies to production only: a preview `--env` is refused with `422`. It returns the scale deployment (trigger `scale`). That deployment never goes live: it ends `superseded`, so `--wait` is not offered. It is refused with `409` while autoscaling is on, while another deployment of the service runs, while a canary is in progress, and for services with volumes, DuckDB or databases. `service scale` is a plain service update of replicas, CPU or memory; while autoscaling is on the panel keeps the autoscaler's replica count. `service scale-events` lists replica changes and the autoscale decisions the panel could not carry out.

`service update --autoscale JSON` sets `{min, max, cpu_percent, memory_percent, qps_per_replica}` (at least one target) and replaces the whole setting; `--autoscale null` turns it off. `service create` takes the same flag.

A release policy limits releases to production: who may release, how many approvals, freeze windows. `org release-policy-set` and `project release-policy-set` replace the whole policy (a field left out takes its default); put `freezes` in a `--data-file` or pass `--freezes JSON`. The project policy replaces the org default as a whole. Self-approval is allowed by default: whoever may approve can approve a release they created, or leave it to someone else; `--forbid-self-approval=true` makes someone else approve it. A release held for approval stays `queued` with `awaiting_since` set. `deployment approvals` shows who decided and whether you may; `deployment approve` and `deployment reject` take an optional `--comment`; `approvals` lists every held release of the org. Owners can release past a policy with `--override-reason TEXT` on `deploy`, `deployment rollback` and `worker deploy`; a freeze answers `409 release_frozen` otherwise. Approving, rejecting and overriding need the scope `deploy:approve`, which `berth login` never requests by default: `berth login --scopes deploy:approve`.

### HTTPS certificates

DNS providers and certificate requests are organization-scoped: `https get`, `https provider-set`, `https provider-test`, `https request` and `https retry` all take `--org` (see [docs/DNS-PROVIDERS-AND-DB-TLS.md](../docs/DNS-PROVIDERS-AND-DB-TLS.md)). `https get` also lists DNS providers the platform has shared into the organization (`source: platform`), read-only. `https request --names a.example.com,b.example.com` omits `--provider` by default: the panel matches a provider by DNS zone on its own, failing with `422 no_provider_for_zone` (no provider owns that zone) or `422 ambiguous_provider` (more than one does; the error prints the candidate provider ids to resubmit with `--provider`). Requesting a name through a platform-shared provider additionally requires that name to already be on one of the organization's services, or `422 shared_name_not_owned`. When a zone moves to another DNS host, `https certificate-provider --certificate <id> --provider <id>` changes which provider renews an existing certificate (an issued one keeps serving; its next renewal uses the new provider), and `https provider-delete --provider <id> [--replace-with <id>]` deletes a provider, moving its certificates to the replacement first (`409 provider_in_use` without one while certificates use it). The platform has the same two as `platform https-certificate-provider` and `platform https-provider-delete`, and `platform https-default-provider --rebind-certificates` moves the certificates on the previous default along with the switch. The older per-project commands (`https project-status`, `https project-provider`, `https project-provider-test`, `https project-request`, `https project-retry`) keep working against the same organization configuration, filtered to one project; they are deprecated in favor of the commands above.

`platform https-provider-set --shared-orgs org_a,org_b` shares a platform DNS provider into those organizations' own certificate requests (whole-list replace; omit to keep the current list, `--shared-orgs ""` revokes every share). `platform https-db-certificate --enabled` turns the automatic `*.db.<base domain>` wildcard certificate on or off; database external access with `tls_issuer: platform` depends on it being issued. `platform orgs` lists every organization (id, name, slug, created_at) to look up the ids `--shared-orgs` takes.

### Custom domain DNS

When one of the organization's own DNS providers manages a custom domain's zone, the panel writes the domain's DNS records itself. `domain list` and `domain dns-check` show how that stands in each domain's `dns_auto`: `status` (`created`, `existing`, `conflict`, `no_permission`, `no_provider`, `failed`, `off`, ...), the provider and zone, and for `no_permission` whether the credentials may not edit records (`reason: edit`) or cannot see the zone (`reason: zone`).

```bash
berth domain dns-auto --service svc_example --domain dom_example --enabled         # turn on, and write the records now (retry)
berth domain dns-auto --service svc_example --domain dom_example --enabled=false   # turn off: the records Berth added are deleted
```

`domain dns-auto` asks for confirmation in MCP clients: it changes records in the organization's DNS zone. Only records Berth created are ever changed or deleted.

### Notifications

`org notifications-test --channel <id> --event deployment.failed` sends one made-up event to a saved channel (webhook, Slack, Telegram, Honk, ...) and prints whether it was delivered; `--state` picks `firing`, `reminder` or `resolved` for alert events and `--format widget` tries a Telegram card. The channel does not need to subscribe to the event.

### Export and import

`export` (alias of `org export`; scopes `projects:read`, `services:read`, `variables:read`) writes a `BerthExport` file of projects, services, production variable names and custom domains to stdout or `--output FILE` (never overwriting). Values are left out unless `--include-values --passphrase-file FILE` is given (scope `secrets:reveal`): the panel then seals them with that passphrase, so the file never holds plaintext. `import` (alias of `org import`) sends a JSON or YAML export file: `--dry-run` prints the plan (`create`, `update`, `unchanged` or `conflict` per resource), and the same command without it applies it. `--conflict skip|overwrite|rename` decides what happens to resources that exist and differ (default `skip`); `--into-project ID` targets an existing project; `--passphrase-file` opens encrypted values (a file with encrypted values, or a passphrase, needs scope `secrets:reveal`). Passphrases are read from a file or stdin, never the command line, and `--file -` cannot be combined with `--passphrase-file -`. A file whose settings were edited after the export cannot use its encrypted values. See [docs/API.md](../docs/API.md) "Export and import".

```bash
berth export --org org_a --projects prj_shop --include-values --passphrase-file pass.txt --output shop.json
berth import --org org_b --file shop.json --passphrase-file pass.txt --dry-run
berth import --org org_b --file shop.json --passphrase-file pass.txt --conflict overwrite
```

### Database external access

`database external-access --tls-issuer self_signed|platform` picks the certificate source (default `self_signed`; omit to keep the saved value). `platform` requires a base domain, a platform default DNS provider and the platform's `*.db.<base domain>` certificate to already be issued (`409 certificate_pending` otherwise). `database external-dns-check` compares the platform hostname's DNS answer against the database's own node, and only applies while `tls_issuer` is `platform`. `database ca` returns `404 publicly_trusted` instead of a PEM file once `tls_issuer` is `platform`: that certificate chains to a public root, so there is nothing to pin.

Other scoped API routes can be called explicitly:

```bash
berth api --path /me
```

```bash
berth api --method PATCH --path /orgs/org_example/projects/prj_example --data-file project.json
```

All data commands print JSON; add `--table` for a table (one row per item, `id` and `name` first, nested values summarized, the paging cursor after the rows). `logs` and `deployment watch` print one JSON object per server-sent event (`{"event", "data"}`), or text with `--plain`. A `logs --follow` whose connection breaks resumes on its own from the last line shown (`since=` that time, no `tail`), waiting 1 s, 2 s, ... up to 30 s between attempts and giving up after 10 drops in a row; lines the node resends for that second are shown once. `--no-reconnect` stops at the first drop; a stream the server ends is over either way. `deployment log`, `cron run-log` and `database ca` print text as it is. `storage download` writes to stdout or `--output FILE` (never overwriting), `storage upload` sends a regular file of at most 256 MiB with the Content-Type you give. `worker save --dir DIR` packs a directory's text files (`.git`, `node_modules`, `.berth`, symlinks left out) under the editor limits, or the app limits with `--app`, and refuses a binary file or an oversized source before sending.

`service terminal` (alias `ssh`) opens an interactive shell over the panel's WebSocket in `--instance ID`, or without it in the newest healthy instance of `--service` (in `--env`, default production) on an online node: the local terminal goes into raw mode, resizes are forwarded, and the command exits with the shell's own status. It needs the `terminal` scope, a step-up scope that asks for your password on the consent page (`berth login --scopes terminal`), and an owner role or `terminal_for_members`. `service diagnostics --instance ID` prints the engine's read-only view of an instance (state, exit code, image digest, redacted command, mounts, ports, memory, CPU, processes) and works for images without a shell; same scope and roles as the terminal. Input and output are never logged by the CLI. API requests stay within `/api/v1` on the selected panel and do not follow redirects. Mutating API commands execute immediately. Authorization is enforced by the panel's granted scopes and organization membership: a `403` names the scope to grant on the next `berth login --scopes ...`.

`sql --org ID --service ID [--env ID]` runs SQL on a database service through the workbench route (scope `databases:query`, a step-up scope): one statement with `--query`, one from `--file` (`-` for stdin), piped stdin as one statement, or on a terminal a `berth>` prompt where statements end with `;` and `\q` quits. Statements are read-only unless `--write` is given; every write is confirmed by typing `yes`, or with `--yes` in scripts. Results print as an aligned table (`NULL` for nulls, long cells cut), or as the panel's JSON with `--json`. `database query` remains the one-shot spec command.


`login` requests the panel's default scopes, the read/write scopes of everyday work (projects, services, deploys, logs, variables, previews), which the one-click consent grants. `org:admin`, `projects:delete`, `deploy:approve`, `capabilities:write`, `capabilities:reset` and `api_tokens:write` are not requested by default. To get one, run `berth login --scopes org:admin` (comma- or space-separated; the defaults are always requested too): the one-click review lists each requested extra as an unchecked box, granted only when you tick it. When you are already signed in, this starts a new sign-in that offers your current permissions again (extras unchecked: tick the ones you still want), and other commands keep using the current sign-in while the browser is open, the old sign-in is revoked once the new one is saved, and the CLI then reports what changed (another account, permissions no longer granted, fewer organizations); a plain `berth login` while signed in refuses and says so. A `403` that names a missing scope prints that command. High-risk permissions (`secrets:reveal`, `databases:read`, `databases:query`, `terminal`, `platform:admin`) are never requested by default: pass them with `--scopes` when you need `variable reveal`, `database reveal`, the workbench, `kv`, queue messages, storage objects or the `node`, `platform` and `update` groups. `variable reveal` and `database reveal` print the secret once to stdout and are audited by the panel.

## Publish a static site

Run these commands from your project directory with the panel selected.

```sh
berth publish ./dist --org org_example --project prj_example --name docs
berth publish -m "Update docs"
berth static files --org org_example --deployment dep_example
berth static file-read --org org_example --deployment dep_example --path assets/app.js
```

The first command creates a public static service. An explicit `--project` or `--name` without `--service` requests a new site even in a linked directory. To update an existing site, use `--service svc_example` or reuse the saved target with `berth publish`. Add `--env` to target a specific environment. The default is production.

Publishing needs `deploy`. Creating a site, editing metadata or setting `--ttl`, `--spa`, `--clean-urls`, `--auto-viewer`, `--auto-evumi` or `--directory-listing` also needs `services:write`, including explicit zero and false values. Following the stream needs `logs:read` and reading a snapshot needs `services:read`.

`berth publish` (also `berth static publish`) accepts a directory, a .zip, .tar or .tar.gz archive, or a single file. Directories are packed according to `.berthignore`. Paths inside the selected folder are preserved, even when it contains only `assets/app.js` or `docs/intro.html`. Publish only a directory of public assets. The CLI skips `.git`, `.berth` and OS metadata and rejects links. The server checks archive contents, with limits of 20,000 files, 32 MiB per file and 256 MiB per bundle. A directly uploaded HTML file becomes `index.html`. Use `--auto-viewer` to preview an asset, `--directory-listing` for folder indexes, or `--spa` and `--clean-urls` to configure routing. A lifetime such as `--ttl 24h` or `--ttl 7d` expires the site automatically. Use `--ttl 0` to clear it.

Directory uploads in the CLI and browser share the same `.berthignore` rules. Patterns use Go `path.Match` syntax per path component. For example, `[Dd]rafts/` skips both directory names and `assets/**/*.map` excludes maps at every depth under `assets`. A later `!` pattern can include a file only if its parent directories are included.

The CLI saves the input path and deployment binding in `.berth/site.json` in the working directory, or next to an outside input. The next `berth publish` reuses it and checks whether the live version changed. `.berth/site-hashes.json` next to it is a cache of the published files, so the next publish of a directory sends only what changed. Deleting it is safe. Without a saved deployment for this service and environment, publishing requires an empty site by default.

The CLI records accepted uploads separately from the last confirmed live version. If an upload fails or is cancelled, the previous version remains the base. If the panel confirms that the pending upload went live, the CLI can retry once against that exact ID. Changes from other publishers still produce a conflict.

To bind an existing live site or resolve `version_conflict`, review the live snapshot using the deployment ID shown in the error. Reconcile any changes, then publish against that ID.

```sh
berth static files --org org_example --deployment dep_live
berth publish ./dist --org org_example --service svc_example --base-deployment-id dep_live
```

The publish still fails if the live version changes again. If another deployment is pending, wait for it to finish and check the live ID again. Use `--force` only for an intentional overwrite. It skips the version check and content deduplication and cannot be combined with `--base-deployment-id`.

The default output is the live HTTPS URL on stdout and progress on stderr. Use `--json` for deployment metadata or `--no-wait` to return the accepted deployment immediately. If the token lacks `logs:read`, the CLI prints a warning and returns the accepted deployment as JSON. Check that its status is `live` before announcing success.

For CI, `berth deploy --dir ./dist --wait` still works with an explicit service and no state file. For generated content, `berth static publish-files --service svc_example --data-file site.json` accepts a JSON object with a `files` array of `{path, content, encoding?}` entries. The encoding is `utf8` or `base64`. The CLI prints file bytes unchanged. MCP represents binary reads as base64 within the result limit.

### Traffic and analytics

```sh
berth static list --org org_example --project prj_example --range 7d
berth static stats --org org_example --service svc_example --range 30d --table
berth service update --org org_example --service svc_example --auto-evumi=false
```

Both read commands need `services:read` and default to seven days. `static list` includes accessible projects in the organization unless you select one with `--project` or `BERTH_PROJECT`. `static stats` prints the edge traffic summary as JSON or a table, including page views, estimated visitors, requests and bytes. Use `--env` to select another environment. The available stats windows are `today`, `24h`, `7d`, `30d`, `90d`, `180d`, `1y` and `3y`. Multi-day visitor counts sum daily estimates.

Edge traffic is available independently of Evumi. To opt into automatic Evumi analytics, pass `--auto-evumi` to `publish`, `static publish-files`, `static patch`, `sandbox publish`, `service create --kind static` or `service update`. Use `--auto-evumi=false` to opt out. Omitting the flag keeps an existing site's choice or uses the panel default for a new site. On first publish, the CLI sends your choice and any positive TTL when creating the site. Automatic tracking needs `services:write` and, if analytics is off for the project, `capabilities:write`. Each service needs its own Evumi authorization to collect data. You can still publish and read Edge reports without Evumi.

Platform administrators can use `org update --max-static-sites 50 --max-static-mb 1024` to limit static site count and storage in MiB. `--max-services` excludes static sites. Set any of these limits to `0` to inherit the platform default.

### Edit and remix artifacts

When creating a new site from one file, `berth publish` selects `doc` for Markdown, `data` for CSV, TSV or JSON, and `diagram` for SVG. These defaults enable the viewer. The same detection applies to a directory with just one file after ignore rules. A new upload to an existing site keeps its settings unless you pass overrides.

```sh
berth publish report.md --org org_example --project prj_example --name report --title "Weekly report" --tags team,metrics
berth static patch --file report.md=report.md --file images/chart.png=chart.png --delete obsolete.md -m "Correct totals"
berth static diff --org org_example --service svc_example --from dep_old --to dep_live
berth static fork --org org_example --service svc_example --deployment dep_live --name report-copy --wait
```

`static patch` sends only the changed files. Repeat `--file path=localfile` or `--delete path` as needed. The CLI encodes binary files as base64. The complete JSON request must fit in 16 MiB. Alternatively pass `--data-file changes.json` with `upsert` and `delete` arrays. A patch uses the organization, service, environment and last confirmed deployment in the current directory's `.berth/site.json`. It works even when the original build directory is missing. The CLI follows deployment logs by default and saves the new live ID. Use `--no-wait` for the accepted deployment or `--json` for metadata.

For a first patch, pass `--org` and `--service`. The panel checks that the live snapshot it read at the start has not changed. Pass `--base-deployment-id` to guard a specific snapshot you reviewed. On a conflict, compare the two versions with `static diff`, reconcile edits and retry against the new ID. If the directory was linked by a patch, specify the full input path on the first `berth publish`.

A fork creates a separate service, optionally in another `--project`, and needs both `services:write` and `deploy`. Choose the copy's lifetime with `--ttl-seconds` and its analytics preference with `--auto-evumi` or `--auto-evumi=false`. Fork and sandbox commands leave the working directory's binding intact.

Publish and patch accept `--artifact-kind`, `--title`, `--description` and `--tags`. Kinds are `site`, `doc`, `slides`, `data`, `diagram`, `gallery` or an empty string for automatic selection. To change settings independently, use `service create` or `service update` with `--static-artifact-kind`, `--static-title`, `--static-description`, `--static-tags` or `--static-proxy-routes`. Proxy targets must be HTTP services or Workers in the same project. Artifact state requires project KV and `--static-state-enabled`. Only set `--static-state-public-write` when visitors should be able to change the stored state.

### Publish from a sandbox

```sh
berth sandbox publish --org org_example --sandbox sbx_example --path /home/user/dist --project prj_example --name demo --wait
berth sandbox publish --org org_example --sandbox sbx_example --path /home/user/dist --service svc_example --wait
```

`sandbox publish` is an alias of `sandbox publish-static`. The panel reads the selected file or directory from a running sandbox. Choose only content intended for publication. Specify the destination explicitly with `--service` (or `--service-id`) for an update. Without it the panel creates a service in the specified project or the sandbox's own project. The command needs `sandboxes:write` and `deploy`, plus `services:write` for creation or settings changes.

The default sandbox route requires organization-wide access. For project-scoped machine tokens and members with `selected_projects`, add `--sandbox-project prj_example` to address the sandbox through its source project. The destination `--project` remains a separate choice and requires access to that project.

## MCP

`berth mcp` serves the panel to AI agents (Claude Code, Codex, Cursor and other MCP clients) over stdio. It uses the credentials of `berth login` and the same command table as the CLI, so every command and parameter name in `berth help` works in both.

```bash
berth mcp [--panel URL] [--config-dir DIR] [--read-only] [--enable-high-risk]
```

The server offers seven tools.

| Tool | What it does |
|---|---|
| `berth_context` | Your user, the grant's organizations and scopes, `BERTH_*` defaults and the server mode; `id` is `user:<id>@<panel host>` |
| `berth_search` | Finds commands with their parameters (JSON Schema), scope, tool and CLI usage; offline |
| `berth_read` | Runs a GET command: `{command, args}`, `{path, query}`, or up to 10 at once in `calls` |
| `berth_write` | Runs one changing command: `{command, args}` or `{method, path, query, body}` |
| `berth_deploy` | Deploys (or `rollback_of`) and follows to the end with progress notifications; cancelling stops following, not the deployment |
| `berth_publish_static` | Replace with inline `files` or a local `dir` (stdio only). In `patch` mode, send only `upsert` and `delete` changes. Returns `url`, `service_id`, `deployment_id`, `status`, `file_count`, `size_bytes`, `unchanged` and `log_tail`. |
| `berth_logs` | Recent container logs (`tail` up to 2000) or a deployment's build log; never follows |

Every tool carries the MCP annotations `readOnlyHint`, `destructiveHint`, `idempotentHint` and `openWorldHint`; `berth_search` also gives each command's own `destructive` and `idempotent`. The server also offers resources (`berth://orgs/{org}/services/{service}`, its deployments, logs and metrics, deployments and their build logs, node metrics for platform admins, `berth://context`) and the prompts `deploy-service`, `deploy-repo`, `publish-static-site`, `remix-artifact` and `diagnose-deployment` (docs/MCP.md).

Read and write are separate tools so a client can allow `berth_context`, `berth_search`, `berth_read` and `berth_logs` always and confirm each `berth_write`, `berth_deploy` and `berth_publish_static`. `--read-only` omits all three changing tools. Catalog results are `{status, command, cli, data, truncated}`: `cli` is the equivalent `berth` command (secret values shown as `<redacted>`). Results over 24 KiB (`BERTH_MCP_MAX_RESULT_BYTES`) are cut, still valid JSON, with `--- TRUNCATED ---` where something was left out; `truncate:false` raises the limit to 8 MiB. Panel errors reach the model only when they are documented errors; a missing scope names the `berth login --scopes` that adds it.

Never available over MCP: interactive shells (`service terminal`), `sql`'s prompt, `login`, `logout`, `panel`, `self-update`, `storage upload` / `storage download`, and the commands whose answer is a secret (`variable reveal`, `org-variable reveal`, `database reveal`, `storage presign`): run those in a terminal. Commands that also hand out a one-time credential (`api-token create`, `org invite`, `org invite-renew`, `preview share`, `node join-token`, `platform reset-password`) work, but the credential in the answer is replaced by `<withheld over MCP>`. Hidden unless the server is started with `--enable-high-risk`: commands that need a high-risk scope (`database query`, `database browse`, `kv`, queue messages, storage objects) and the `node`, `platform` and `update` groups. A secret that reaches the model can be carried off by a prompt injection, so turn this on only for a task that needs it; the grant's scopes still apply. Raw paths are matched against the command table and cannot reach a hidden command. The server writes only protocol messages to stdout and runs no shell. Only local stdio MCP can read a static input path, when `dir` is supplied to `berth_publish_static`. Remote HTTP MCP accepts inline changes within the 1 MiB request limit. Sandbox publication also requires high-risk mode.

Use the `remix-artifact` prompt to inspect or fork a version before editing. For example, after reading the target snapshot, call `berth_publish_static` with these arguments.

```json
{
  "org": "org_example",
  "service": "svc_example",
  "mode": "patch",
  "base_deployment_id": "dep_live",
  "upsert": [{"path": "report.md", "content": "# Revised report"}],
  "delete": ["obsolete.md"]
}
```

Omitting `mode` selects `replace` and publishes the complete set of files. Both modes accept `artifact_kind`, `title`, `description`, `tags` (an array) and `auto_evumi` (a boolean). Metadata changes and either explicit value of `auto_evumi` require `services:write`. Wait for `status` to reach `live` before sharing the URL.

Use the `service_id` returned by `berth_publish_static` as the `service` argument to `berth_read` for a traffic summary. For the full report with time series and top pages, pass `path` as `/orgs/org_example/services/svc_example/edge-traffic?range=7d` within the normal result size limit. To find other accessible sites, call `berth_read` with command `static list` and an `org` argument.

```json
{"command":"static stats","args":{"org":"org_example","service":"svc_example","range":"7d"}}
```

```bash
claude mcp add berth -- berth mcp
claude mcp add berth-ro -- berth mcp --read-only
```

```toml
# ~/.codex/config.toml
[mcp_servers.berth]
command = "berth"
args = ["mcp"]
```

```json
{ "mcpServers": { "berth": { "command": "berth", "args": ["mcp"] } } }
```

Give an agent its own grant: sign in with a separate `BERTH_CONFIG_DIR` and `--name agent` (`BERTH_CONFIG_DIR=~/.config/berth-agent berth login --name agent --scopes ...`), start the server with the same `BERTH_CONFIG_DIR`, and revoke the grant in the panel when the agent no longer needs it.

### Remote MCP

When the agent cannot run `berth` locally (a hosted agent, another machine), connect it to the panel's own endpoint, `https://<panel>/mcp`. It serves the same seven tools. For `berth_publish_static`, supply inline `files` within the 1 MiB request limit. The agent signs in through the browser with OAuth, and the panel enforces the same permissions as for the CLI.

```bash
claude mcp add --transport http berth https://berth.example.com/mcp
```

```toml
# ~/.codex/config.toml, then: codex mcp login berth
[mcp_servers.berth]
url = "https://berth.example.com/mcp"
```

```json
{ "mcpServers": { "berth": { "url": "https://berth.example.com/mcp" } } }
```

The first call answers 401 with a pointer to the panel's OAuth metadata; the client registers itself (or presents a client ID metadata document URL), opens the consent page, and you choose organizations and permissions there. The page shows the client's name, where it comes from and where it returns, and warns when the client registered itself, since its name is then unverified. The grant only works on `/mcp` (its tokens are refused by `/api/v1`), appears in **Account → Authorized clients**, and is revoked there. Differences from `berth mcp`:

- `terminal` and `platform:admin` are never granted to a third-party client, so the `node`, `platform` and `update` groups and the shell are not available remotely.
- High-risk scopes (`secrets:reveal`, `databases:read`, `databases:query`) need your password on the consent page and last at most a day.
- High-risk commands stay hidden unless the URL is `https://<panel>/mcp?high_risk=1`.
- Results are cut at 24 KiB (the panel's `--mcp-max-result-bytes`), at most 1 MiB with `truncate:false`, and `berth_deploy` and `berth_publish_static` follow deployments for at most 10 minutes. Tool calls are limited to 120 per user per minute.

A `berth login` token also works on `/mcp` as a bearer token. Operators turn the endpoint off with `--mcp=false` and registration with `--mcp-dcr=false` (`docs/API.md`, "OAuth clients and MCP").

## Credentials and logout

Credentials are stored separately for each panel origin in `berth/` under the OS user configuration directory, using an atomic write and a mode-0600 file (mode-0700 directory). On Unix, existing directories must be owned by the current user and have no group/other permissions. On Windows, credential contents are encrypted with per-user DPAPI; ciphertext file access still follows the parent directory ACL. Use `BERTH_CONFIG_DIR` or `--config-dir` to choose a private directory.

Access tokens refresh automatically before expiry. An OS file lock serializes refresh and logout across CLI processes because refresh tokens rotate and reuse revokes the grant. An interrupted rotation or a lost token response can require signing in again; token requests are not blindly retried. If saving rotated credentials fails, the CLI attempts to revoke the new grant and reports whether manual revocation in panel settings is needed. Clear the old file with `berth logout --local`, then run `berth login`, using the same panel and configuration directory.

```bash
berth logout
```

Logout revokes the refresh token's grant on the panel before removing local credentials. If the panel cannot be reached, credentials are retained for a retry. You can revoke a stranded grant from the panel's signed-in CLI settings. Logging in again requires logging out first so an old grant is not silently abandoned. For a corrupt credential file or an unreachable panel, `berth logout --local` removes only the local file; it does not revoke the server grant, which must be revoked separately in panel settings.

Only HTTPS panel origins are accepted, except HTTP on loopback addresses for local development. `version` prints the embedded release version; `help` lists commands. Exit status is zero on success, one on failure (a `terminal` session exits with the remote shell's status).

## Test

```bash
go test -race -vet=all ./...
```

## Homebrew and public downloads

```sh
brew install evumi/berth/cli
berth version
brew upgrade evumi/berth/cli
```

The public `evumi/homebrew-berth` tap installs the signed release's CLI binary from R2
for macOS and Linux (arm64 and amd64). Homebrew verifies its pinned SHA-256 checksum.
Standalone installations use `berth self-update` (or `--check` / `--version vX.Y.Z`),
which verifies minisign and SHA-256. All online update requests use
`https://releases.evumi.dev/berth`; `BERTH_UPDATE_RELEASE_URL` can select a trusted
HTTPS mirror. No GitHub release token is read. `berth update` manages the panel and agents.
