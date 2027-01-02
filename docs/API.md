# Panel REST API (`/api/v1`)

JSON in and out. Times are RFC 3339 UTC; an unset time is sent as `0001-01-01T00:00:00Z` and
means "absent". IDs are opaque strings (prefix + 20 random base32 chars, e.g. `prj_…`, `svc_…`).

Replicated PostgreSQL, MySQL and Redis databases accept 1–5 total members. MongoDB accepts
one or 3–5 voting members; two returns 422 because rolling replacement would lose majority.
MongoDB workbench requests resolve the live primary and return unavailable if election state
cannot be established.

## Conventions

- **Auth**: cookie `__Host-berth_session` on TLS panel hosts (`berth_session` on plain HTTP recovery/dev hosts; HttpOnly, Secure when TLS, `Path=/`, SameSite=Lax), opaque token whose
  SHA-256 is stored. State-changing requests also need header `X-Berth-CSRF` equal to cookie
  `__Host-berth_csrf` (`berth_csrf` on plain HTTP; double submit). The CSRF cookie is deliberately **not** HttpOnly (same Secure, Path and
  SameSite flags, same lifetime) so the SPA can read it from `document.cookie`; it is not a
  credential on its own. Duplicate auth/CSRF cookies are rejected, and TLS panel hosts ignore unprefixed sibling-domain cookies. Login (password, passkey or SSO) and setup set both cookies (a password or email-code login of an account with two-factor sets them only at the second step, see Two-factor authentication); logout clears both. Project API
  tokens ("API tokens", under Queues) authenticate only the Cloudflare-compatible queue API at
  `/client/v4`, never `/api/v1`. The panel API takes OAuth bearer tokens from the Berth CLI
  (see **Token audience** below).
- **Known-device cookie**: a successful login or setup also sets `__Host-berth_device` (`Path=/`, Secure) on TLS panel hosts or `berth_device` (`Path=/api/v1/auth`) on plain HTTP (HttpOnly,
  `SameSite=Strict`, 90 days), a value signed with a key derived from the
  panel master key and bound to the user id and email. It is not a credential (it never logs
  anyone in and logout keeps it); it only exempts that browser from the per-email login cap
  (see `POST /auth/login`).
- **Org scoping**: every tenant route is under `/api/v1/orgs/{org}` where `{org}` is the org id.
  Middleware loads the caller's membership; no membership → `404`. Role checks: viewer = read,
  member = write, owner = members, quotas, deleting projects, reading the audit log.
- **Errors**: `{"error": {"code": "...", "message": "human readable", "field": "optional"}}`.
  Codes: `not_found` 404, `conflict` 409, `invalid` 422 (and 415, below), `forbidden` 403,
  `unauthorized` 401, `quota_exceeded` 429 (422 for the config 5 MB cap, see Config), `rate_limited` 429 (login; with `Retry-After`),
  `too_large` 413, `unavailable` 503 (a backing service is not configured, e.g. no deployment
  orchestrator, log source or node enrollment), `not_implemented` 501, `internal` 500 (generic
  message), `durability_unknown` 503 (a queue/alarm mutation may have applied, but local AOF
  persistence was not confirmed; carries `x-should-retry: false`, see Queues and alarms),
  `storage_unreachable` 422 (backup target endpoint refused or not reachable; no
  network details, see Backups), `pitr_unsupported` / `pitr_not_enabled` / `pitr_out_of_range` /
  `pitr_unavailable` / `pitr_window` 422 (point-in-time recovery, see Backups), `no_provider_for_zone` 422 and `ambiguous_provider` 422 (with
  `candidates: [provider_id]`; automatic DNS provider matching, see Organization HTTPS
  certificates), `shared_name_not_owned` 422 (a shared platform DNS provider used for a name
  outside the organization's own domains, same section), `provider_in_use` 409 and
  `provider_shared_in_use` 409 (deleting a DNS provider that certificates still renew
  through, same section), `certificate_pending` 409 (a
  certificate the request depends on has not been issued yet) and `publicly_trusted` 404
  (there is no CA file to download for a publicly trusted certificate; see Database connection
  and external access), `reauth_required` 403 (the session must re-authenticate before changing
  account credentials, see Account security), `data_migration_required` 409 (a deployment-region change would
  leave node-local data outside the selected regions; carries `conflicts`, see Services
  "Deployment regions"), `release_frozen` 409 (a release freeze of the project's release
  policy is active; the message names the window and when it ends, see "Release controls"),
  `service_paused` 409 (the service is paused, so nothing is deployed, scaled or run for it; see
  Services "Pause and resume"). `field` names the offending input with dots and indexes as in the request body
  (`name`, `source.image`, `health.path`, `items[2].value`, `hostname`); it is omitted when the
  error is not about one field. Requests with a body must be `Content-Type: application/json`
  (else 415 `invalid`). Messages are English, safe to show, and never contain secret values;
  clients localize by `code`.
- Creates return 201, deletes and logout 204.
- **Lists**: every list endpoint (each GET below that returns several objects, and the
  variables PUT/copy responses) answers `{"items": [...], "next": "cursor or empty"}`; `items`
  is never null. Only the audit log and a service's deployments page today; elsewhere `next` is `""`.
- **Live updates**: SSE endpoints send `event: <type>\ndata: <json>\n\n`.

## Auth and account

| Method | Path | Body / notes |
|---|---|---|
| GET | `/setup` | `{needs_setup: bool}`; true when there are no users |
| POST | `/setup` | `{email, password, name, org_name}`; only when no users; creates owner + first org, logs in |
| POST | `/auth/login` | `{email, password}` → sets cookies, `{user}`. When the account has two-factor on it sets no cookie and answers 200 `{two_factor_required: true, challenge, expires_in, methods}`; finish with `POST /auth/login/2fa` (Two-factor authentication). Rate limited (below): 429 `rate_limited` with `Retry-After` in seconds. Passkey and SSO sign-in: see Account security |
| POST | `/auth/login/2fa` | Public: `{challenge, code}` or `{challenge, recovery_code}` → sets cookies, `{user}`. See Two-factor authentication |
| POST | `/auth/logout` | also ends at once every open terminal of this session (`revoked`, see Terminal) |
| GET | `/me` | `{user, orgs: [{org, role}], platform_admin, base_domain, public_ip, otel_plugin_enabled}`. `base_domain` is the platform base domain (may be `""`), `public_ip` the address used for `sslip.io` names; together they let a client preview generated hostnames (see Domains). `otel_plugin_enabled` reports whether the platform OpenTelemetry plugin (`berth-otel`) is currently enabled. A bearer request (OAuth access token) also gets `grant: {id, client_id, client_name, scopes, org_ids, high_risk_expires_at, resource}`: the grant behind the token, with its effective scopes (expired high-risk scopes are gone; `high_risk_expires_at` is `null` when it has none) and its audience `resource` (`""` for the CLI and this API, `"mcp"` for remote MCP clients). Cookie sessions never get `grant` |
| POST | `/orgs` | `{name}` → org (caller becomes owner) |

**Login limits.** Clients are keyed by address block: an IPv4 client by its address, an IPv6
client by its /64 (the client address comes from `X-Forwarded-For` only when the peer is a
trusted proxy: loopback, the mesh address of an online, connected ingress node, or one listed
in `--trusted-proxy`; `--trusted-proxy none` trusts nothing, ingress nodes included). A (client, email) pair gets 10 attempts, then waits 1 s, 2 s,
4 s, ... (at most 15 min) between attempts; a success or 15 quiet minutes reset it. Each client
may make 300 attempts per 15 minutes across all emails, each IPv4 /24 or IPv6 /48 1,000. Each
email may get 100 attempts per 15-minute window from all clients together; after that, for
the rest of the window, a client must wait 30 s before its first attempt on that email and twice
as long before each following one (at most 15 min). Retrying early does not extend the wait, so
the owner on a fresh browser gets in after at most 30 s during an attack; a browser with a valid
known-device cookie for that email skips the per-email cap entirely (its own pair backoff still
applies).

**Token audience.** Every OAuth grant has an RFC 8707 audience (`resource` in `/me` and
`GET /oauth/grants`). Grants for the Berth CLI have `""` and work on this API. Grants with
`"mcp"` belong to remote MCP clients: this API answers 401 `unauthorized` to their access
tokens, which only the panel's `/mcp` endpoint accepts (it calls this API in-process on the
caller's behalf, with the same scopes, roles and org binding). Refresh keeps a grant's audience.

## OAuth clients and MCP

The panel is an OAuth 2.1 authorization server at `<panel>/oauth` for two kinds of public
clients: the Berth CLI (`client_id` `berth-cli`; device and browser flows) and third-party MCP
clients (authorization code + PKCE only). Third-party clients identify themselves in one of two
ways:

- **Client ID metadata document**: the `client_id` is an `https` URL whose JSON document lists
  `client_name`, `redirect_uris` and optionally `client_uri`. The panel fetches it through its
  public-address guard (no private or loopback targets, no redirects, 5 s, 16 KiB), caches it for
  its `Cache-Control` max-age (5 min–24 h, default 1 h), remembers a failure for 1 min, and keeps
  using a known document for up to 7 days while its host is down. The host is shown on the
  consent page.
- **Dynamic registration** (RFC 7591, `--mcp-dcr`, on by default): the client registers at
  `/oauth/register` and gets a `bdc_…` id. Its name is unverified; the consent page says so.

Endpoints outside `/api/v1` (CORS `*`, never with credentials; none of them reads a cookie):

| Method | Path | Result |
|---|---|---|
| GET | `/.well-known/oauth-authorization-server/oauth`, `/oauth/.well-known/openid-configuration` | Authorization server metadata (RFC 8414): the OpenID document plus `code_challenge_methods_supported: ["S256"]`, `token_endpoint_auth_methods_supported: ["none"]`, `client_id_metadata_document_supported: true` and, when registration is on, `registration_endpoint` |
| GET | `/.well-known/oauth-protected-resource/mcp` (also without `/mcp`) | Protected resource metadata (RFC 9728): `{resource: "<panel>/mcp", authorization_servers: ["<panel>/oauth"], scopes_supported, bearer_methods_supported: ["header"], resource_name}`. 404 when MCP is off |
| POST | `/oauth/register` | `{redirect_uris, client_name?, client_uri?, grant_types?, response_types?, token_endpoint_auth_method?}` → 201 `{client_id, client_id_issued_at, redirect_uris, grant_types: ["authorization_code","refresh_token"], response_types: ["code"], token_endpoint_auth_method: "none", client_name?, client_uri?}`. Only public clients (`none`), only `authorization_code`/`refresh_token` and `code`; redirect URIs are `https` or loopback `http` (`127.0.0.1`, `[::1]`, `localhost`), without fragments. 10 registrations per IPv4 address or IPv6 /64 per hour (429 with `Retry-After`); at most 10,000 clients (503 `temporarily_unavailable`). A client unused for 30 days is deleted. 404 when registration is off |
| GET | `/oauth/authorize` | Authorization code + PKCE (`S256`). A third-party client must send `resource=<panel>/mcp` (RFC 8707); without it, or with another resource, it gets `invalid_target`. Redirect URIs must match exactly, except that a loopback redirect may use any port (RFC 8252) |
| POST | `/oauth/token`, `/oauth/revoke` | Token and revocation. A third-party token request that names a `resource` must name the grant's; refresh keeps the audience. Access tokens last 1 h; a grant unused for 30 days expires |
| POST | `/mcp` | The remote MCP endpoint, below |

OAuth errors are `{"error", "error_description"}`: `invalid_target` (wrong or missing
`resource`), `invalid_client_metadata`, `invalid_redirect_uri` (registration), `unauthorized_client`
(a third-party client on the device flow), `temporarily_unavailable` (registration full).

**Third-party policy.** The scope catalog is the CLI's minus `terminal` and `platform:admin`,
which are never granted to a third-party client. Every high-risk scope (`secrets:reveal`,
`databases:read`, `databases:query`) needs the user's password on the consent page, and lasts
`1h` or `24h` (no `168h`). The pre-selected scopes are the read-only ones plus
`projects:write`, `services:write`, `deploy` and `variables:write`. Third-party grants get
resource `"mcp"` and work only on `/mcp` (see Token audience).

**Scope `deploy:approve`.** Approves or rejects a release held by a release policy, and lets
an owner release past a policy (`override_reason`, see "Release controls"). It is in the
catalog but never pre-selected, for the CLI as well as for third-party clients, so a token
that can `deploy` cannot approve its own release unless the user ticked this scope on the
consent page. It is not high-risk: no password, no expiry.

Consent and grant routes (`/api/v1`, browser session; writes need CSRF):

| Method | Path | Body / result |
|---|---|---|
| GET | `/oauth/device?user_code=` | The pending device request for a code, as below. Code lookups are rate limited per user (429) |
| GET | `/oauth/requests/{request}` | `{request: {id, kind: "device"\|"browser", client_id, resource?, redirect_uri?, scopes, user_code?, origin: {ip, user_agent, device_name}, created_at, expires_at}, client_name, client: {id, name, kind: "cli"\|"metadata"\|"registered", verified, host?, uri?}, redirect_host?, scopes: [{name, high_risk, step_up, platform_admin, default, read_only}], high_risk_ttls, platform_admin, orgs: [{id, slug, name, role}]}`. `scopes` and `high_risk_ttls` already follow the client's policy. `verified` is false for registered clients. 404 for an unknown or expired request |
| POST | `/oauth/requests/{request}/approve` | `{orgs, scopes, high_risk_ttl?, password?, device_name?}` → `{grant, redirect}`. 422 `invalid` with `field` `scopes` (unknown, or "cannot be granted to this client"), `orgs`, `high_risk_ttl` or `password` ("enter your password to grant these high-risk permissions", "wrong password"); password attempts are rate limited (429). A third-party grant is named after its client. `redirect` is where the browser goes next (browser flows) |
| POST | `/oauth/requests/{request}/deny` | → `{redirect}`; the client gets `access_denied` |
| GET | `/oauth/grants` | `{items: [{id, client_id, client_name, client_kind, client_verified, device_name, scopes, org_ids, high_risk_expires_at, resource, created_at, last_used_at}]}`: the user's authorized clients |
| DELETE | `/oauth/grants/{grant}` | Revokes the grant and its tokens; 204 |

Audit actions (in each granted org): `oauth.grant_created` (with `client_id`, scopes and, for
third parties, `resource`), `oauth.grant_revoked`, `oauth.scope_used` for each high-risk use,
and `mcp.tool_called` for each change or high-risk read an MCP tool makes (`grant_id`,
`client_id`, tool, command, method, route; never arguments or bodies). Other MCP reads,
including `resources/read`, are logged by the panel (`mcp tool called`) with the same fields.

### Remote MCP (`/mcp`)

Streamable HTTP, stateless (`--mcp`, on by default). Only `Authorization: Bearer` authenticates;
cookies are ignored and never passed on. The token may be a Berth CLI token (resource `""`) or
a third-party token (resource `"mcp"`); any other audience is refused. Each tool call is
dispatched in-process into `/api/v1` with the caller's own bearer, so scopes, roles, org
binding, rate limits and audits apply exactly as for the CLI. The tools are those of
`berth mcp` (cli/README.md "MCP", docs/MCP.md), each annotated with `readOnlyHint`,
`destructiveHint`, `idempotentHint` and `openWorldHint`; the server also offers the
`berth://` resource templates and prompts listed in docs/MCP.md, read through the same
commands. High-risk commands are hidden unless the URL has `?high_risk=1`; the grant's scopes
still apply. Commands whose answer is a secret (`variable reveal`, `org-variable reveal`,
`database reveal`, `storage presign`) are never available over MCP, and the one-time
credential in the answer of `api-token create`, `org invite`, `org invite-renew`,
`preview share`, `node join-token` and `platform reset-password` is replaced with
`<withheld over MCP>`; the endpoints themselves are unchanged for the CLI and the web UI.

| Status | When |
|---|---|
| 401 + `WWW-Authenticate: Bearer resource_metadata="<panel>/.well-known/oauth-protected-resource/mcp", scope="…"[, error="invalid_token"]` | No bearer, or an invalid, expired or wrong-audience token |
| 403 + `WWW-Authenticate: Bearer error="insufficient_scope", scope="…"` | Only with `--mcp-scope-challenge`: a call needs a scope the grant lacks (otherwise this is a tool error naming the scope) |
| 404 `not_found` | MCP is turned off |

Tool calls and resource reads are limited to 120 per user per minute (`--mcp-rate-limit`);
over the limit a call returns a tool error. Results are cut at 24 KiB (`--mcp-max-result-bytes`). Request bodies are
capped at 1 MiB.

## Platform accounts and email

Registration is disabled by default. Platform administrators (owners of the first org) manage
these settings; other org owners cannot change registration, list platform users, or reset
another user's password. All authenticated writes require session + CSRF. Email keys are
write-only and encrypted with the panel master key. All responses are `no-store`.

| Method | Path | Body / result |
|---|---|---|
| GET | `/auth/registration` | Public `{allow_registration}` |
| POST | `/auth/register` | `{email, password, name, org_name}` → 201 `{user, org}` and session cookies; 403 when registration is closed. Creates a separate team, never platform-admin privileges. Initial setup must be completed first |
| GET / PATCH | `/platform/accounts` | Admin: `{allow_registration}`; persisted, effective immediately; audited `platform.registration.update` |
| GET | `/platform/accounts/users?search=&offset=0&limit=50` | Admin: `{items: (User + two_factor: bool)[], has_more}`; search by name/email, limit 1–100. No password hashes. `two_factor` is true when the user has two-factor sign-in on |
| DELETE | `/platform/accounts/users/{user}/two-factor` | Admin, *step-up*: turns off the user's two-factor sign-in and deletes their recovery codes; 204. 404 when the user has none, 409 for the admin's own account (they use Account → Security, with a code). Audited `platform.user.two_factor.reset`; the user is told by mail when mail is configured. Browser sessions only |
| POST | `/platform/accounts/users/{user}/reset-password` | Admin: `{send_email: bool}` → 201 `{url, expires_at, delivery}`. New one-hour link invalidates previous reset links for this user. Does not change the password until used |
| POST | `/auth/reset-password` | Public: `{token, password}`. Atomically consumes the token, changes the password, revokes all sessions and removes the user's passkeys and SSO bindings (account recovery: the user adds them again); 204. Two-factor is **kept** (see Two-factor authentication). Invalid/expired/used token → 404. Open terminals recheck immediately. No automatic login |
| GET / PUT | `/platform/mail` | Admin: `{enabled, provider: "resend"\|"smtp", from, reply_to, key_set, smtp?: {host, port, tls_mode: "starttls"\|"implicit_tls"\|"none", username, password_set, helo_host}}`. PUT accepts these fields (minus `key_set`/`password_set`), plus optional `api_key` (Resend) or `smtp.password` (SMTP): omitted keeps the stored secret (subject to same-origin SMTP host guard), empty clears it. SMTP enforces `outbound.PublicGuard` unless explicitly allowlisted via `--mail-smtp-allow-private` (required for `tls_mode: "none"`). Enabling requires a sender and valid provider settings |
| POST | `/platform/mail/test` | Admin: sends a test to the current admin's email using saved settings; 204 if accepted, 503 if delivery fails |

Account links carry credentials in URL **fragments**, removed from browser history after the
page reads them. Only SHA-256 hashes are stored. Link responses appear once, never in list
APIs, query caches, logs or audit metadata. `delivery` is `sent` (provider accepted the message,
not proof of inbox delivery), `failed`, or `not_requested`. A failed email does not invalidate
the link; copy it manually or generate another. Absolute email links use the configured panel
URL, never request Host. Without a configured URL, links are relative and email delivery fails
explicitly; the UI can still copy an absolute link using its current origin.

Public registration, invite inspection/acceptance and reset use the login limiter's client and
network budgets (10 initial attempts per action/client before backoff). Invitation creation,
renewal, reset-link generation and test email share a 20-action/5-minute per-user cap. Provider
responses never flow into logs or API errors. Resend and SMTP deliveries enforce strict timeouts
(15 s, no redirects on Resend). Runtime notification emails use enabled platform mail settings
(Resend or SMTP); legacy `--smtp-*` flags remain a fallback for notifications only.

## Account security

The signed-in user's own profile and credentials: display name, sign-in email, password, passkeys and SSO
bindings. Browser sessions only (bearer tokens are refused), session + CSRF on writes, every
response `no-store`. Audit entries (platform audit log, never values): `user.name.change`, `user.email.change`,
`user.password.change`, `user.passkey.add|rename|delete`, `user.sso.link|unlink`, `user.login`
(`meta.method` = `passkey`, `sso`, or `password` / `email_code` completed with two-factor, where
`meta.two_factor` = `totp` or `recovery_code`), `user.two_factor.enable|disable`,
`user.two_factor.recovery.regenerate|use`, `platform.user.two_factor.reset`, `platform.sso.update`.

**Step-up.** Routes marked *step-up* need a sign-in or re-authentication of this session within
the last 10 minutes; otherwise 403 `reauth_required`. The client re-authenticates with
`POST /account/reauth` (password) or the passkey pair below and retries. Password and passkey
step-ups share a limit of 10 per user per 5 minutes (429). **The last way to sign in** (a
password, a passkey, or an identity of an enabled SSO provider) can never be removed: 409.

| Method | Path | Body / result |
|---|---|---|
| GET | `/account/security` | `{email, name, password_set, two_factor: {enabled, pending, recovery_codes_remaining, enabled_at (time\|null)}, reauth_until (time\|null), step_up_window_seconds, passkeys: {available, rp_id, items: [{id, name, rp_id, transports, backup_eligible, backup_state, created_at, last_used_at}]}, sso: [{id, name, enabled, linked: null\|{email, created_at, last_used_at}}]}`. `passkeys.available` is false where the address cannot use passkeys (below). `sso` lists enabled providers plus linked identities of disabled ones (unlink only) |
| POST | `/account/reauth` | `{password}` → `{reauth_until}`; 422 `password` when wrong |
| POST | `/account/reauth/passkey/begin` → `/finish` | Begin → `{flow, options}` (request options listing the user's passkeys); finish `{flow, credential}` → `{reauth_until}` |
| PATCH | `/account/profile` | `{name}` → `{user}`. Changes the display name (`users.name`) with the registration rules: trimmed, 1–100 characters, no control characters (422 `name`). Not a credential, so no step-up; audited `user.name.change` without the value |
| PUT | `/account/email` | *Step-up.* `{email}` → `{user}`. Same validation as registration; 409 when another account uses it or an organization has a pending, unexpired invitation for it. The new address is not verified yet (a confirmation mail to it is a follow-up). Sessions, memberships and audit entries reference the user id, so they follow the change. A notice goes to the old address when mail is configured |
| POST | `/account/password` | `{current_password, new_password, sign_out_others (default true)}` (with two-factor on also `code` or `recovery_code`: 422 `two_factor_required` without one, 422 `code` when wrong) → `{signed_out_others, passkeys_remaining, linked_accounts_remaining}`. The current password is the re-authentication (an account without a password needs *step-up* instead); same strength rules as registration. Signing out others deletes every other session and revokes the user's CLI grants; the current session stays. Pending reset links are invalidated. Passkeys and linked SSO accounts are kept (the user is present); the counts of those that remain are returned and named in the notice mail (sent when configured). An admin password reset removes them instead |
| POST | `/account/passkeys/begin` → `/finish` | *Step-up.* With two-factor on, begin also takes `{code}` or `{recovery_code}` (422 `two_factor_required` without one); finish needs the flow begin returned, which is bound to the session. Begin → `{flow, options}` (creation options: discoverable credential and user verification required, no attestation, existing passkeys excluded); finish `{flow, name, credential}` → 201 passkey. At most 20 per user |
| PATCH | `/account/passkeys/{id}` | `{name}` (≤ 64 characters) → 204 |
| DELETE | `/account/passkeys/{id}` | *Step-up.* 204; 409 when it is the last way to sign in |
| POST | `/account/sso/{provider}/link` | *Step-up.* `{return_to}` (a path; with two-factor on also `code` or `recovery_code`, 422 `two_factor_required` without one) → `{url}`; the browser navigates there. The callback returns to `return_to` with `?sso=linked` or `?sso_error=taken\|mismatch\|cancelled\|failed\|expired\|rate_limited`. Must be called on the configured panel URL (409 otherwise) |
| DELETE | `/account/sso/{provider}` | *Step-up.* 204; 409 when it is the last way to sign in |

**Passkeys (WebAuthn).** `options` is `{"publicKey": {...}}` in the WebAuthn JSON form (binary
fields base64url without padding); `credential` is what `PublicKeyCredential.toJSON()` returns.
A `flow` is a single-use server-side challenge that expires after 5 minutes. The relying party
ID is the hostname the panel is opened at, and it must be one of the panel's own names (the
`--panel-url` host or the active/pending panel domain, origins from the configured URL) or
`localhost` / `*.localhost` (development over http). Browsers refuse IP addresses as RP IDs, so
passkeys are unavailable at `http://<ip>:7000` (503 `unavailable`). A passkey works only on the
hostname it was registered on: after switching the panel to a new domain, users register new
passkeys there. Counters that go backwards (a cloned authenticator) are refused.

**Two-factor authentication (TOTP).** Optional, per account, turned on by the user in Account →
Security. Codes are RFC 6238 (HMAC-SHA-1, 30-second steps, 6 digits), which every authenticator app
supports; a code is accepted one step either side of now and **never twice** (the last accepted
step is stored and the update is a compare-and-set, so two racing requests cannot both spend it).
The 160-bit shared secret is sealed with the panel master key (`secrets.Box.SealUserSecret`, AAD
bound to the user) and is returned once, by `/account/two-factor/totp/start`; no read API returns it
again and it is never logged or audited. Recovery codes are 10 random 60-bit codes
(`xxxxxx-xxxxxx`), stored only as HMAC-SHA-256 hashes keyed from the panel master key (codes issued before the hash was keyed are still accepted, once), shown once when two-factor is enabled or the codes are
regenerated, and each works once.

| Method | Path | Body / result |
|---|---|---|
| POST | `/account/two-factor/totp/start` | *Step-up.* → `{secret (base32), uri (otpauth://), issuer, account, digits, period}`. Stores an unconfirmed enrollment (starting again replaces it; it takes no part in sign-in). 409 when two-factor is already on |
| POST | `/account/two-factor/totp/enable` | *Step-up.* `{code}` → `{recovery_codes: [10 strings]}`. 422 `code` when wrong; 409 without a started enrollment or when already on. Audited `user.two_factor.enable`; notice mail |
| POST | `/account/two-factor/disable` | *Step-up.* `{code}` or `{recovery_code}` → 204. 422 `code` when the code is wrong (never 401, which a signed-in client reads as "signed out"); 409 when two-factor is off. Audited `user.two_factor.disable`; notice mail |
| POST | `/account/two-factor/recovery-codes` | *Step-up.* `{code}` or `{recovery_code}` → `{recovery_codes}`: replaces all codes, spent or not; 422 `code` when wrong. Audited `user.two_factor.recovery.regenerate`; notice mail |

Disabling and regenerating need both a recent authentication (the *step-up*: the user's password
or a passkey) and a valid current code, so neither a stolen session nor a stolen password alone
can weaken or replace the second factor. The same holds for the changes that add a way in or
renew the password: with two-factor on, **changing the password, adding a passkey and linking an SSO
account also need a valid `code` or `recovery_code`** on top of the step-up (a recovery code used there
is audited and mailed like one used at sign-in). All of these answer `Cache-Control: no-store` and are
browser-session only.

Signing in with two-factor on:

1. `POST /auth/login` (or `/auth/code/verify`) with a correct first factor answers 200
   `{two_factor_required: true, challenge, expires_in: 300, methods: ["totp","recovery_code"]}` and sets
   **no cookies**. The challenge is a single-use server-side row bound to the user and to the password
   it was issued for (a reset or password change voids it), valid 5 minutes.
2. `POST /auth/login/2fa` `{challenge, code}` or `{challenge, recovery_code}` consumes the challenge and
   answers like `/auth/login`: cookies and `{user}`. A wrong code is 401 `bad_code`, and the challenge
   survives it; the fifth wrong code (or an expired or used challenge) makes the next call 404, and the
   client starts over from the password. A recovery code works once and is audited
   (`user.two_factor.recovery.use`) with a notice mail. Sending both fields is 422; sending neither is
   401 `two_factor_required`.

Wrong codes are limited per user (10 per 15 minutes across sign-in, enrollment, disable, regenerate
and the changes above; 429 with `Retry-After`; a correct code does not count, so frequent sign-ins are
never throttled, while someone who knows only the password can still use up the budget with wrong
codes, bounded by the sign-in limiter and the five misses a challenge survives) and, for sign-in, per client and email by the same limiter as
`/auth/login` (the second step is one more login attempt). A refused attempt (429) does not use up
the challenge. A fully successful sign-in clears the client's backoff.

Which sign-ins are asked for a code:

| Way in | Two-factor |
|---|---|
| Password (`/auth/login`) | Yes, second step |
| Emailed code (`/auth/code/verify`) | Yes, second step: a mailbox is one factor, like a password |
| Invitation acceptance by an existing account | Yes: `code` / `recovery_code` in the accept request (above) |
| Passkey | **No**: a passkey (device plus required user verification) already is two factors |
| SSO (Google / OIDC) | **No, by design, and there is no option to enforce it yet**: signing in through a linked SSO account never asks for a code; only the identity provider's own sign-in and MFA policy applies. Treat a linked SSO account as a complete way in that bypasses the authenticator: an account that wants a code on every sign-in should not link SSO (unlink it in Account → Security). Linking an identity needs a code once two-factor is on |
| CLI / OAuth device login and MCP | They run on an existing browser session, which cannot exist without having passed the above; bearer tokens never reach the routes that change two-factor |
| Password reset | Does not sign in (no automatic login). It **keeps** two-factor: the new password alone still needs a code, so access to a mailbox is not enough to take over the account. Passkeys and SSO bindings are still removed (each is a complete sign-in by itself, so an attacker could have planted one); an authenticator cannot sign in alone |

A user who lost the device and the recovery codes asks a platform admin to reset their two-factor
(`DELETE /platform/accounts/users/{user}/two-factor`, then they sign in with the password and turn it on
again). That admin action, and an admin-created password reset, are the only recovery paths: there is no
self-service bypass.

Sign-in (public):

| Method | Path | Body / result |
|---|---|---|
| GET | `/auth/methods` | `{passkeys: bool, sso: [{id, name}], email_code: bool}`: what the sign-in page may offer; `email_code` is true when the panel has email configured |
| POST | `/auth/code/send` | `{email}` → 204 whether or not an account exists (no enumeration); the mail goes out in the background. When the account exists it gets a 6-digit one-time code, valid 10 minutes, replacing any earlier one. 400 for a missing or malformed email, 409 `email_code_unavailable` when mail is not configured, 429 `rate_limited` (with `Retry-After`) for a second send to one address within 60 seconds or more than 60 flow starts per client per minute |
| POST | `/auth/code/verify` | `{email, code}` → `{user}` and session cookies, like `/auth/login` and under its per-email limits (429). The code is single use. 401 `bad_code` ("the code is wrong or has expired") for a wrong, expired or unknown code; the fifth wrong attempt discards the code |
| POST | `/auth/passkey/begin` | `{conditional: bool}` (optional; true for autofill) → `{flow, options}` (discoverable: no credential list). 60 flows per client per minute |
| POST | `/auth/passkey/finish` | `{flow, credential}` → `{user}` and session cookies, like `/auth/login` and under its limits (keyed by the passkey's account). 401 when the passkey is rejected, 404 when the flow is used or expired |
| GET | `/auth/sso/{provider}/start?next=/path` | Browser navigation: 302 to the provider (authorization code + PKCE S256 + state + nonce). Started on another host of the panel, it first redirects to the configured panel URL |
| GET | `/auth/sso/{provider}/callback` | The provider's redirect target. 302 to `next` with session cookies, or to `/login?sso_error=unbound\|cancelled\|expired\|mismatch\|failed\|rate_limited\|unavailable` |

**SSO.** `provider` is `google` or `oidc` (one generic OpenID Connect provider). State, nonce and
the PKCE verifier stay server side for 10 minutes and are consumed once; an HttpOnly cookie
(`berth_sso`, path `/api/v1/auth/sso/`) binds the flow to the browser that started it. The ID
token's signature, issuer, audience (and `azp` with several audiences), expiry and nonce are
verified. The identity key is (provider, issuer, subject); the email is shown only. **Signing in
never creates or links an account, and never matches by email**: an identity nobody linked is
refused with `sso_error=unbound` (sign in another way and link it from Account → Security).
Callbacks are limited to 60 per client per minute; a callback that signs in also counts once against the account's login limits (a link, unlink or cancelled attempt does not).

Platform configuration (platform admins; session + CSRF):

| Method | Path | Body / result |
|---|---|---|
| GET | `/platform/sso` | `{providers: [{id, enabled, issuer, client_id, display_name, scopes, secret_set, secret_last4, updated_at}], callback_urls: {google, oidc}}`. Secrets are never returned |
| PUT | `/platform/sso/{provider}` | `{enabled, client_id, client_secret?, issuer, display_name, scopes}` → provider view. `client_secret` omitted keeps it, `""` clears it; it is sealed with the master key. Google's issuer (`https://accounts.google.com`) and name are fixed; `oidc` needs an https issuer (`http://localhost` for development) and a display name (≤ 40); the issuer is kept exactly as entered, trailing `/` included, because it must equal the `issuer` of the discovery document. Scopes default to `openid email profile` (`openid` is always included). Enabling needs a client ID and secret and loads the issuer's discovery document (422 `issuer` when it cannot) |

Configuring Google: in Google Cloud console → APIs & Services → Credentials, create an OAuth
client ID of type "Web application", add the `google` callback URL shown in System settings
(`https://<panel>/api/v1/auth/sso/google/callback`) as an authorized redirect URI, and paste the
client ID and secret. A generic provider (Keycloak, Authentik, Okta, Microsoft Entra ID, ...)
needs a confidential client with the authorization code flow, the `oidc` callback URL as its
redirect URI, and its issuer URL (the one whose `/.well-known/openid-configuration` is served).
Callback URLs use the configured panel URL, so set the panel domain or `--panel-url` first.

## Invitations

| Method | Path | Body / result |
|---|---|---|
| GET | `/orgs/{org}/invitations` | Owner: `{items: [{id, org_id, email, role, status, created_at, expires_at}], email_enabled}`. Pending and expired invitations; accepted/revoked rows are excluded |
| POST | `/orgs/{org}/invitations` | Owner: `{email, role, send_email}` → 201 `{invitation, url, expires_at, delivery}`; seven-day single-use invitation. Existing membership or pending invitation for the email → 409 |
| POST | `/orgs/{org}/invitations/{invitation}/renew` | Owner: `{send_email}` → new link and seven-day expiry; old link invalidated. Can renew expired invitations, not accepted/revoked ones |
| DELETE | `/orgs/{org}/invitations/{invitation}` | Owner: revoke pending/expired invitation; 204 |
| POST | `/auth/invitations/inspect` | Public: `{org, token}` → `{email, role, org_name, existing_user, expires_at}`; invalid/expired/used/revoked → 404 |
| POST | `/auth/invitations/accept` | Public: `{org, token, name, password}` → `{org_id, user}` and session cookies. New users choose name/password even when public registration is off. Existing users must verify their current password; name/password are never overwritten. Existing membership retains its role. An existing user with two-factor on must also send `code` or `recovery_code`; without one the answer is 401 `two_factor_required` and nothing is consumed, so the invitation can be retried with the code |

Every invitation lookup/mutation is org-scoped, including public lookup by token. Acceptance
consumes the invitation and creates the account/membership in one transaction. Invitation
create/renew/revoke/accept and password-reset issue/completion are audited without credentials.

## Org

`POST /orgs` accepts `{name, slug?}`. Setup and registration accept the equivalent optional
`org_slug` field. Blank generates six random lowercase base32 characters. Manual values
are trimmed and lowercased, then must contain 5–8 ASCII letters/digits and be globally
unique. Reserved names such as `admin`, `super`, `system` and `support` return 422;
an occupied manual slug returns 409. Slugs cannot be patched after creation.
New service IDs use `svc_<org-slug>_<6 random base32 characters>`. Existing IDs and
organizations with legacy slug spellings remain supported without renaming resources.

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}` | org |
| GET | `/orgs/{org}/quota` | viewer: effective `limits`, platform `defaults`, this org's configured `usage`, and a tenant-safe cluster `capacity` summary (below). No other org's services or allocations are returned |
| PATCH | `/orgs/{org}` | owner: `{name?, terminal_for_members?}`; quota fields (`max_services`, `max_static_sites`, `max_static_mb`, `max_memory_mb`, `max_cpu_milli`, `max_previews`, `max_public_ports`) need a platform admin. Only the fields sent are written, so concurrent PATCHes of different fields do not undo each other. Audited as `org.update` with meta `{"changes": {"<field>": {"old": ..., "new": ...}}}` for each field whose value changed. Turning `terminal_for_members` off ends members' open terminals at once |
| GET | `/orgs/{org}/members` | org-wide access: list of `{user, role, access_scope, project_grants?}`. Org roles are `owner`, `eng` (legacy `member` aliases `eng`), `qa`, and `viewer`; `access_scope` is `all_projects` (default) or `selected_projects` |
| POST | `/orgs/{org}/members` | owner: `{email, role, access_scope?, project_grants?}` → 201 `{user, role, access_scope, project_grants?}`; the user must exist (404 `not_found` otherwise; use invitations below for new users), 409 if already a member |
| PATCH | `/orgs/{org}/members/{user}` | owner: `{role?, access_scope?}` → `{user, role, access_scope}`; `{user}` is the user id; the last owner cannot be demoted (409). Open terminals of that user in the org that the new role does not allow end at once |
| DELETE | `/orgs/{org}/members/{user}` | owner; the user's open terminals in the org end at once |
| GET | `/orgs/{org}/machine-tokens` | owner (`org:admin`): list active CI/CD machine tokens (`bmt_` prefix; never returns plaintext token) |
| POST | `/orgs/{org}/machine-tokens` | owner (`org:admin`): `{name, role ("viewer"\|"qa"\|"eng", never owner), scopes, expires_in_days (1–365), project_id?, allow_cidrs?}` → 201 `{token, item}`; plaintext `bmt_...` returned once, never permitted on account, OAuth, MCP, or variable-reveal routes |
| DELETE | `/orgs/{org}/machine-tokens/{token}` | owner (`org:admin`) → 204; revokes the machine token immediately |
| GET | `/orgs/{org}/audit?before=&limit=` | owner: newest first, `limit` 1–200 (default 50). Items `{id, org_id, actor_id, action, target, meta?, at}`; `meta` is a JSON string. When a full page comes back, `next` is an opaque cursor (the last entry's time and id) to pass as `before` for the following page; entries that share a timestamp are neither skipped nor repeated. `before` also accepts an RFC 3339 time (entries strictly older; kept for older clients). A malformed `before` is 422 `invalid` |

## Projects and environments

Project-isolated members (`access_scope: selected_projects`) and project-scoped machine tokens
only see projects granted to them; requests for other projects or services return `404` and
org-wide routes return `403`. Per-project roles are `admin`, `eng`, `qa`, and `viewer`.
Architecture mutations (creating/patching/deleting services, domains, storage, public ports,
backups) require `owner`/`admin`/`eng` (`qa` may deploy, approve/reject when policy allows,
triage errors, manage variables, alert silences, and uptime monitors).

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/projects` | |
| POST | `/orgs/{org}/projects` | `{name}` → `{project, production_environment}` |
| GET/PATCH/DELETE | `/orgs/{org}/projects/{project}` | PATCH `{name?, previews_enabled?, preview_idle_hours?, protection?, toolbar?}` (see "Preview protection and toolbar"); turning `previews_enabled` off tears down every open preview of the project at once (as a closed pull request, below; audited `project.previews_closed`). DELETE (owner) deletes every service in every environment (production and previews) like a service DELETE, then the project → 200 delete report (below) |
| GET | `/orgs/{org}/projects/{project}/members` | owner or project `admin`: list project member grants and role overrides |
| PUT | `/orgs/{org}/projects/{project}/members` | owner or project `admin`: `{user_id? \| email?, role: "admin"\|"eng"\|"qa"\|"viewer"}` → grant or override the user's role on this project |
| PUT / DELETE | `/orgs/{org}/projects/{project}/members/{user}` | owner or project `admin`: update or remove the user's project grant/override |
| GET | `/orgs/{org}/projects/{project}/environments` | |
| POST | `/orgs/{org}/environments/{env}/approve` | non-viewer: approve a fork PR preview (P1) |
| POST | `/orgs/{org}/environments/{env}/wake` | P1 |

Environment responses include immutable `dns_code` (six lowercase base32 characters).
It is server-assigned, distinct from `id`, and cannot be set or changed by clients. Existing
environments receive a code during migration; API identifiers remain unchanged.

## Services

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/projects/{project}/services` | each service plus `environments: [{environment_id, name, kind, status?, deployment_id?, live_deployment_id?, updated_at?, url?, instances, runtime_status?, last_failure?, ingress_outages?}]`, one entry per non-deleted environment (see below) |
| POST | `/orgs/{org}/projects/{project}/services` | `core.Service` fields (`name, source, port, public, replicas, strategy, canary_percent, health, resources, drain_seconds, stop_grace_seconds, command, entrypoint, user, volumes, stateful, volume_overlap, duckdb`); defaults applied; returns service. `entrypoint` is an argv (no shell; at most 64 arguments of 4 KiB, a non-empty program): it replaces the image's entrypoint and `command` becomes its arguments; empty uses the image's. It is passed to the agent as the container's entrypoint, so a node agent that predates it refuses the start ("service config refused"). Predeploy and cron command jobs receive the service's files, entrypoint and user. Does not deploy. |
| GET/PATCH/DELETE | `/orgs/{org}/services/{service}` | PATCH merges (below), and answers 409 when the service changed between its read and its write (reload and retry); DELETE (member) deletes the service with everything it runs and stores → 200 delete report (below). If a template bound this service to an existing database and created it a dedicated database/role (ARCHITECTURE "Template databases"), DELETE needs `?confirm=<service slug>` (422 `confirm` otherwise); the bound database itself is never deleted |
| GET | `/orgs/{org}/regions` | viewer: deployment region options `{items: [{region, workers, available, engines?}], next: ""}` (below); `engines` lists the distinct container engines of the region's nodes (`docker`, `podman`), sorted |
| GET | `/orgs/{org}/services/{service}/placement?environment=` | viewer: placement plan for the saved `deployment_regions` (below); environment defaults to production |
| GET, POST | `/orgs/{org}/services/{service}/node-migrations` | platform admin: move a service with volumes to a chosen node ("Moving a service with volumes to another node") |
| GET | `/orgs/{org}/services/{service}/domain-dns-targets?environment=` | the addresses a custom domain may point to; each ingress address carries `node`, `region` and `placement` (`local`, `region`, `remote`: how the node relates to where the service runs in the environment, default production), nearest first |
| POST | `/orgs/{org}/services/{service}/placement/check` | member: `{deployment_regions: [...], environment_id?}` → the plan the list would give, without saving; same validation as PATCH (422) |
| GET | `/orgs/{org}/services/{service}/check` | zero-downtime readiness hints, list of `{level: warn|info, code, message}` (codes below) |

`instances` counts healthy live-deployment instances eligible for traffic. For services with
an application port, `runtime_status` is `unhealthy` when none are available, or `degraded`
when fewer than the configured replicas are available. An instance on a node that is gone
(disconnected for longer than the offline grace, or taken offline), or that carries a `health_reason` (below), is not counted, and makes a no-port service `degraded` too. It is omitted otherwise. `status`
remains the historical latest deployment outcome; it must not be used as current readiness.

`last_failure` is `{deployment_id, at, reason?}`, present only when that latest deployment
`failed`: `at` is when it finished (else was created), `reason` its `error`, cut after 500
characters. It does not say the service is down: with `live_deployment_id` and no
`runtime_status`, the earlier version is still serving. Scaling the service afterwards makes the
live deployment stand for the service again, and `last_failure` goes away.

For a clustered database (PostgreSQL, MySQL, Redis, MongoDB), `instances` counts healthy
members, of whichever deployment, and no proxies. `runtime_status` is `unhealthy` when the
primary has no healthy instance, while the outcome of a promotion is not known (writes are held
until it is), or (PostgreSQL, MySQL) no proxy is healthy, and `degraded`
when fewer members than the configured replicas are healthy.

`ingress_outages` lists the ingress nodes that right now have no usable backend for one of the
environment's hostnames: `[{node_id, node_name, region, host, since, until?, responses,
backends, reason}]`. Only ongoing outages are listed, so `until` is absent (an ended one is
left to the `edge_no_backend` incident), `responses` counts
the platform 503 pages the node answered meanwhile, `reason` is why its backends are out
(`connect`, `timeout`, `status`). Instance health is checked on the instance's own node, so an
environment can be healthy with all replicas counted and still be unreachable through one
ingress node, typically when the mesh link between the two nodes is down. The field is omitted
when there is nothing to report, when the environment has no healthy instance (`runtime_status`
says so already), for outages shorter than 15 seconds, and on ingress nodes whose agent does
not report them.

**Deleting a service or a project** (ARCHITECTURE §17). In order: the service is marked
deleting (no deployment is created or started for it any more; a `POST .../deployments` answers
404), deployments in progress are cancelled (a build is cancelled on its node, a container whose
start was in flight is removed by instance id), queued ones are cancelled, its volumes are queued
for removal on every node of the platform (the agent removes only volumes named for exactly this
org and service, so a node that holds none finds nothing; this reaches volumes a failed
deployment created before any instance row recorded a container, and volumes left on a node the
service moved away from), and a project's environment networks on every node that ran something
of it; every
container in every environment is taken out of the routes and stopped, link variables a deleted
database gave its linked services are removed (`POSTGRES_URL`, `LIBSQL_URL` + `LIBSQL_AUTH_TOKEN`,
...; a key another remaining database of the same kind also sets on that service is kept; the
linked services keep running with the old value until their next deployment), the rows go
(deployments, logs, events, variables, domains, external access, holds, signing keys, backup
schedule, volume pins, metrics), and routes are pushed without its hostnames (their certificates
are no longer renewed). Volumes are removed once their containers are gone. A node that cannot be
reached does not hold the delete up: its containers and volumes are queued durably and removed
when it reconnects. **Backups already in S3 are kept** (`[<prefix>/]<org>/<service>/...` in the
org's bucket; no new backups are taken and retention no longer prunes them). The answer:

```json
{"services": ["svc_…"], "containers_stopped": 2, "containers_queued": 0, "deployments_cancelled": 1,
 "volumes_removed": ["berth-org_…-svc_…-env_…-data"], "volumes_queued": 0,
 "domains": ["api.example.com"], "external_ports": [25432],
 "unlinked_variables": ["svc_web/env_prod/POSTGRES_URL"], "warnings": ["…"]}
```

Lists are always arrays. `containers_queued` / `volumes_queued` count what waits for a node to
reconnect; `warnings` (optional) says so in words, and reports a route push that did not reach
every ingress yet. Never a variable value. Audited as `service.delete` / `project.delete` with the
same fields.

Service list `environments[]` entries:

- `status`, `deployment_id`: the latest deployment in that environment; both absent when it was
  never deployed there.
- `live_deployment_id`: the deployment serving traffic, if any.
- `updated_at`: when the latest deployment finished, or when it was created while it is running.
- `url`: `https://` + the first custom domain, else the generated hostname; absent when the
  service has no domain in that environment.
- `instances`: healthy instances of the live deployment (0 when nothing is live); for a
  clustered database, its healthy members.
- `internal_hostname`: stable service/environment DNS name. Production uses
  `svc-<org-slug>-<6-char-service-code>.pro.env-<dns_code>.berth.internal`; preview uses
  `svc-<org-slug>-<6-char-service-code>.env-<dns_code>.berth.internal`.
  Service DNS labels are immutable and allocated from the owning organization slug, including
  legacy long-ID services; clients cannot set them. Existing short service IDs retain their spelling.
  Both prior service-ID-based names (short and long environment suffixes) remain DNS aliases.
  Available only within the same project and deployment environment. It is an identity, not a readiness assertion.
  Restarts, new deployments and service renames retain it; service deletion/recreation does not.
  Database connection views and newly generated link URLs use this name once all enrolled
  agents advertise short-DNS support and all active endpoint instances were created with
  the current environment DNS code and service DNS label. The separate agent capability
  for short service names must also be present. Until then they retain an earlier usable name, including mixed-version
  and mixed-container rolling upgrades. Older saved URL variables retain their values. Existing database containers must acquire the alias through
  a deployment before clients switch to it; all agents must support short environment DNS namespaces.
  Containers receive `BERTH_SERVICE_ID`, `BERTH_ENVIRONMENT_ID` and `BERTH_SERVICE_HOST`
  in addition to the existing service/environment display names. Public deployment metadata
  (`BERTH_ENV`, `BERTH_DEPLOYMENT_ID`, Git SHA, PR number and URLs) is also injected into
  builds and runtime containers; see [DEPLOYMENT-VARIABLES.md](DEPLOYMENT-VARIABLES.md) for
  names, availability and override rules. Capability credentials remain runtime-only.

Service body rules:

- `user` (optional, default empty = the image's `USER`): the user the container runs as, as
  `uid[:gid]` or `name[:group]` (a name as the image's `/etc/passwd` and `/etc/group` define it).
  Letters, digits, `_`, `.`, `-` only; otherwise 422 `user`. It is passed to the engine as a
  field, never through a shell, and set with `PATCH` like `command`. Compose `user:` fills it.
  A node agent without `Hello.service_config` refuses the start ("service config refused:
  upgrade this node agent"), so a service with `user` never silently runs as the image's user.
  The terminal runs as the container's user.
- `source`: `{type: git, repo_url, branch?, subdir?, dockerfile_path?}` or
  `{type: image, image, registry_credential_id?}`; fields of the other type are dropped.
  Only owners can attach or change an image pull credential. It must belong to the same org
  and match the image's explicit registry host. Pulls and rollbacks check the registry again;
  referenced credentials cannot be deleted. `image` must not be in the
  panel registry (its host) or start with `berth/` (`docker.io/berth/`): those names are
  reserved for images Berth builds (422 `source.image`; also for compose/template imports).
- Defaults for zero/absent fields: `replicas` 1, `strategy` `bluegreen` (`recreate` when
  `stateful`), `health` `{interval_seconds: 2, timeout_seconds: 2, healthy_threshold: 2,
  start_timeout_seconds: 120}` (no `path` = TCP connect; Postgres, MySQL, Redis and MongoDB services use their
  engine's readiness probe instead), `resources` `{cpu_milli: 1000,
  memory_mb: 512}`, `drain_seconds` 30, `stop_grace_seconds` 10 (30 when the service has at least one volume and the body sets none, so stateful apps get time to flush on SIGTERM; services created earlier keep their value). `canary_percent` (1–99) is
  required for `canary` and reset to 0 for the other strategies.
- `kind` (default `http`; migration 0083 made every existing service `http`): the protocol
  the service serves. It is not a Worker (`source.type: worker`, which is always `http`); database
  and Worker services with another kind get 422 `kind`. Other values are 422 `kind`. A change of
  `kind` or `health.command` takes effect with the next deployment:
  every instance records the kind, whether Berth set a Docker health check and the
  `health.grpc_service` it was created with, and routing and health checks follow the running instances, not the service row. During a
  rollout from one kind to another, old and new instances are routed side by side, each with its
  own scheme and health check. A change of `kind` is audited in `service.update` as
  `meta.changes.kind: {old, new}`.
  - `http`: unchanged behavior. `health.grpc_service` and `health.command` are 422.
  - `grpc`: `port` (1–65535) is required (422 `port`). Traefik serves the domains over HTTP/2
    with TLS and reaches the instances over h2c (`h2c://`), health-checking them with
    grpc.health.v1. Traefik's check always asks about the whole server (it cannot name a
    service); the agent's deploy, runtime and ingress checks call `grpc.health.v1.Health/Check`
    with `health.grpc_service` (optional, a service name such as `pkg.v1.Users` up to 256
    characters of letters, digits, `._-/`; empty: the whole server) and pass on `SERVING`.
    `health.path` is 422 (use `grpc_service`). gRPC routes skip the edge proxy (no toolbar,
    analytics, geo routing or response cache) and the HTML error pages, compression and GET
    retries of HTTP routes. A domain whose edge enforces anything — preview protection, a WAF in
    block mode (its rules, rate limits and client IP rules), a browser check that may ask everyone
    (`enabled` or `auto_trigger_rps`, not `adaptive`) or any script, whatever its fail mode — answers `EDGE_UNAVAILABLE` instead of reaching the app unguarded, on every ingress node
    (with or without an edge proxy); a log-only WAF is skipped. The `check` hint `grpc_edge_bypass` says so. Streams: Traefik's `websecure`
    entrypoint keeps its default `respondingTimeouts.readTimeout` of 60 s, which bounds how long
    a client may keep sending on one stream, so client-streaming and bidirectional calls whose
    request side stays open longer are cut (unary and server-streaming calls are not:
    `writeTimeout` is unlimited). Traefik v3.8 has no separate header-read timeout, so raising
    or disabling it would remove the TLS-handshake and header deadline (slowloris protection)
    for every tenant; an operator who needs longer request streams can raise
    `--entrypoints.websecure.transport.respondingTimeouts.readTimeout` on their ingress
    knowingly. gRPC-Web is not translated.
  - `background`: queue consumers and other processes nothing connects to. `port` must be 0
    (422 `port`), `public` false (422 `public`), no `health.path` (422 `health.path`) and no
    `instance_addressing` (422). No domain is generated and `POST .../domains` answers 422
    `hostname`; a PATCH to `background` of a service that still has domains is 422 `kind`.
    Liveness is the container running (Docker restarts it on failure). `health.command` (an
    argv of at most 32 arguments, each under 1 KiB without NUL) is run by Docker inside the
    container as its exec-form `HEALTHCHECK` (`["CMD", ...]`, never through a shell, so `$PORT`
    and other variables are not expanded): every second during the first
    `start_timeout_seconds`, then every `max(interval_seconds, 10)` seconds, each run bounded by
    `timeout_seconds`, unhealthy after 3 failures. A deploy waits up to `start_timeout_seconds`
    for Docker to report it healthy; the runtime health loop restarts an instance that stays
    unhealthy. Only a check Berth set counts: an image's own `HEALTHCHECK` is ignored, and an
    instance created before the command was added stays "healthy while running" until the next
    deployment. Deploying such a service to a node whose agent predates health commands fails at
    once with "health command refused: … upgrade the agent". Without a command the `check` hint
    `background_no_health_command` is shown.
- `autoscale` (default `null`): lets the panel move `replicas` between bounds in production from
  measured load, see "Scaling and autoscaling" below. PATCH replaces it as a whole (a target
  left out is a target removed); `null` turns it off.
- `extra_ports` (optional, array of up to 4 distinct internal container ports 1–65535, never
  duplicating `port`): additional internal TCP ports published on the service's backend address and
  east-west proxy (for example OTLP `4317`/`4318` imported from Docker Compose `expose:` on
  self-hosted collector services). TCP only: east-west forwarding has no UDP. A TCP port that is
  also a direct public port is refused with 422 on PATCH (and `PUT .../public-ports` refuses the
  reverse), because the container cannot publish one port both ways.
- `otel` (default `null`): per-service OpenTelemetry settings (`{mode?: "auto"|"on"|"off",
  service_name?, protocol?: "http/protobuf"|"grpc", traces_sampler_ratio? (0–1, default 0.1),
  slow_threshold_ms? (0–60000, default 500), store_normal_ratio? (0–1, default 0.1),
  signals?: ["traces"|"metrics"|"logs"], include_previews?, edge_tracing?, browser_rum?,
  browser_allowed_origins? (≤ 16 explicit https:// origins, no wildcards),
  sampling_script?, alert_script?, error_group_script?}`). On PATCH, partial `otel` fields are
  merged onto the service's stored OTel settings (`null` clears back to `auto`) and connected
  nodes are notified. Setting or changing `sampling_script`, `alert_script`, or
  `error_group_script` requires org `owner` (`org:admin`) and valid project `ScriptVersion` IDs
  (`jsv_*`) of matching `otel_*` kind (`otel_sampling`, `otel_alert`, `otel_error_group`); hook
  script fields are refused in `berth.json` and Compose `x-berth-otel`. Databases and
  platform-managed services cannot enable OTel injection (`422 otel`). See "Optional Service
  OpenTelemetry" below.
- Health timing: the start-up check probes right after the container starts, retries a failure
  after 100 ms with gaps growing 1.25x up to `interval_seconds`, and confirms a pass 200 ms later,
  so `interval_seconds` is the slowest start-up probe rate, not a wait per probe. `timeout_seconds`
  bounds one probe, `healthy_threshold` counts passes in a row, `start_timeout_seconds` bounds the
  whole check (ARCHITECTURE §3 step 4).
- `volumes[].mount_path` must be a clean absolute path (no `..`, no `:`, at most 512 characters)
  outside the system directories `/proc /sys /dev /etc /run /var/run /boot /bin /sbin /lib /lib64
  /usr` and anything under them; otherwise 422 `volumes` with `mount_path must be a clean
  absolute path outside system directories (/proc /sys /dev /etc /run /var/run /boot /bin /sbin
  /lib /lib64 /usr)`. Compose and template imports apply the same rule per service.
- `volumes[].from_service` (a service id) makes the entry a mount of the volume `name` of
  another service of the same project (its owner) at this service's `mount_path`: both mount
  one volume and run on the owner's node (ARCHITECTURE "Shared volumes"). Checked on create and
  PATCH against the project's services, the same rules as the compose import, each a 422
  `volumes` that says what to change: the owner must be a service of this project (an id of
  another project or organization is "not a service of this project", never found), not being
  deleted, an image or Git service like the follower (no databases, Workers, static sites or
  platform services), with an own volume of that `name` that holds no DuckDB database; a
  service mounts the volumes of one owner only, does not mount its own, and cannot share its
  own volumes while it mounts another's (no chains); owner and follower run one replica without
  autoscaling; `size_gb` stays the owner's. A PATCH of an owner that removes or renames a
  volume a follower mounts, or scales it, is refused naming the follower. Deleting an owner
  while a service still mounts its volume is 409 (`web shares its volumes with worker; delete
  them first, or remove the shared volume from them`); deleting a follower removes only its own
  volumes. In a preview the pair uses the preview's own volume, never production's. On a node
  with gVisor the two services share the files but not file locks (each has its own sandbox), so
  only one of them may open a SQLite or other embedded database on the volume: hint
  `shared_volume_locks` on both, and a `Warning:` event in their deployments on such a node.
- A service with `volumes` is always `stateful` (forced `true`, so `recreate` and `replicas` 1;
  a body with `replicas` above 1 gets 422 `replicas`) unless `volume_overlap` is on: two copies
  never share a volume by accident. (Migration 0015 applied this to existing services: those
  that already ran several replicas on their volumes got `volume_overlap`, the others
  `stateful`.)
- `volume_overlap` (default `false`): two copies may mount the service's volumes at the same
  time during a deploy, so a service with volumes deploys without downtime. It makes a service
  with volumes non-stateful (`stateful` is forced `false`); every copy still runs on the node
  that holds the volumes. Database services reject it (422, field `volume_overlap`). On a
  service without volumes it means nothing: it is cleared and `stateful` is left as it was. A
  PATCH that turns it on moves `strategy: recreate` to `bluegreen` unless the body names a
  strategy; a PATCH that turns it off makes a service with volumes `stateful` again
  (`recreate`, `replicas` 1). A change is audited as `service.update` with
  `meta.changes.volume_overlap: {old, new}`.
- `duckdb` (default `null`): an embedded DuckDB database the service opens (image, Git and
  compose services; database services and Workers get 422 `duckdb`). Body
  `{mount_path?, storage?: "local" | "r2", r2?: {bucket, endpoint, region?, prefix}, writer?}`.
  `mount_path` defaults to `/data/duckdb`; a volume already mounted there is reused, otherwise a
  volume named `duckdb` is added. Without `writer` the service becomes `stateful` (`recreate`,
  `replicas` 1) and `volume_overlap` is refused, because DuckDB allows one writer. `writer`
  names a writer protocol the image declares in its `dev.berth.duckdb.writer` label
  (comma-separated); see "DuckDB writer protocols" below. Other values are 422 `writer`. `endpoint` is a host with an
  optional port and no scheme (`ACCOUNT_ID.r2.cloudflarestorage.com`), `region` defaults to
  `auto`, `prefix` is at most 160 characters in up to four segments of letters, digits, underscore or hyphen. Every deployment gets `DUCKDB_DATA_DIR` and
  `DUCKDB_STORAGE` (`local` or `s3`); with `r2` also `DUCKDB_S3_BUCKET`, `DUCKDB_S3_ENDPOINT`,
  `DUCKDB_S3_REGION`, `DUCKDB_S3_USE_SSL=true` and `DUCKDB_S3_PREFIX` =
  `<prefix>/production` or `<prefix>/preview-<environment id>`. These platform values replace
  variables of the same name. The bucket credentials are ordinary service variables
  `DUCKDB_S3_ACCESS_KEY_ID` and `DUCKDB_S3_SECRET_ACCESS_KEY`: a production deployment without
  them fails, and a preview without them uses a local database in its own volume. Once the
  service has a deployment in any environment, a PATCH that changes the backing volume name, `mount_path`, `storage`,
  `bucket`, `endpoint` or `prefix`, or removes `duckdb`, is 422 `duckdb` (the app would open
  an empty database); `region` and `writer` can still change. The one exception is moving a
  `""` or `handoff-v1` database to `lease-v1` on R2 with `"confirm_migrated": true` in the same
  PATCH body: the caller confirms the application already moved the data to that bucket and
  prefix, and the body drops the service's volumes. The change is audited with
  `meta.changes.duckdb: {old, new, confirm_migrated}`. Local DuckDB volumes have no Berth backups.
  Adding `duckdb` to a service that already has a deployment is 422 `duckdb` when it would
  move the data: when no volume is mounted at `mount_path` yet, when `DUCKDB_DATA_DIR` is not
  set, or when any value Berth injects differs from the one the service runs with now. The
  error names the key, never its value.
- `instance_addressing` (default `false`; non-database services, else 422): every instance gets
  its own address, reachable from every node of the environment, in `BERTH_INSTANCE_HOST`
  (a platform value that replaces a variable of that name). `writer: "lease-v1"` sets it.
  Audited as `meta.changes.instance_addressing: {old, new}`.
- `deployment_regions` (default `[]`): the node regions the service may run in, in order of
  preference (for a replicated database the first is also the region its primary belongs in);
  see "Deployment regions" below. Absent on create → `[]`; absent on PATCH →
  kept; `[]` → Auto. Responses always carry an array.
- PATCH merges the body onto the stored service: absent fields keep their value, including
  fields nested in `source`, `health` and `resources`; send `""` to clear a string such as
  `health.path` or `source.subdir`. Arrays are replaced, so `command: []` clears the command.
  Changing `source.type` replaces the whole source. The name (and so the slug) is kept on PATCH
  unless sent; the slug never changes. A service never becomes a database and a database never
  becomes another kind of service or another engine: changing `source.type` to or from
  `database` is 422 field `source.type`, changing `source.database_kind` 422 field
  `source.database_kind` (a database's credentials can be revealed, AGENTS.md rule 3).
- A service connected through the GitHub App (`source.github_repo_id` set) keeps its
  repository: a PATCH whose `source.repo_url` differs from the stored one (ignoring case, a
  trailing `/` and `.git`) is `422 invalid`, field `source.repo_url`. Create a new service to
  build another repository.

### Scaling and autoscaling

| Method | Path | Body / notes |
|---|---|---|
| POST | `/orgs/{org}/services/{service}/scale` | member (scope `deploy`): `{replicas, environment_id?}` → 202 deployment (`trigger: scale`, `queued`). Saves `replicas` (1–20) and adds or removes instances of the live version without replacing the others. In-place scaling applies to production only: `environment_id` defaults to production, and the id of a preview is 422 |
| GET | `/orgs/{org}/services/{service}/scale-events?limit=` | viewer: newest first, `limit` 1–200 (default 50) → `{items: [{id, org_id, service_id, environment_id, deployment_id?, from, to, actor, reason, blocked?, at}], next: ""}`. `actor` is a user id or `autoscale`; `reason` is one sentence without secrets; `blocked` marks an autoscale decision that could not be carried out (no deployment) |

`POST .../scale` answers 422 `replicas` outside 1–20; 409 `conflict` while `autoscale` is set
(change its bounds instead), for a service that cannot run interchangeable copies (a database,
a service with volumes or `duckdb`), while a deployment of the service is queued or running in
that environment (a release held for approval does not count) and when nothing is live there
yet; and while a canary is in progress (two versions serving): the request is refused when it is
made, with the message "two versions of this service are serving (a canary in progress); promote or
roll back the canary, then scale". 422 `invalid` with `field: environment_id` for a preview.
`quota_exceeded` when the new count does not fit the org quota; 503 `unavailable` without an orchestrator. A scale the orchestrator refuses (busy, nothing live)
puts the saved count back. A scale that fails later fails its deployment (for example when the live
version changed while it waited). Audited `service.scale` with `from`, `to`, `environment_id`, `deployment_id`;
each accepted scale also adds a scale event.

A scale deployment reuses the live image and the saved configuration. It never becomes the live
deployment: it ends `superseded` (also when there was nothing to change), and the instances it
started are recorded under the live deployment. It sends no notification and no commit status,
and release policies and the project's deployment policy script do not apply to it. A canary in
progress (two versions serving) refuses a scale when it is queued (409, above); one that begins
after the scale was queued fails that scale deployment. When removing instances, those on the node with
the most copies go first, newest first, after draining.

`autoscale` is `{min, max, cpu_percent?, memory_percent?, qps_per_replica?, p95_latency_ms?, in_flight_per_replica?}`:

- `min` ≥ 1, `max` ≤ 20, `min` ≤ `max`. At least one target. With several targets the one that
  asks for the most replicas decides.
- `cpu_percent` and `memory_percent` (10–95) are the wanted average use of the instance limit,
  so `resources.cpu_milli` / `resources.memory_mb` must be set (422 `autoscale.cpu_percent` /
  `autoscale.memory_percent`). `qps_per_replica` (1–100000), `p95_latency_ms` (50–60000), and
  `in_flight_per_replica` (1–10000) scale on HTTP ingress metrics, so the service must be HTTP
  with a port. `p95_latency_ms` adds replicas only when the ingress saw at least 20 requests in
  30 seconds: among fewer, one slow request is the P95. When autoscaling is blocked by quotas/capacity or pinned at `max`, the
  `autoscale_blocked` and `autoscale_at_max` alert rules fire.
- 422 `autoscale` for a service that cannot be scaled in place (see above). Workers can be
  autoscaled, except one that still has its old `/data` volume.
- Setting it clamps the saved `replicas` into `min`–`max`. While it is set, `replicas` is the
  autoscaler's: a PATCH that keeps `autoscale` ignores a `replicas` it sends.
- It applies to production only. Previews of an autoscaled service run one copy.
- The panel looks every 10 s. The signals are the last 30 s of agent heartbeats (container CPU
  and memory) and of the ingress (request rate), timed by the panel's clock. A scale-up waits 30 s
  after the previous one and at most doubles the count per step. A scale-down follows the highest
  demand of the last 5 minutes and removes at most a quarter per step, at least a minute apart. With
  missing or partial measurements nothing changes, and nothing scales down until the whole
  5 minutes were watched (also after a panel restart).
- It looks only when no deployment of the service is queued or running. While a canary is in
  progress it waits, like it does for a running deployment, and records no failed deployment.
  A request-rate target (`qps_per_replica`) on a service with no domain in production is
  recorded as a blocked scale event, "the request-rate target cannot be measured: the service has
  no domain in production", instead of being skipped silently. A scale that fails
  puts the saved count back to what runs and is retried with a growing delay; it is recorded
  as a blocked scale event, at most once per 30 minutes, as is a service that stayed at `max` for 15
  minutes while the load asked for more. Events are kept 30 days.
- The quota counts an autoscaled service at its `max`.

### Pause and resume

A paused service runs nothing: its containers are stopped and removed in every environment
(production and previews), and nothing starts it again until a member resumes it. It is not a
delete: settings, variables, domains, certificates, volumes, backups and the deployment history
stay as they are. Any service the API lists can be paused, databases and their replicas included
(members and proxies stop, the data stays on its volumes, no replica is promoted meanwhile).

| Method | Path | Body / notes |
|---|---|---|
| POST | `/orgs/{org}/services/{service}/pause` | member (scope `deploy`): no body → 200 `{service, containers_stopped, containers_queued, deployments_cancelled}`. `service` is the service with `paused: true` and `paused_at`. Queued and running deployments of the service are cancelled first (a running one ends `failed` with "The service was paused, so nothing is built or started for it."), then its instances leave the routes and are stopped with the service's `stop_grace_seconds`. `containers_queued` counts containers on a node that could not be reached; they are removed when it reconnects. Pausing a paused service is accepted and stops whatever still runs of it |
| POST | `/orgs/{org}/services/{service}/resume` | member (scope `deploy`): no body → 200 `{service, deployments, not_started}`. Clears the pause and queues one deployment (`trigger: resume`) in every `active` environment where the service has a live deployment: that deployment's image starts again with the configuration saved now; nothing is rebuilt. `deployments` is empty for a service that was never deployed (it is simply deployable again). A sleeping preview gets none: its own wake starts the service. If no environment can be queued (an error), the service stays paused; if only some cannot, the service is resumed and `not_started: [{environment_id, name}]` (always present, usually empty) names the environments left stopped, which need a deployment. Two things the pause skipped are then made up for, with ordinary deployments that are not in `deployments`: an active preview opened during the pause gets the service (`trigger: pr`, the pull request's commit), and a push to the service's branch made during the pause is deployed to production (`trigger: push`; it supersedes the restart there unless that already runs, and a release freeze still holds it). 409 `conflict` while a pause of the same service is still stopping containers |

`GET` of a service and the service list carry `paused` (bool, always present) and `paused_at`
(time, only while paused). `PATCH` and create ignore both in a body. A paused service's
environment status carries no `runtime_status`: it runs nothing on purpose.

While a service is paused:

- `POST .../deployments`, `POST .../scale`, a rollback, a promotion and the deploy webhook answer
  **409 `service_paused`** ("the service is paused; resume it first"). Settings, variables and
  domains can still be edited; they apply when it is resumed.
- A push to its branch is not deployed (the newest one is when the service is resumed),
  previews do not start it (resuming starts it in those opened meanwhile), and autoscaling, node failover, container recovery, node drain and moves off a node
  skip it. Its cron jobs report `paused_reason: "service_paused"`, and a run in progress is
  cancelled.
- The hostnames of a public service answer 503 with `X-Berth-Error: SERVICE_PAUSED` and the
  "Service paused" page (JSON with `Accept: application/json`) instead of
  `DEPLOYMENT_NOT_READY` or a preview's wake page. Certificates keep renewing. Changing a
  paused database's external access saves the setting and answers warning `service_paused`
  instead of queueing a redeploy.
- It still counts against the org quota, which adds up configured limits, not running containers.
  `resume` checks the quota like a deployment (429 `quota_exceeded`).

Errors: 403 for a viewer; 404 for a service of another org; 409 `conflict` when resuming a
service that is not paused, and when pausing a service the platform runs for a project
capability (D2: turn the capability off instead); 503 `unavailable` without an orchestrator.
Audited `service.pause` (`name`, `containers_stopped`, `containers_queued`,
`deployments_cancelled`; not again for a repeated pause) and `service.resume` (`name`,
`deployments`: the queued deployment ids). A resume deployment is not a release: release
policies, freezes and the deployment policy script do not apply to it.

CLI: `berth service pause --service ID` and `berth service resume --service ID`. Both are
catalog commands, so `berth mcp` and the panel's `/mcp` reach them through `berth_write` with
the caller's `deploy` scope (`service pause` is marked destructive). The application SDKs
(Config, Queues and Alarms) carry no management calls and have none for this either: their
token is an environment's runtime credential, which must not be able to stop a service.

### Scale-to-Zero (idle sleep and auto-wake)

Stateless public `http` services (non-database, non-worker, non-static, non-stateful, no
volumes, no embedded DuckDB, `port > 0`, `public: true`) may set `scale_to_zero` on create or
`PATCH /orgs/{org}/services/{service}`:
`{enabled: true, idle_minutes?: 15 (5..1440), wake_timeout_seconds?: 60 (5..180)}`.
Service responses include `scale_to_zero`, `sleeping` (bool), `sleeping_at`, and
`last_active_at`.

When production HTTP traffic is quiet for `idle_minutes`, the panel stops the service's
production containers and routes its domains to the panel's auto-wake handler
(`EdgeHost.auto_wake = true`). The next request wakes the service from its last live
deployment image with no rebuild (`trigger: "wake"`):
- Browser requests (`Accept: text/html`) receive an auto-refreshing wake page until healthy.
- Non-browser API/webhook callers hold the connection synchronously up to `wake_timeout_seconds`
  (bounded to 64 concurrent waiters per service) and transparently reverse-proxy the original
  request to the newly healthy backend (`X-Berth-Woke: 1`). Pass `X-Berth-No-Wait: 1` to skip
  synchronous holding; timeouts or waiter saturation fall back to `503 Service Unavailable` with
  `Retry-After: 2`.
- Sleeping production services are skipped by autoscaling, failover, offline node moves,
  startup restarts, and `runtime_status` unhealthy checks; late-arriving containers from
  reconnecting nodes are swept automatically (`sweepSleeping`). Manual controls:

| Method | Path | Body / notes |
|---|---|---|
| POST | `/orgs/{org}/services/{service}/sleep` | member (scope `deploy`): immediately scales an eligible active Scale-to-Zero service to zero production containers → 200 `{service, containers_stopped, containers_queued, deployments_cancelled}`. Audited `service.sleep` |
| POST | `/orgs/{org}/services/{service}/wake` | member (scope `deploy`): wakes a sleeping Scale-to-Zero service from its last live production image (no rebuild; quota-checked like a deployment) → 200 `{service, deployment?}`. Audited `service.wake` |

CLI/MCP: `berth service sleep`, `berth service wake`, and `berth service update --scale-to-zero-enabled --scale-to-zero-idle-minutes --scale-to-zero-wake-timeout`.

### Deployment regions

`deployment_regions` is an ordered allow-list of node regions (ARCHITECTURE §10 "Deployment
regions"). `[]` is **Auto** (Berth schedules on any node, exactly as before regions existed).
A non-empty list is strict for every placement: deploy, scale, rollback, failure recovery,
drain/offline moves, previews and database members. More regions never add replicas; with
enough replicas copies spread over distinct selected regions first, then distinct nodes.

For a replicated database (PostgreSQL, MySQL, Redis/Valkey, MongoDB, libSQL) the **first entry
is the preferred primary region**: no extra field. Each deployment's switchover goes to a ready
replica in that region when there is one and moves a primary that is elsewhere in the list back
there (never to a replica that is not ready); reordering the list and deploying moves the
primary by a planned switchover without data loss. Automatic failover after a node loss is not
affected: it promotes the most advanced replica and uses the order only to break ties.

Validation (422, `field: deployment_regions` or `deployment_regions[i]`): each entry is a
lowercase region (`^[a-z][a-z0-9-]{0,31}$`), at most 16; duplicates are dropped keeping the
first; a region that is not already saved on the service must be the label of at least one
node. PATCH audits `service.update` with `meta.changes.deployment_regions: {old, new}`.

Before saving a changed list PATCH evaluates the service in every environment. When a
node-local volume, an external-access port, or a MongoDB/libSQL member is on a node outside
the new list, PATCH answers **409 `data_migration_required`** and saves nothing:

```json
{"error": {"code": "data_migration_required", "field": "deployment_regions",
  "message": "the service's data is on a node outside the selected regions",
  "conflicts": [{"environment_id": "env_…", "environment_name": "production",
    "kind": "volume", "node_name": "hk-1", "region": "hk",
    "message": "volumes are on node hk-1 (region hk)"}]}}
```

`kind` is `volume`, `external_access` or `database_members`. Other changes are saved; the
plan's `requirement` tells the client what applies them.

`GET /orgs/{org}/regions` lists every non-empty node region: `workers` counts online,
connected, in-service, uncordoned, isolated workers there and `available` is `workers > 0`.
No node ids, names, addresses or other tenants' data. Sorted by region.

Placement plan (`GET .../placement`, `POST .../placement/check`):

The plan also carries `dns`: `[{host, points_to, recommended}]`, the service's hostnames whose
last DNS check points to ingress nodes in another region than the service runs in (for a
selected list: than the list), with the ingress nodes to point them to instead; non-empty, it
comes with the warning `dns_cross_region`. Such a hostname works over the mesh and crosses
regions on every request. It is information: it never refuses a list.

```json
{"environment_id": "env_…", "mode": "selected", "deployment_regions": ["us-west", "hk"],
 "replicas": 2, "requirement": "redeploy",
 "regions": [{"region": "us-west", "selected": true, "available": true, "instances": 0},
             {"region": "hk", "selected": true, "available": true, "instances": 1},
             {"region": "sg", "selected": false, "available": true, "instances": 1}],
 "instances": [{"id": "ins_…", "state": "healthy", "node_name": "sg-1", "region": "sg",
                "in_selection": false, "member": 0, "role": "primary"}],
 "volume": {"node_name": "hk-1", "region": "hk", "in_selection": true, "container_engine": "docker"},
 "conflicts": [], "warnings": [{"code": "replicas_below_regions", "message": "…"}]}
```

- `mode`: `auto` (empty list) or `selected`.
- `regions`: the selected regions in order, then other regions where instances of this
  environment run (`""` for a node without a region). `instances` counts starting, healthy
  and draining instances (members and proxies included).
- `instances[]`: the environment's starting, healthy and draining instances. `node_name` and
  `region` are those of the node it runs on (only nodes that hold this service's own
  instances, volumes or members are ever named). `member`/`role` only for database members
  and proxies (proxies have `role: proxy` and no `member`).
- `volume`: the node of the service's volumes in this environment (the recorded volume node,
  else the node its live instance runs on), `null` without one and for replicated databases,
  whose members each keep their own volume (see `instances` and `conflicts`).
- `requirement` over all environments: `none`, `redeploy` (stateless instances run outside:
  deploy to apply), `replication` (replicated PostgreSQL/MySQL/Redis members run outside: the
  next deployment adds in-region members, switches the primary over once and removes the
  outside members; their volumes stay on their nodes; a user database still running as its
  single pre-member copy counts that copy as member 0), `data_migration_required` (see above;
  `conflicts` lists why).
- `warnings[].code`: `replicas_below_regions` (fewer replicas than selected regions),
  `volume_single_region` (a non-replicated service with volumes runs all copies on its volume
  node whatever is selected), `region_unschedulable` (a selected region has no schedulable
  worker now; message names it), `region_arch_mismatch` (the plan's `image_arch`, the
  architecture of the environment's live image, is known and every schedulable worker of a
  selected region has another known architecture: that region carries `arch_mismatch: true`,
  and a redeploy that reuses the image fails there until the service is built again from
  source), `replication_member_limit` (moving members would need more
  than five members at once, `replicas` + members outside; lower `replicas` first). The
  requirement stays `replication` and the list is saved, but the deployment fails before
  changing anything until `replicas` is lowered.

Deployment errors from regions name the cause: no schedulable worker in the selected regions,
no CPU room there, or a pin (volumes, external port, image present only on one node) on a node
outside them. Nothing ever runs outside a non-empty list.

The project Valkey (kv, queues, alarms) is not a service in CRUD; its list is set with
`PUT /orgs/{org}/projects/{project}/capabilities/valkey/regions` (owner; 409 `conflict` for a
regional KV store, whose cells are pinned to their regions through `.../valkey/mode`)
`{deployment_regions: [...]}` → the capabilities shape, whose `valkey` adds
`deployment_regions`. Same validation and 409 rule; a change queues the Valkey's deployment
when the requirement is `redeploy` or `replication`. Audited `capability.valkey_regions`
with `{deployment_regions, previous}`.

Readiness hint codes (`check`), each with an English `message`:

| Code | Level | Meaning |
|---|---|---|
| `public_without_port` | warn | public but `port` is 0, so nothing can reach it |
| `no_health_path` | warn | a port but no `health.path`: readiness is only a TCP connect (not for `grpc` services) |
| `grpc_edge_bypass` | info | a public `grpc` service: gRPC skips the edge, and domains whose edge enforces protection, a blocking WAF or a script answer `EDGE_UNAVAILABLE` |
| `background_no_health_command` | info | a `background` service without `health.command`: a running container counts as healthy |
| `stateful_recreate` | warn | stateful services always deploy with recreate (briefly down: stop old → new healthy, about the app's stop + start time) |
| `recreate_downtime` | warn | strategy `recreate` on a non-stateful service (downtime) |
| `single_replica_recreate` | info | one replica + recreate: down during each deploy and node restart |
| `single_replica` | info | one replica with a port: zero-downtime deploys, but no redundancy |
| `volumes_not_stateful` | warn | volumes on a non-stateful service without `volume_overlap`; no longer produced for saved services (volumes imply `stateful`), kept for older clients |
| `volume_overlap` | info | `volume_overlap` is on: copies share the volumes during deploys, all on the volume node |
| `shared_volume_locks` | warn | the service mounts another service's volume, or another service mounts its volume (`volumes[].from_service`): on gVisor nodes file locks are per service, so one embedded database (SQLite) must not be opened by both |
| `short_drain` | info | `drain_seconds` < 5 with a port |
| `short_stop_grace` | info | `stop_grace_seconds` < 2 |
| `start_timeout_too_short` | warn | `start_timeout_seconds` < `interval_seconds` × `healthy_threshold`, so a deploy fails unless the app is ready almost at once |

### Moving a service with volumes to another node

Platform admins only (a member gets 403): the nodes are the platform's, and the service is
stopped while its volumes are copied. A service without volumes is not moved this way; change
its deployment regions and deploy.

| Method | Path | |
|---|---|---|
| GET | `/orgs/{org}/services/{service}/node-migrations?environment=` | admin → `{environment_id, has_volumes, volume_node_id, image_arch, nodes: [{id, name, region, arch, current, eligible, reason}], migrations: [...], retention_hours}`. `environment` defaults to production. `eligible`: an online, in-service, uncordoned worker other than the volume node that can run the service's image. `image_arch` is the architecture of the environment's live image (the one a move starts on the destination; `""` unknown, e.g. a registry image) and `arch` the node's (`""`: an older agent); when both are known and differ the node is not eligible and its `reason` is `arch_mismatch` (`""` otherwise). `migrations` are this environment's, newest first (at most 20) |
| POST | `/orgs/{org}/services/{service}/node-migrations` | admin: `{node_id, confirm: "exact service name", environment_id?}` → 202 the migration. Wrong name or no node → 422 (`field: confirm` / `node_id`); a service without volumes → 422. 409 with the reason in `message` when it cannot move now: no volumes on any node yet, already on that node, a move already running, the volume node unreachable or being taken offline, the destination not an available worker, without room for every replica of the service, or of another architecture than the service's image, a destination without a region for a service limited to regions, a replicated database, managed object storage, a service that shares a volume with another service (owner or follower: they stay on one node), or an image built on the node without a registry. Audited `service.migrate` |

A migration: `{id, service_id, environment_id, from_node_id, to_node_id, state, phase, reason,
volumes, copied_bytes, dormant, created_by, created_at, finished_at, source_cleanup_at,
source_removed_at}`. Taking a node offline records one for every service whose data it moves
(`created_by: ""`, no `source_cleanup_at`: those source volumes are kept), so they appear in
the service's list too. `dormant`: the service ran nothing when the move began, so the move
starts nothing. `state` is `moving`, `done` or `failed`; `phase` is the last step reached
(`stopping`, `copying`, `switched`); a zero time is unset. `copied_bytes` is how much of the
volumes' archives has reached the destination (over all volumes, updated every few seconds
while `copying`); there is no total, because an archive is streamed, not measured first. The
copy has no time limit of its own: it fails only when no data moved for 10 minutes (reason
"volume transfer stalled"). The move runs in the background: the service's deployments
are held, its instances stop, each volume is copied and verified (size and SHA-256), then the
volume pin, the destination's deployment and, for a service limited to regions, the
destination's region in `deployment_regions` are committed together. Until that commit a
failure starts the service again on its old node with its data unchanged, and the regions are
restored if the destination never ran a container. After a `done` move the volumes on the old
node are kept until `source_cleanup_at` (72 hours) and then removed; they are never removed
while the volume pin is on that node.

## Variables (hidden by default)

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/environments/{env}/variables` | list of `{id, key, last4, service_id, build_time, updated_at, updated_by}`, never values; `service_id` `""` = all services of the environment |
| PUT | `/orgs/{org}/environments/{env}/variables` | member: `{items: [{key, value, service_id?, build_time?}]}` upsert 1–500 by (service_id, key); value required. Returns the stored rows as a list (same shape as GET) |
| DELETE | `/orgs/{org}/variables/{variable}` | member |
| GET | `/orgs/{org}/environments/{env}/services/{service}/files` | the service's config files in that environment (below): list of `{id, environment_id, service_id, path, mode, uid, gid, size, updated_at, updated_by}`, never the content |
| PUT | `/orgs/{org}/environments/{env}/services/{service}/files` | member (same write rules as variables): `{path, content, mode?, uid?, gid?}` creates or replaces the file at `path` → 200 the stored row (no content). `mode` defaults to `0444` (an integer, e.g. `416` for `0640`), `uid`/`gid` to 0 |
| DELETE | `/orgs/{org}/environments/{env}/services/{service}/files/{file}` | member → 204 |
| POST | `/orgs/{org}/environments/{env}/variables/copy` | member: `{from_environment, keys: [...], from_service_id?, to_service_id?}` copies selected keys server side in the same project. Supply both service IDs to copy effective source-service values into the target service, including within one environment. Service overrides take precedence over environment-wide values. Hidden platform services are unavailable. Values never leave the server; returns `{items: [copied rows], next: "", copied: n, missing: [keys not found]}` |
| POST | `/orgs/{org}/environments/{env}/variables/{variable}/reveal` | member: `{id,value}` for this exact saved variable; session/CSRF, 20 requests/5 min/user, `no-store`, value-free audit. List/write responses still omit values. The UI keeps the value only in local state and hides it after 60 s, on hidden tab, scope change or unmount. |

**Config files.** A service can bring up to 16 files (64 KiB each, 256 KiB in total) that the
panel writes into the container's own filesystem before it starts: for apps that are configured
by a file (a Prometheus `web.yml`, a Gatus `config.yaml`). `path` is a clean absolute path to a
file, not under `/proc`, `/sys` or `/dev` and not under one of the service's volume mount paths
(the volume would hide it); `/etc` and `/usr` are fine, nothing is mounted. Like variables,
files belong to one (environment, service): a preview environment starts with none, and the
content is encrypted with the org key, never returned (list and write answer metadata only: no
digest of the plaintext, because a hash of a small file is an offline guess oracle; compare
`updated_at` to see a change), never logged, and audited without it (`service_file.set`,
`service_file.delete`: path and size). A change takes effect at the next deployment.
422 for a bad path, mode or size, a seventeenth file, a file under another file's path, a path
under a volume, or a database that starts as cluster members (Postgres, MySQL, Redis, MongoDB,
a replicated Valkey or D2), which never receives files. A file keeps the `uid`/`gid` it is
stored with, whatever user the container runs as. Predeploy and cron command jobs get the
service's files, entrypoint and user. The files travel to the agent in the start command over
the mTLS stream; a node
agent that predates them refuses the start with "service config refused: upgrade this node
agent", so a service is never started without its files (the same refusal applies to a service with a `user` or an `entrypoint`). CLI: `berth service-file list|set|delete`
(`set` takes `--path`, `--content` or `--content-file`, `--mode` in octal, `--uid`, `--gid`).
Bearer scopes: `variables:read` / `variables:write`.

Keys: `^[A-Za-z_][A-Za-z0-9_.-]{0,127}$`, not starting with `BERTH_` (any case). Dots and dashes allow names such as OpenSearch's `discovery.type`; they are passed to the container as written, but a dotted name cannot be referenced as `${KEY}` in a compose file, and it is not passed to builds as a build secret or build variable. Values up to 64 KiB.
`last4` is the last 4 characters of values of 20 characters or more, the last 2 for 12–19, and
`""` for shorter values, so a hint never gives away a large share of a short secret (the web
shows `••••` when it is empty). The backup target's `secret_key_last4` follows the same rule.

`berth variable copy --from ENV --from-service SOURCE --to-service TARGET --keys A,B` uses
that same server-side re-encryption path. Copying variables returns metadata and preserves build
scope. Retries replace the same target rows. The original environment-only copy behavior is retained.

Platform-generated Config/KV/Cron/Queues and object-storage binding credentials are runtime-only: the agent wrappers
inject them into service containers and one-off jobs, not build requests. They are not user
variables and cannot be read through the reveal endpoint; platform-service credential rows
are also excluded from reveal. A user-supplied `CRON_SECRET` is a separate user variable and
retains the explicit reveal/build-time rules above. BuildKit secret mounts do not prevent
application code from copying an explicitly supplied build variable into its output.

## Export and import

Moves projects between organizations or panels as one file (issue #95). The file is a
`BerthExport` document; it never carries IDs, and an import resolves every name in the
**target** organization.

| Method | Path | Body / notes |
|---|---|---|
| POST | `/orgs/{org}/export` | member: `{project_ids?: [...], service_ids?: [...], include_values?: false, passphrase?, format?: "json"\|"yaml"}` → 200 the document as `application/json` or `application/yaml`, `Content-Disposition: attachment`, always `Cache-Control: no-store`. No IDs: every project of the org; `project_ids`: those projects; `service_ids`: only those services (with their project). An ID of another org → 404. At most 50 IDs. An export the import would refuse (over 4 MiB, e.g. many large values as base64, or over the counts below) → 422 suggesting a per-project export or one without values. Bearer tokens need `projects:read`, `services:read` and `variables:read` (the document holds service settings and variable metadata). `include_values: true` needs a member or owner (403 for viewers), bearer scope `secrets:reveal` as well, and a `passphrase` of 12–1024 characters (422 otherwise); it counts against the reveal limit (20 requests/5 min/user, shared with variable reveals) → 429 with `Retry-After`. Audited `org.exported` (scope, project ids, counts, `sealed`; never values) |
| POST | `/orgs/{org}/import?dry_run=1` | member: `{document?: <object>, document_text?: "<JSON, YAML, TOML, or Procfile>", source_format?: "berth"\|"auto"\|"coolify"\|"dokploy"\|"caprover"\|"vercel"\|"railway"\|"render"\|"fly"\|"heroku"\|"compose"\|"docker-compose", project_name?: "<optional target project>", passphrase?, conflict?: "skip"\|"overwrite"\|"rename", project_id?}` → 200 plan (below, including detected `source_format` and conversion `warnings`); nothing is written. External platform formats (`coolify`, `dokploy`, `caprover`, `vercel`, `railway`, `render`, `fly`, `heroku`, `compose` / `docker-compose`, or `auto`) convert into the standard `BerthExport` schema, stripping plaintext env values (emitting non-leaking warnings), mapping sleep/auto-stop hints (`sleepApplication`, `auto_stop_machines`) to `scale_to_zero`, detecting database containers to suggest Berth Managed Databases, and rejecting unsafe host bind mounts, Docker sockets, `privileged`, and `network_mode: host`. Bearer tokens need `projects:write`, `services:write` and `variables:write`, and `secrets:reveal` whenever the document has a `secrets` block or a `passphrase` is sent (a plan compares sealed values with stored ones). Opening an envelope counts against the reveal limit; a dry run that opened one is audited `org.import_planned` (counts and `compared_variable_ids`, the ids of the variables whose stored values were compared; never values). A key derivation that does not finish before the request ends (cancelled, or waiting for one of the two KDF slots) → 503 `unavailable`, retryable. Document up to 4 MiB; body up to 12 MiB to allow for escaping in `document_text` |
| POST | `/orgs/{org}/import` | same body → 200 the same shape, applied in one transaction. Audited `org.imported` (counts, policy) plus the entries the regular endpoints write, with `from: "import"`: `project.create`, `project.update`, `project.preview_copy_keys`, `project.protection`, `project.previews_closed`, `service.create`, `service.update`, `variable.set` (key, never value) and `domain.create` |

The document (`apiVersion: berth.dev/v1`, `kind: BerthExport`; unknown fields are errors):

```yaml
apiVersion: berth.dev/v1
kind: BerthExport
metadata: {exported_at, scope: org|project|service, values: excluded|encrypted, warnings: [{project, service, message}]}
projects:
  - name: Shop
    slug: shop
    previews: {enabled, idle_hours, copy_keys: [KEY]}       # optional
    protection: {previews, production, forward_user}       # optional
    toolbar: {previews, production}                        # optional
    services:
      - {name, slug, source: {type: git|image|compose, repo_url, branch, subdir, dockerfile_path, image, compose_file, compose_service},
         kind (http|grpc|background; always exported, absent in older files = http), port, public, replicas, strategy, canary_percent, health, resources: {cpu_milli, cpu_request_milli, memory_mb, memory_request_mb?, memory_priority?},
         drain_seconds, stop_grace_seconds, command, entrypoint, user, volumes, volume_overlap, duckdb, instance_addressing,
         deployment_regions, build, production_deploy}
    environments:
      - name: production
        variables: [{key, service: <service slug, absent = every service>, build_time, value: null, encrypted}]
        config_files: [{service: <service slug>, path, mode, uid, gid, size}]   # metadata only, never content
        domains: [{hostname, service: <service slug>}]
secrets: {alg: scrypt+aes-256-gcm, kdf: {name: scrypt, n: 32768, r: 8, p: 1, salt}, nonce, ciphertext}   # only with include_values
```

Limits: 20 projects, 50 services and 100 domains per project, 200 domains and 2000 variables
per document. `previews`, `protection` and `toolbar` may be left out of a hand-written file: a
new project then gets the defaults (preview protection and the preview toolbar on, previews
off) and an existing one keeps its settings, even with `conflict: overwrite`.

- **Values.** `value` is always `null`; a file with any other value is refused (422). With
  `include_values`, the values are decrypted and re-sealed inside `internal/panel/secrets` with
  a key derived from the passphrase (scrypt N=2^15, r=8, p=1, the only parameters accepted on
  import; at most two derivations run at once panel-wide; AES-256-GCM bound to the envelope
  format and `apiVersion`), so plaintext never appears in the file, in a response, a log or an
  audit entry. The sealed plaintext also holds the SHA-256 of the document's settings
  (everything but `metadata` and `secrets`, canonical JSON with sorted keys).
- **Opening.** A wrong passphrase or a damaged `secrets` block is one 422 (`field:
  passphrase`). A file whose settings were changed after the export (an image, a command, a
  build, copy keys, protection, ...), or sealed by a Berth from before the digest, is refused with a distinct 422 (`field: document`) that says to re-export the file: its
  values are never attached to settings someone edited. Import such a file without the
  passphrase (settings only), or export it again. Each value is encrypted with the target
  org's key without leaving the package; values over 64 KiB are a conflict. Variables of
  platform services (Valkey, D2, storage), of database and Worker services and of other
  organizations are never exported. Without a passphrase (or a file exported without values) a
  variable that does not exist yet is skipped, never stored empty; one that exists keeps its
  value.
- **Scope.** Projects with their preview settings, protection and toolbar; git, image and
  compose services with their build and deploy settings; production variables and custom
  domains. Not exported: database and Worker services (listed in `metadata.warnings`), preview
  environments, generated and storage hostnames, GitHub App repository links and registry
  credential IDs (warnings say to reconnect them), cron jobs, config documents, capabilities,
  geo/cache/WAF settings and data.
- **Config files.** Each service's config files are listed under the environment (`config_files`:
  service slug, path, mode, uid, gid, size) with a `metadata.warnings` entry per service; the
  content is never exported, with or without values, like a variable without a value. An import
  lists every such file as an item of kind `config_file` (`status: create`, `action: skip`,
  `reason` saying the file has no content and must be added to the service) unless the target
  service already has a file at that path (`unchanged`). A service that needs its file fails to
  start until it is added. The run-as `user` is exported and imported with the service.
- **Matching.** A project is matched by slug in the target org (or `project_id`, loaded through
  the target org: another org's project is 404; the file must hold one project); a service by
  slug in that project; a variable by (service, key) in production; a domain by hostname. An
  import never deletes anything.
- **Lock.** Domain DNS records are looked up before the transaction; services are quota-checked
  once per project. The transaction itself does no network I/O.

Plan: `{dry_run, conflict, values: none|excluded|encrypted|imported, items: [item], summary:
{create, update, unchanged, conflict, skipped}, warnings}`. `warnings` are the import's own
findings (a deployment region no node of this panel has is dropped from the service, with a
warning); the file's `metadata.warnings` are never echoed. Each item is `{kind: project|
environment|service|variable|config_file|domain, project, environment?, service?, name, status, action,
target?, id?, changes?: [field], details?, reason?}`. `details` shows what a create, rename or
overwrite writes: for a project `previews` (with `copy_keys`), `protection` and `toolbar`; for a
service `source` (image, repository), `command`, `build`, `port` and `public`.

| `status` | Meaning |
|---|---|
| `create` | does not exist in the target |
| `update` | exists and differs (`changes` lists the fields) |
| `unchanged` | exists and matches |
| `conflict` | cannot be imported as is (`reason`): an invalid service (including a change to `background` of a service that still has domains), a domain of a `background` service, a quota limit, a value over 64 KiB, a hostname attached to another service of the org or held anywhere else on the panel (never moved or attributed), a platform or unsupported service with that name, an environment other than production |

`action` is what the apply does: `create`, `update` (`conflict: overwrite`), `rename` (`conflict:
rename`, projects and services: a copy under a free slug in `target`, e.g. `web-3` (a service copy keeps the original's GitHub App repository), never a slug
the target or the document already uses; its domains then conflict with the original's),
`skip` (`conflict: skip`, the default, every `conflict` item, and variables without a value) or
`none`. Overwriting a service changes its settings but never its volumes, `volume_overlap`,
DuckDB, instance addressing, deployment regions or source type (`reason` lists those kept, and
they are not validated since they are not applied). `id` is the resource in the target org;
empty for creates in a dry run. Services are validated exactly like `POST .../services`
(`deployment_regions` errors name the region), so the plan's conflicts are the errors the apply
would hit.

A shared volume (`volumes[].from_service`) names its owner by **slug** in an export (ids belong to one
panel), also when the owner is not exported. An import writes owners first and resolves the slug to
the owner's id in the target project (the imported owner, else an existing service with that
slug), then checks the share like `POST .../services`; a follower whose owner is in neither is a
`conflict` (`it mounts volume uploads of web, which is neither imported nor a service of the
target project`).

CLI: `berth export --org ORG [--projects A,B] [--services S] [--format yaml] [--include-values
--passphrase-file FILE] --output FILE` and `berth import --org ORG --file FILE --dry-run
[--conflict skip|overwrite|rename] [--into-project PRJ] [--passphrase-file FILE]` (aliases of
`org export` and `org import`). The passphrase is read from a file or stdin, never argv;
`--file -` and `--passphrase-file -` cannot both read stdin. Web: **Export** in a project's
General settings, **Import** on the organization's projects page.

## Org variables (hidden by default)

Organization variables are defined once and inherited by the services they apply to. They are
encrypted with the org DEK (AAD `berth-org-variable-v1|org_id|key`) and leave the server only
as metadata, like environment variables. Every org variable is treated as a secret: it is
hidden in lists and redacted from runtime, build and job logs (the `core.PublicLogVariable`
allowlist still applies by key).

**Precedence** (highest first): the service's own variable > the environment-wide variable >
the org variable. A key set at a closer level replaces the org value for that service. An
environment or service value may also reference an org variable explicitly with
`${{ org.NAME }}` (spaces inside the braces are optional); the reference is replaced at deploy
time by that org variable's value when it applies to the service, and stays literal otherwise,
so a reference never reaches a value outside the org variable's scope. References are not
recursive (an org value is used as is).

**Scope.** `project_ids` and `service_ids` (both empty: every project) select where the
variable applies; a service matches when its project is listed or it is listed itself.
`production` (default `true`) and `previews` (default `false`) select the environment class.
Preview environments receive an org variable only when `previews` is `true` (rule 7: a
production value never reaches a preview implicitly). `previews: true` reaches every preview of
the selected projects, including previews of fork pull requests once a member approves them
(fork previews never deploy before approval); scope such values to projects without fork
previews, or keep them production-only. Platform and database services never
inherit org variables. A deleted project or service stays in the scope list, so deleting the
last target never widens a variable to the whole org. `build_time` also mounts the value as a
BuildKit secret during builds (never a build argument).

Values reach running services at the next deployment. Every write answers with `affected`,
the `(service, environment)` pairs the variable reaches before or after the write (narrowing a
scope still lists the targets that lose the value); clients redeploy them with
`POST /orgs/{org}/services/{service}/deployments` `{environment_id, mode: "redeploy"}`. The web
offers this as one action for every target with a live deployment, overridden ones included:
a closer value, or another variable there, may reference `${{ org.KEY }}`, and the server
does not record references. A stored scope ID whose project or service was deleted is kept and
not re-validated, so it never blocks a rotation; only IDs a write adds are checked. In
`ResolveBuild` a reference resolves only to a `build_time` org variable; others stay literal.

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/org-variables` | list of `{id, key, last4, build_time, production, previews, project_ids, service_ids, updated_at, updated_by}`, never values |
| POST | `/orgs/{org}/org-variables` | member: `{key, value, build_time?, production?, previews?, project_ids?, service_ids?}` creates, or replaces by key (fields left out keep their stored value). 201 `{variable, affected}`. At most 500 per org (checked in the write's transaction), 200 IDs per scope list; another org's IDs are 404; database services cannot be listed |
| PATCH | `/orgs/{org}/org-variables/{variable}` | member: the same fields, all optional; without `value` the stored value is kept. The key cannot change. 200 `{variable, affected}`; a variable deleted concurrently is 404, never re-created. `production` and `previews` cannot both be false |
| DELETE | `/orgs/{org}/org-variables/{variable}` | member: 200 `{affected}` (the targets it reached before deletion) |
| GET | `/orgs/{org}/org-variables/{variable}/affected` | list of `{service_id, service_name, project_id, project_name, environment_id, environment_name, environment_kind, live, overridden_by?}`; `overridden_by` is `service` or `environment` when a closer variable of the same key wins there |
| POST | `/orgs/{org}/org-variables/{variable}/reveal` | member: `{id, value}`; session/CSRF, the same per-user reveal limit as variables, `no-store`, value-free audit `org_variable.revealed` |
| GET | `/orgs/{org}/services/{service}/inherited-variables?environment=` | the org variables that reach this service in the environment (default production): list of the org variable metadata above plus `overridden_by?`. Metadata only |

Audit actions: `org_variable.set` (key and scope, never the value), `org_variable.delete`,
`org_variable.revealed`. Scopes for CLI/MCP tokens: `variables:read`, `variables:write` and
`secrets:reveal`, as for environment variables.

Export and import (above) do not include org variables yet: a moved project's services
inherit the target organization's org variables, which must be set there.

## Domains

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/services/{service}/domains?environment=` | list of domain views: `{id, service_id, environment_id, hostname, generated, cert_status, cert_error?, retry_at?, state, dns?, certificate?, routing?, created_at}` (below) |
| POST | `/orgs/{org}/services/{service}/domains` | member: `{environment_id, hostname}` → 201 domain view. Hostname is lowercased; it must not be under the platform base domain (or `sslip.io` without one) unless it is the generated name; never the panel host, the Headscale or DERP host (422); unique across all orgs (409, `field: hostname`). A custom domain starts with `cert_status: "waiting_dns"`, `state: "verifying"` and `dns.expected` already filled; its first check runs within seconds. Without DNS verification (`--no-acme`) it starts `pending` without `dns`, as before |
| DELETE | `/orgs/{org}/domains/{domain}` | member: deletes a custom domain (422 for generated platform hostnames; 404 for storage domains or foreign/unauthorized projects). If the deleted production domain was bound to Evumi analytics and no remaining production domain matches it, unbinds Evumi and refreshes Edge routes. Audited `domain.delete` `{hostname, service_id, environment_id}` |
| GET | `/orgs/{org}/services/{service}/domain-dns-targets` | where any custom domain may point: `{items:[{type:"CNAME"\|"A"\|"AAAA",name:"",value,node?}],next:""}`: the CNAME target (when `--domain-cname-target` is set), then the public addresses of every ingress node (any status) and the configured extra addresses. `Cache-Control: no-store` |
| POST | `/orgs/{org}/services/{service}/domains/{domain}/dns-check` | member ("Refresh"): checks DNS now and returns the domain view with the new `dns`. Restarts the hostname's DNS recheck backoff; a passing result wakes the certificate queue. Never places an ACME order itself and never resets the ACME failure backoff (`retry_at`). A request within 5 s of the last check returns that check, and one made while a check of the hostname is running waits for that check's result. Rate-limited per user (20 per 5 minutes, shared with nothing else) → 429 with `Retry-After`. Both service and domain must belong to the current org/service (else 404); a generated/platform hostname → 422; no certificate manager → 503. Audited `domain.dns_check` (hostname, status, reason) |
| POST | `/orgs/{org}/services/{service}/domains/{domain}/dns-auto` | member: `{enabled}` → the domain view with the new `dns_auto` (below). `true` turns automatic DNS records on and writes them now (the UI's Retry); `false` turns them off and deletes the records Berth created at the name. Custom domains only (422 `field: domain` for a platform hostname). 409 `conflict` while another pass for the domain runs; 503 `unavailable` without a certificate manager. Audited `domain.dns_auto` `{hostname, enabled, status}` |

`dns` (custom domains only; absent until the first check on domains made before this field):

| Field | Meaning |
|---|---|
| `status` | `verifying` (not checked yet), `not_found`, `invalid`, `proxy_blocked`, `valid`, `proxied`, `error`, `exempt` (DNS-01 certificate, HTTP checks skipped). Only `valid` and `proxied` allow a first certificate order |
| `reason` | stable code: `nxdomain`, `no_records`, `cname_dangling`, `mismatch`, `no_ingress`, `lookup_failed`, `challenge_blocked`, `https_redirect`, `unreachable`, `wrong_response` |
| `verification` | how a pass was proven: `direct` (answers are ingress addresses), `cname` (chain reaches the CNAME target), `http_probe` (a fresh challenge fetched through the answers reached Berth: NAT, load balancer, another CDN), `proxy` (Cloudflare, proven the same way), `dns01` (exempt) |
| `message` | English explanation of what was found versus expected and what to do |
| `apex` | the hostname is a registrable domain (no CNAME possible; use A/AAAA or ALIAS/flattening) |
| `expected` | records to create: `[{type:"CNAME"\|"A"\|"AAAA", name, value, node?}]`; `name` is relative to the registrable domain (`@` at the apex) |
| `found` | what public resolvers returned: CNAME chain then addresses, same shape |
| `warnings` | `[{code, message}]`: `aaaa_lookup_failed`/`a_lookup_failed` (one family failed, the other passes), `ipv6_unverified`, `https_redirect` (the path redirects to HTTPS but still reaches Berth), `system_resolver` (public resolvers unreachable) |
| `checked_at`, `next_check_at` | last check and the next automatic one (failing: 10 s doubling to 1 h; passing: hourly) |

### Automatic DNS records

When one of the organization's **own** DNS providers (not one the platform shares into it)
manages a custom domain's zone, Berth writes the records `dns.expected` lists through it: the
CNAME alone for a subdomain when a CNAME target is configured, else every A and AAAA target
(TTL 60; Cloudflare not proxied). It only changes or deletes records it created itself, and
deletes them when the domain is deleted or automatic records are turned off. A pass runs every
minute and right after a domain is added; records in place are read back every 10 minutes.
Writes are audited as `domain.dns_records` `{hostname, provider_id, created, deleted}`.

`dns_auto` (custom domains only; absent until the first pass):

| Field | Meaning |
|---|---|
| `off` | a member turned automatic records off for this domain; with `status: "off"`, `message` says when some of Berth's records could not be deleted and must be removed at the provider |
| `status` | `off`, `no_provider` (none of the organization's own providers manages the zone), `ambiguous` (more than one does, at the same zone), `pending` (being written), `created` (Berth's records are in place), `existing` (records someone else made already pass the DNS check, in any expected form), `conflict` (other records at the name; Berth does not overwrite them), `no_permission`, `failed` (any other error; retried after 2 minutes) |
| `reason` | for `no_permission`: `edit` (the credentials may not change records) or `zone` (they cannot see the zone). Retried every 10 minutes, or at once with `dns-auto {enabled:true}` |
| `provider_id`, `provider_name`, `provider_kind`, `zone` | the provider and zone used |
| `records` | the records Berth keeps (`created`) or found (`existing`): `[{type, value}]` |
| `conflicts` | the records at the name Berth did not create (`conflict`) |
| `message` | English explanation; never a provider response or a credential |
| `updated_at`, `verified_at` | last change of the state; last time the records were read back |

Permissions: the record APIs the providers' certificate permissions already cover (create,
list and delete records). Berth never edits a record in place.

`state` folds DNS and certificate status into what the UI shows: `verifying`, `pending_dns`
(`dns.status` `not_found`), `invalid_configuration` (`invalid`, `proxy_blocked`),
`issuing_certificate` (DNS passes or exempt; certificate `pending`/`issuing`/`deploying`, or
`waiting_dns` until the queue picks it up), `certificate_active` (`cert_status: "issued"`; a
`dns` that no longer passes is then a warning: the certificate keeps renewing) and `error`
(`cert_status: "failed"` with `cert_error`, or `dns.status: "error"`).

`cert_status`: `waiting_dns` (no order until DNS passes), `pending` queued, `issuing` an active
issuance, `deploying` signed but awaiting ingress confirmation, `issued` ready, `failed` a failed
attempt. `retry_at`, when available, is the next eligible ACME attempt after failure backoff or an
order cap. Failure backoff follows the hostname, so deleting/re-adding it preserves the failure
reason; order-limit waits expose an explanation in `cert_error`. A still valid certificate always
renews regardless of DNS (a renewal while DNS does not reach Berth is audited as
`domain.certificate_renewal_dns_warning`). DNS-01 requests and generated platform certificates
keep their own validation paths. DNS status transitions are audited as `domain.dns_status`
(actor empty; hostname, from, to, reason).

`routing` (generated hostnames under the base domain only; ARCHITECTURE "Placement-aware
generated hostnames"): `{mode, addresses?, cross_region, remote_ingress?, placement_dns}`.
`mode: "nearest"` means the hostname has its own A records, `addresses`, listing only the
ingress nodes near the service; `"wildcard"` means the organization wildcard answers with
every ingress node. With `"wildcard"`, `cross_region` is true when some of those ingress
nodes (`remote_ingress`, by name) are in another region than every instance while an ingress
near it exists: requests landing there work over the mesh but cross regions each time.
`placement_dns` says whether the organization is selected for placement-aware DNS.


Generated hostname of a service in an environment: `<service slug>-<env name>.<org slug>.<base_domain>`
when `base_domain` is set, else `<service slug>-<env name>-<org slug>.<public_ip>.sslip.io`; each
DNS label is cut to 63 characters. The service slug is the name lowercased with runs of other
characters turned into `-`, at most 32 characters.

## Deployments

| Method | Path | Body / notes |
|---|---|---|
| POST | `/orgs/{org}/services/{service}/migrate-backend` | member: `{environment_id, confirm?}` → 201 `{deployment, mode, instances, total, org_id, service_id, service, environment_id}`. Queues a deployment with `trigger: migrate` that reuses the live image and recreates only the routed instances published on a loopback address of a node that has a mesh address (`instances`) and counts every routed instance in `total`. `mode` is `rolling` (a service that may run several copies: one instance at a time on its own node, the new copy is routed before the old one leaves, the others keep serving) or `restart` (a stateful service with volumes or a database: its copy is stopped and started once, a clustered database replaces its members through its own procedure). `restart` without `confirm: true` → 409 `{error, needs_confirm: true, mode, instances, message}` and nothing is queued. Nothing to migrate → 409 `conflict`. Instances that already publish on a mesh address are never touched. Audited `deployment.migrate_backend` |
| POST | `/orgs/{org}/services/{service}/deployments` | member: `{environment_id, mode?, ref?, image?, override_reason?}` → 201 deployment (status queued). `mode` is `rebuild` (default), `redeploy` or `image` ([deploy an image by digest](#deploy-an-image-by-digest)). A production release is checked against the project's release policy first ("Release controls"): 403 when it is for owners only, 409 `release_frozen` in a freeze; with required approvals the deployment is queued but held. `ref` is a 7–40 hex commit SHA (git services only). In a preview environment without `ref`, a git service of the pull request's repository is queued with the preview's approved head commit (`commit_sha` is set in the answer; 409 when the preview has none or is `pending_approval`/`deleted`), and a git service of another repository with its branch head (GitHub App services), else the image of its last live deployment in the preview or in production, else its configured branch. Cancels older queued deployments of the same service+env. A public service with a port gets its generated domain on the first deployment request in each environment. 503 `unavailable` when the panel runs without a deployment orchestrator (nothing is created) |
| POST | `/orgs/{org}/deployments/{deployment}/rollback` | member: body optional `{override_reason?}` → 201 new deployment reusing that deployment's image or retained static bundle; 503 like above. A rollback passes freezes; it needs approvals only when the policy sets `rollback_needs_approval` |
| POST | `/orgs/{org}/deployments/{deployment}/cancel` | member: no body → the deployment, now `cancelled`; only before `switching` (else 409); a `recreate` deployment enters `switching` before it stops the previous version, so it cannot be cancelled after that |
| GET | `/orgs/{org}/services/{service}/deployments?environment=&status=&before=&limit=` | newest first, all environments unless `environment` is set; `status` is a comma-separated list of statuses (any of them matches); `limit` 1–100 (default 20). When a full page comes back, `next` is an opaque cursor (the last deployment's time and id) to pass as `before`; deployments that share a timestamp are neither skipped nor repeated. An unknown status or malformed `before` is 422 `invalid` |
| GET | `/orgs/{org}/deployments/{deployment}` | `{deployment, events, instances}` |
| GET | `/orgs/{org}/deployments/{deployment}/build-log` | text/plain, the stored deployment log (last 1 MB); empty once the logs were pruned. Every source has one: for a repository source the build output, then for every source the run phase (image pull summary, container start, each instance's start-up output until its health check, prefixed `[<instance short id>] `, redacted, then the route switch). Sections start with `==> ` (`Build`, `Deploy`, `Live`, `Failed`, `Cancelled`). Static sites use the [static deployment pipeline](#zero-container-edge-static-sites). Deployments made before this log existed, or run by older agents, have fewer lines (no pull progress or container output). A finished deployment's log carries an `ETag` with `Cache-Control: private, no-cache`, so a repeated read can answer 304; other logs are `no-store` |
| GET (SSE) | `/orgs/{org}/deployments/{deployment}/stream` | see below |
| GET | `/orgs/{org}/services/{service}/deploy-hooks` | viewer: list production deploy hooks (`id`, `name`, `mode`, `allow_ref_override`, `trigger_count`, `last_triggered_at`; never returns hook token) |
| POST | `/orgs/{org}/services/{service}/deploy-hooks` | `owner`/`admin`/`eng` (scope `deploy`): `{name, mode: "rebuild"\|"redeploy"\|"pull_image", allow_ref_override?, environment_id?}` → 201 `{token, hook}` (`bdh_...` shown once) |
| DELETE | `/orgs/{org}/services/{service}/deploy-hooks/{hook}` | `owner`/`admin`/`eng` → 204 |
| GET | `/orgs/{org}/services/{service}/deploy-trusts` | viewer: list the GitHub Actions deploy trusts of a service |
| POST | `/orgs/{org}/services/{service}/deploy-trusts` | `owner`/`admin`/`eng` (scopes `services:write` and `deploy`), and allowed to release by the project's policy: `{environment_id, repository_id?, repository_owner_id?, repository?, ref?, github_environment?}` → 201 trust. See [GitHub Actions deploy grants](#github-actions-deploy-grants) |
| DELETE | `/orgs/{org}/services/{service}/deploy-trusts/{trust}` | `owner`/`admin`/`eng` → 204; its grants stop working at once |
| POST | `/deploy-grants/github` | Public (no session): `Authorization: Bearer <GitHub Actions OIDC token>`, body `{org_id, service_id, environment_id}` → 201 `{token, expires_in}` |
| POST | `/deploy-hooks` or `/deploy-hooks/{token}` | Public (no session): authenticate with `Authorization: Bearer bdh_...` or path token; optional `{ref?}` when `allow_ref_override` is enabled → 201 deployment (rate-limited; subject to release policies) |

#### Deploy an image by digest

`POST /orgs/{org}/services/{service}/deployments` with
`{environment_id, mode: "image", image: "ghcr.io/acme/web@sha256:<64 hex>", ref?}` deploys an
image a CI system has already pushed.

- `image` is a digest without a tag, in the repository the service already uses: `source.image`
  of an image service, `build.actions.image_repository` of a Git service with the
  `github_actions` executor. Another repository, a tag, or another kind of service is 422. Docker
  Hub spellings (`nginx`, `docker.io/library/nginx`) count as the same repository.
- The pull credential is the one configured on the service; a request cannot choose one.
- `ref` is the full 40-hex commit the image was built from. It is required for Git services and
  optional for image services. When it is set, the node refuses the image unless its
  `org.opencontainers.image.revision` label is that commit.
- Pull request previews refuse this mode; they deploy their approved commit.
- `source.image` does not change. A later deployment without `mode` pulls the configured tag again;
  redeploy, rollback, scaling and failover keep the digest.
- `image` without `mode: "image"` is 422, so it is never silently ignored.

#### GitHub Actions deploy grants

A deploy trust lets the GitHub Actions jobs of one repository deploy one service to its production
environment without a stored secret. `repository_id` is GitHub's numeric id (default: the
service's connected GitHub repository). At least one of `ref` (one full ref, no wildcards) and
`github_environment` is required; every field that is set must match. `repository_owner_id` also
ends the trust when the repository is transferred. A service has at most 10 trusts.

A job requests a GitHub OIDC token with the audience `berth-deploy:<panel host>` and exchanges it at
`POST /deploy-grants/github` for a `bdg_` token that lives 15 minutes. The panel needs a public
https address (503 otherwise).

- The events `push`, `workflow_dispatch`, `release`, `schedule` and `repository_dispatch` are
  accepted. Pull request events are not, and neither is `workflow_run`: its token names the
  default branch even when a fork's pull request started the chain.
- Each GitHub token is accepted once. An unknown service and a trust that does not match both answer
  403 with the same message, and do not use up the token. Rate-limited per address.
- A grant acts as an engineer on that service and environment only: read the service and its
  domains, queue a deployment, upload static files, read, follow, cancel and roll back
  deployments. Other objects are 404, other endpoints 403. Release policies, freezes and
  approvals apply; a policy that lets only owners release refuses grants.
- Audited as `deploy_trust.create`, `deploy_trust.delete` and `deploy_grant.create` (with the
  repository, ref, commit, run and actor). Deployments have `created_by: "trust:<id>"`.

Every deployment carries `logs_pruned` (bool): its build log and events were deleted by log
retention (per service and environment, the newest 10 deployments created within 5 days keep
theirs; running and live deployments always do; panel flags `--deploy-log-keep` and
`--deploy-log-days`, each at least 1). The deployment itself, and rolling back to it, stay available.

`trigger` is `manual`, `push`, `pr`, `rollback`, `promote`, `webhook`, `config`, `wake`,
`migrate`, `scale`, `resume`, `upload`, `cli`, `mcp` or `restart-retry` (the one retry the panel queues for a deployment a
panel restart interrupted: same artifact, `rollback_of` names the interrupted deployment; see
ARCHITECTURE "One automatic retry after a panel restart"). Release controls add three fields: `awaiting_approval` (bool) and
`awaiting_since` (time) are set while a release waits for approval (the status stays `queued`),
and `override_reason` holds the reason an owner gave to release past a policy. All three are
omitted when empty.

Deployment stream events, in order:

1. `status` `{status, error?}`: the current status. For a terminal status the stream then closes after replaying any stored log of a static bundle.
2. For a running deployment with a stored build log: one `build_log` `{chunk}` holding the whole
   log so far, then live events:
   - `status` `{status, error?}` on every transition; `error` (human readable, no secrets) is
     set on a terminal status when the deployment failed. The stream closes after a terminal
     status.
   - `event`: a DeployEvent `{deployment_id, at, status?, message}`.
   - `build_log` `{chunk}`: new deployment log text (UTF-8, may hold several lines; the name is
     historical, it carries the run phase too).
   - `: ping` comments every 15 s.

The replay starts from the beginning on every (re)connect, so a client resets its log text
when the stream opens. A chunk published while the stored log is read can appear twice. Without
a deployment orchestrator the stream answers 503 `unavailable` for a running deployment.

## Release controls

A release policy limits what may go to production: who may release, how many approvals a
release needs, and freeze windows. There is one optional default per org and one optional policy
per project; a project's policy replaces the org default as a whole. No policy means no limits.

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/release-policy` | viewer (scope `org:read`): `{policy, frozen}`. `policy` is the stored default or `null`; `frozen` is `{name, until}` while a freeze is active, else `null` |
| PUT | `/orgs/{org}/release-policy` | owner (scope `org:admin`): the whole policy (below) → the same view. Missing fields take their defaults |
| DELETE | `/orgs/{org}/release-policy` | owner (scope `org:admin`) → 204 |
| GET | `/orgs/{org}/projects/{project}/release-policy` | viewer (scope `projects:read`): `{policy, effective, source, frozen}`. `policy` is the project's own or `null`; `effective` the one that applies; `source` is `project`, `org` or `none` |
| PUT, DELETE | `/orgs/{org}/projects/{project}/release-policy` | owner or project `admin` (scope `org:admin`) like the org routes; deleting makes the org default apply again |
| GET | `/orgs/{org}/approvals` | viewer (scope `services:read`): `{items: [deployment], next: ""}`, every deployment of the org held for approval, oldest first |
| GET | `/orgs/{org}/deployments/{deployment}/approvals` | viewer (scope `services:read`): `{required, approved, approvals: [{user_id, user_name?, decision, comment?, at}], can_approve, reason?}`. `can_approve` says whether the caller may decide now; `reason` says why not |
| POST | `/orgs/{org}/deployments/{deployment}/approve` | non-viewer allowed by policy (scope `deploy:approve`): `{comment?}` (≤ 500 characters) → the deployment |
| POST | `/orgs/{org}/deployments/{deployment}/reject` | non-viewer allowed by policy (scope `deploy:approve`): `{comment?}` → the deployment, now `cancelled` |
| GET / POST / DELETE | `/account/chat-identities`, `/account/chat-identities/begin`, `/account/chat-identities/{identity}` | Account ChatOps identity pairing (Telegram, Slack, Feishu, Discord) for interactive release approval buttons |
| POST | `/notify-interactions/{provider}/{org}/{channel}` | Public callback (native provider signature verified) processing interactive approve/reject button clicks against the paired Berth user's role and policy |

Policy: `{deployers, deployer_roles?, required_approvals, approvers, approver_roles?,
forbid_self_approval, rollback_needs_approval, approval_timeout_hours, freezes, updated_by,
updated_at}`.

- `deployer_roles` / `deployers`: explicit role set (`["owner", "eng", "qa"]`) or legacy single
  threshold (`eng`/`member` default, `qa`, or `owner`) defining who may release to production.
- `required_approvals`: 0–3 (default 0). `approver_roles` / `approvers`: explicit role set or
  legacy threshold (`owner` default, `eng`/`member`, or `qa`) defining who may approve.
  `forbid_self_approval` (default `false`): by default whoever may approve
  can approve a release they created, or leave it to someone else. With `true` the creator
  cannot approve it and someone else must (403 `forbidden` for the creator, and their approval
  does not count). `approval_timeout_hours`: 1–168 (default 24).
- `rollback_needs_approval` (default `false`): rollbacks need the approvals too.
- `freezes`: at most 20 windows `{name, kind, ...}` (name ≤ 80 characters). `kind: "once"` takes
  `start` and `end` (RFC 3339, `end` after `start`, at most 366 days). `kind: "weekly"` takes
  `start_day` and `end_day` (0 = Sunday … 6), `start_time` and `end_time` (`HH:MM`) and
  `timezone` (IANA name, default `UTC`); it may wrap over the end of the week and follows the
  wall clock of the zone.
- A PUT takes only these settable fields. `updated_by`, `updated_at`, `org_id` and `project_id`
  in the body are ignored; the server sets them.
- 422 `invalid` with `field` names the first bad input (`required_approvals`, `freezes[1].end`, ...).
  Audited `release_policy.update` (without the freeze details) and `release_policy.delete`.
  After either, held releases the policy no longer holds go back to the queue.

**What is a release.** A deployment is a release unless its `trigger` is `config`, `pr`, `wake`,
`migrate`, `scale`, `resume`, `upload`, `cli`, `mcp` or `restart-retry` (the platform re-running or previewing what is already decided). Policies
apply to releases to the production environment of application services. Platform services and
databases are exempt, and so are previews. A trigger the code does not know counts as a release.

**Checks.** Every deployment is checked in two places.
1. The API (`POST .../deployments`, rollback, Worker deploy) answers at once: 403 `forbidden`
   when `deployers` is `owner` and the caller is not (scripts and webhooks have no member behind
   them and pass), 409 `release_frozen` in a freeze. A rollback is never refused for a freeze.
2. The orchestrator checks again before the deployment policy script runs, whatever queued it
   (API, push, promotion, webhook, retry). This is the check that enforces the policy: a freeze
   fails the deployment with the reason; missing approvals hold it; an unreadable policy fails it
   with "the release policy could not be read; nothing was deployed".

**Held releases.** With `required_approvals` above 0 a release is queued as usual and then held:
`status` stays `queued`, `awaiting_approval` is `true` and `awaiting_since` is set. The queue
skips it, and a user's cancel or a newer deployment of the service cancels it like any queued
one. A scale or an autoscale is not blocked by it. Approvals count when they come from different
users (the creator too, unless `forbid_self_approval`); one rejection cancels the release
for good. With enough approvals the deployment returns to the queue and runs. If a freeze is
active when the last approval arrives, the deployment stays held (`awaiting_approval` stays
`true`) and the timeline says it deploys when the freeze ends. The sweep, which looks at every
held release once a minute, returns it to the queue when no freeze applies any more. The same
sweep also releases any held deployment its policy now allows. `GET .../approvals` reports the real
`required` and `approved` counts during a freeze, so `approved >= required` with the project
policy `frozen` means "approved, waiting for the freeze to end". A release nobody
decided on within `approval_timeout_hours` is cancelled. When a release goes live, held releases of
the same service that are older than it are cancelled, so an old approval never puts an older
version over a newer one. Who may decide is the policy's `approvers` (403 `forbidden` with the
reason otherwise); 409 when the deployment is not held or the caller already decided.

**Overrides.** `override_reason` (≤ 500 characters) on `POST .../deployments`, rollback and Worker
deploy releases past a freeze and past the required approvals. Only owners may use it, and a
bearer token also needs `deploy:approve` (403 otherwise). It is ignored when no policy applies.
Audited `deployment.override`, and a notice goes out.

**Pushes.** A push to the production branch during a freeze queues nothing; it is logged
(`deployment.held`, actor `github`) and announced. The commit stays the branch head and can be
deployed after the freeze. A push that is queued is audited `deployment.create` with actor
`github`, and is held for approval like any other release.

Notifications: kind `deployment.release_control` ("Notifications"). Audit actions:
`release_policy.update`, `release_policy.delete`, `deployment.approve`, `deployment.reject`,
`deployment.override`, `deployment.held`.

## Logs and metrics

| Method | Path | Body / notes |
|---|---|---|
| GET (SSE) | `/orgs/{org}/services/{service}/logs?environment=&tail=200&follow=1&instance=&since=` | event `log`: `{instance_id, at, stderr, line}`; `since` (RFC 3339, nanoseconds allowed) starts after that time, so a client reconnects with the `at` of the last line it showed; nodes apply it with whole-second precision, so the rest of that second comes again and the client drops lines it already has; a malformed `since` is 422 |
| GET | `/orgs/{org}/services/{service}/metrics?environment=&since=` | `since` defaults to 1 h ago and accepts up to `1095` days (3 years); for windows within 7 days returns `{resolution_seconds: 60, tier: "hot", items: [{instance_id, points: [{at, cpu_milli, memory_mb, net_rx_bytes, net_tx_bytes}]}], replicas, scale_events}`; for windows beyond 7 days returns `{resolution_seconds (3600\|86400), tier ("hot"\|"warm"), replicas, scale_events: [], items: [{instance_id: "service", points: [...]}], series: [{at, cpu_milli_avg, cpu_milli_max, memory_mb_avg, memory_mb_max, net_rx_bytes, net_tx_bytes, replicas_avg, replicas_max, sample_count}]}` (with `items: []` when `series` is empty) |
| GET | `/orgs/{org}/services/{service}/http-metrics?environment=&since=` | `{points: [{at, requests, qps, peak_qps?, statuses}], last_sample, stale, resolution_seconds, tier ("hot"\|"warm")}`; environment defaults to production; `since` defaults to 1 h and accepts up to `1095` days (3 years, routing >7 d to `1h` hot / `1d` warm shards); invalid time is 422, another org/project's service/environment is 404 |
| GET | `/orgs/{org}/services/{service}/edge-traffic?environment=&range=today&tz_offset=0` | viewer; `{range, bucket_seconds, from, to, ingress_nodes, summary, series, top_pages, top_pages_other, broken_links, broken_links_other, top_referrers, top_referrers_other, status_codes, status_codes_other, top_assets, top_assets_other_requests, top_assets_other_bytes, top_probes, top_probes_other, redirects}`; `summary.errors`, `summary.error_rate`, and `series[].errors` count `5xx` responses only (`status_4xx` is reported separately); `summary` also includes `api_requests`, `bot_requests`, `monitor_requests`, `prefetch_requests`, `asset_requests`, `asset_bytes`, `probe_requests`, `pages` (`GET 2xx` page views only), and `visitors` (multi-UTC-day windows sum daily UTC HLL estimates, so returning visitors across UTC days count once per day); `range` is `today`, `24h`, `7d`, `30d`, `90d`, `180d`, `1y`, or `3y` (plus optional RFC 3339 `from`/`to` up to `1095d`, routing >hot windows to daily warm shards, `Cache-Control: no-store`; traffic is stored by the hour, so `from` is moved back to the start of its hour and `to` forward to the end of its hour, and the response's `from`, `to` and `bucket_seconds` say what was answered: a window narrower than an hour cannot be asked for here, `http-metrics` has finer buckets); `tz_offset` is minutes east of UTC (`+480` for UTC+8, opposite of JS `Date.getTimezoneOffset()`); invalid `range` or `tz_offset` (outside `[-720, 840]`) is 422 |
| GET | `/orgs/{org}/services/{service}/redirects` | viewer; `{redirects: [{id, org_id, service_id, source_path, target_url, status_code, created_by, created_at, updated_at}]}` ordered by `source_path` |
| POST | `/orgs/{org}/services/{service}/redirects` | engineer/owner; `{source_path, target_url, status_code?}` (301/302/307/308, default 301); creates or updates an exact-path edge redirect rule evaluated on `GET`/`HEAD` requests (max 200 per service, rejects `/_berth/` prefix, protocol-relative targets, self-loops, multi-hop cycles, and chains exceeding 10 hops with 422); incoming query strings pass through when the target has none (stripping `_berth_share` and `_berth_sandbox_token`); refreshes ingress routes and records `service.redirect.upsert` |
| DELETE | `/orgs/{org}/services/{service}/redirects/{redirect}` | engineer/owner; removes a service redirect rule, refreshes ingress routes and records `service.redirect.delete`; returns 204 (404 for unknown/foreign IDs) |
| GET | `/orgs/{org}/services/{service}/logs/retention?environment=` | viewer; `{enabled, days, service_max_bytes, org_max_bytes}`: the stored runtime log history policy (see "Runtime log search") |
| GET | `/orgs/{org}/services/{service}/logs/search?environment=&source=&from=&to=&q=&regex=&stream=&instance=&node=&limit=&cursor=` | viewer; stored runtime (or build) log lines, newest first; see "Runtime log search" |
| GET | `/orgs/{org}/services/{service}/logs/context?environment=&id=&before=25&after=25` | viewer; `{items, anchor}`: the stored lines of the same instance around line `id`, oldest first |

Metric points are 1-minute buckets, oldest first. `cpu_milli` and `memory_mb` are the bucket's
averages. `net_rx_bytes` / `net_tx_bytes` are **per-point deltas**: bytes received / sent since
the instance's previous point (normally the minute before; longer across gaps). The panel
stores Docker's cumulative counters and the API converts; a point with no earlier point, or
after a counter reset (container restart), counts the whole counter. Rate = delta ÷ seconds
since the previous point (60 for the first).

HTTP metrics count completed requests observed at domain ingress routers, including WAF,
request-rule, preview wake and not-ready responses. They exclude direct internal traffic,
unmatched entrypoint requests and WebSocket messages after the handshake. `statuses` maps
exact HTTP status codes (100–599) to observed request counts. `qps` sums each reporting
node/router's counter delta divided by its observed seconds; it is not an average across
replicas. Points survive deployment changes and are scoped to the service and environment.

The agent scrapes every 10 seconds by default. Only successful complete scrapes contribute;
first samples, detected counter/process resets and gaps over 30 seconds establish a new baseline. Their
unobserved requests are not reconstructed. A valid unchanged counter produces a zero; an
old agent, missing endpoint or a route with no counters yet produces no points. Minute
buckets are flushed after a 20-second boundary grace period. An interval belongs to the
minute in which the panel receives it (an exact minute boundary belongs to the previous minute).
Counter rates use agent scrape intervals; bucket placement uses the panel clock so node clock
skew cannot reopen a flushed minute. `last_sample` is the panel receipt time of the newest
included scrape; `stale` is true if none exists or it is over
two minutes old. This does not certify that every ingress node reported: totals are observed
traffic and can be partial during node outages. No per-request payloads, URLs, IPs or logs
are stored by this feature.

Hot 1-minute samples retain seven days in `hot.db`, with 1-hour rollups (up to 90 days) and
daily warm yearly shards (up to 1095 days / 3 years) configured via `/platform/telemetry`.
Responses use 60-second buckets for up to 6 hours, 300 seconds up to 24 hours, 900 seconds up to
7 days, 3600 seconds up to the `metrics_1h_days` window, and 86400 seconds beyond that. Coarser
buckets sum counts and average their observed minute QPS values (plus `peak_qps` on rollup tiers),
excluding missing minutes. Empty `points` means unavailable/no samples, not zero traffic. The
service Monitoring tab refreshes HTTP data every 30 seconds and uses the same environment and
1h–3y range controls as resource metrics. The HTTP section is shown and queried only for
non-database services with a public HTTP domain in the selected environment (including storage
HTTP endpoints). Internal services and databases, even with external TCP access enabled, keep
resource monitoring without the QPS/status section.

### Runtime log search

The panel keeps a searchable history of every live instance's output (ARCHITECTURE §7
"Runtime log history"): the lines the agent already redacted, never the originals. History is
on by default for 7 days, at most 64 MB per service and 512 MB per organization (operator
flags `--runtime-log-days`, `--runtime-log-service-mb`, `--runtime-log-org-mb`; 0 days turns
history off, and then `logs/search` and `logs/context` answer 503 `unavailable` while the live
tail keeps working). `logs/retention` reports the policy.

`logs/search` parameters, all optional:

| Param | Meaning |
|---|---|
| `environment` | default production, as the live tail |
| `source` | `runtime` (default) or `build` |
| `from`, `to` | RFC 3339 (nanoseconds allowed); `from` inclusive, `to` exclusive, on the line's own time. Default: the last hour. `from` must be before `to` (422 `from`); a `from` before the retention window is moved to it |
| `q` | at most 256 bytes; a case-insensitive (Unicode) substring |
| `regex` | `1`: `q` is a case-insensitive RE2 regular expression (linear time; an invalid one is 422 `q`) |
| `stream` | `stdout` or `stderr` (else 422) |
| `instance`, `node` | only lines of that instance or node |
| `limit` | 1–500, default 100 |
| `cursor` | the previous page's `next` (a malformed one is 422 `cursor`) |

A runtime page is `{items, next, scanned, partial, retention_days}` with items
`{id, at, service_id, environment_id, deployment_id, instance_id, node_id, stderr, stream, line, system, matches}`,
newest first (ties by `id`). `matches` lists `[start, end)` offsets in UTF-16 code units (the
browser's string indexes) of up to 32 matches of `q` in `line`; it is omitted without `q`.
`next` is non-empty while older results may exist. One request examines at most 20,000 stored
lines, 32 MB of line text or 2 seconds; when it stops there before filling the page it answers
`partial: true` and a `next` that continues the scan right after the last examined line, so
"no more results" is only `next == ""`. Search and context together are limited per user to
2 requests at a time and 60 a minute (429 `rate_limited` with `Retry-After`).

Lines are stored cut at 16 KiB on a character boundary; bytes that are not UTF-8 become U+FFFD.
A service that writes more than the collection rate limit (256 KB/s per service and
environment by default, `--runtime-log-rate-kb`), or a panel receiving more than its overall
budget (4 MB/s by default, `--runtime-log-global-kb`) or more than its write queue holds,
loses the excess from history and drains; a stderr line `[berth] N log lines were dropped: ...`
marks the gap, at the time of the last lost line. Such panel-written lines have
`system: true` and no `deployment_id`, `instance_id` or `node_id`; container output is always
`system: false`, whatever its text. Collection starts at most one minute back for an instance
the panel has no checkpoint for (a new instance, or the first start after an upgrade), never
a container's whole earlier output.

`source=build` searches the stored deployment logs (Deployments, last 1 MB each, subject to
deployment log retention). This works even when runtime history is disabled. The range selects
deployments by creation time and each item is `{deployment_id, line_no, at, line, matches}`
with the deployment's creation time as `at`; `instance`, `node` and `stream` do not apply. One
request reads at most 20 deployment logs (`partial` and `next` continue).

`logs/context` takes the `id` of a runtime hit and returns up to `before` (0–200, default 25)
older and `after` newer lines of the same instance (for a `system` line, of the service and
environment), plus the hit, oldest first, as `{items, anchor}`; items are shaped as search
hits. An id of another service, environment or organization, or an expired line, is 404.
After a service or environment is deleted its stored lines are removed by the next retention
sweep (within a minute), not inside the delete request.

### Log drains

Organization log drains export runtime logs, and optionally deployment (build) logs, to an
OpenTelemetry endpoint over OTLP/HTTP (binary protobuf, gzip) or OTLP/gRPC. Setup examples:
[LOG-DRAINS](LOG-DRAINS.md).

| Method | Path | Role | Notes |
|---|---|---|---|
| GET | `/orgs/{org}/log-drains` | member | `{items, next}` of drains (members see `endpoint` without its query) |
| POST | `/orgs/{org}/log-drains` | owner | body below; 201 drain; audited `log_drain.create` |
| GET | `/orgs/{org}/log-drains/{drain}` | member | drain (members see `endpoint` without its query) |
| PUT | `/orgs/{org}/log-drains/{drain}` | owner | body below, replaces the configuration; audited `log_drain.update` |
| DELETE | `/orgs/{org}/log-drains/{drain}` | owner | 204; audited `log_drain.delete` |
| POST | `/orgs/{org}/log-drains/{drain}/test` | owner | sends one test record now, without retries: `{ok, error_class?, status_code?}`; at most 10 a minute per drain and per user (429 `rate_limited`) |

Body: `{name, protocol, endpoint, headers: [{name, value}], project_ids, include_build_logs, enabled}`.
`protocol` is `http` (default) or `grpc`. `endpoint` must be `https://`, without credentials or
a fragment; an OTLP/HTTP URL without a path gets `/v1/logs`, and an OTLP/gRPC endpoint is
`https://host:port` without a path. The host must resolve only to public addresses: loopback,
RFC 1918, CGNAT and the node mesh (100.64.0.0/10), link-local and cloud metadata, ULA,
multicast, reserved and NAT64 ranges and the panel host's own addresses are refused with 422
`endpoint` when saving, and again on every connection after DNS resolution (a name that later
rebinds to such an address fails with `blocked`). No environment proxy is used and redirects
are not followed. `headers` (at most 16) carry credentials: names are HTTP tokens, unique
case-insensitively, and may not be one the exporter sets (`Host`, `Content-Type`,
`Content-Encoding`, `Content-Length`, `Connection`, `User-Agent`, `Cookie`, `grpc-*`,
`proxy-*`, ...); values are 1–4096 characters without line breaks. Values are sealed with the
organization key and never returned: responses carry `headers: [{name, last4}]` (`last4` as
for variables). On update a header without `value` keeps its saved value, and a header left out
is removed; if the endpoint's host, port or protocol changes, kept headers must be sent again
(422 `headers[i].value`), so saved credentials never go to a host they were not entered for.
Put credentials in headers, not in the endpoint's query: owners see the full endpoint, but
members (and the audit log) see it without its query. `project_ids` empty means every project;
another organization's project is 422 `project_ids`. `enabled` defaults to true. An
organization has at most 10 drains (422 `name`); names are unique (409). A create or update is
saved before the exporter picks it up; if the new configuration cannot be started (for example
its headers cannot be opened) the request answers 500, the drain does not export, and it never
keeps exporting with its previous configuration. A deleted drain stops exporting at once.

A drain is `{id, name, protocol, endpoint, headers, project_ids, include_build_logs, enabled,
created_by, created_at, updated_at, status}` with `status` `{last_success_at, last_error_at,
last_error_class, sent, dropped, failed, queued}`. Counters count log records since the panel
started: `sent` accepted, `failed` refused, given up after retries or not encodable,
`dropped` discarded because the drain's queue (10,000 records or 16 MB) or the exporter's
shared intake (32 MB) was full or its configuration changed, `queued` waiting now. The times and `last_error_class` survive restarts; the class is kept after later
successes, so a drain is healthy when `last_success_at` is newer than `last_error_at`. Error
classes: `blocked`, `dns`, `tls`, `timeout`, `network`, `auth` (401/403, Unauthenticated,
PermissionDenied), `rate_limited` (429, ResourceExhausted), `unavailable` (502/503/504,
Unavailable), `rejected` (other 4xx and gRPC codes), `server_error` (other 5xx) and `partial`
(accepted with some records rejected). Retryable failures (429, 502, 503, 504 and the matching
gRPC codes, network errors) are retried up to 6 times per batch with exponential backoff from
0.5 s to 30 s and full jitter, honoring `Retry-After` up to 60 s.

Each record has `time_unix_nano` = the line's own time, `observed_time_unix_nano` = panel
receipt, the redacted line as a string body (invalid UTF-8 replaced with U+FFFD, so one bad
line never fails a batch), attributes `berth.log.source` (`runtime`, `build`, or `berth` for
the panel's dropped-lines notices) and, for runtime lines, `log.iostream` (`stdout`/`stderr`). Severity comes from a JSON
`level`/`severity` field (pino numbers too), a logfmt `level=`, or a level word near the start
of the line, else INFO for stdout and ERROR for stderr. Resource attributes: `service.name`,
`service.instance.id`, `berth.org`, `berth.project`, `berth.project.name`,
`berth.environment`, `berth.environment.name`, `berth.service`, `berth.deployment`,
`berth.instance`, `berth.node` (build records have no instance or node).

## Read URLs

A link of a PostgreSQL, MySQL or Redis/Valkey database sets a second variable next to the URL:
`POSTGRES_READ_URL`, `MYSQL_READ_URL`, `REDIS_READ_URL` (listed in `link_variables`, removed with
the link like `<KIND>_URL`, hidden by default like every variable: metadata and `last4` only). It connects to the same host. PostgreSQL uses the database
`<db>_ro` (`/app_ro`), MySQL the user `<user>_ro` (`app_ro`, same password), Redis/Valkey port
`6381`. Behind it, a replica **near the proxy** (same node, else same region, else any) serves the
connection; a replica that lags more than `--db-read-max-lag` (default 30 s), does not replicate or
does not answer leaves, and with none left the primary serves it. A single-copy database sets
the variable too, pointing at its primary, so the application needs no change when replicas are
added. MongoDB and libSQL have no read URL (MongoDB: `readPreference=nearest`; D2 routes a
node's requests to its nearest member by itself).

**Read-your-writes is not guaranteed** on a read URL: replication is asynchronous, so a read
right after a write through the primary URL may not see it (normally a lag of tens to hundreds of
milliseconds, more in write bursts, never more than the threshold while replicas serve). Use the
primary URL for anything that must reflect a write just made. Writes through a read URL are
rejected by a replica, but not while the entry serves from the primary (PostgreSQL), and MySQL's
read user has `SELECT` only. Redis `REDIS_READ_URL` is served by the agent forwarder on the
application's node or, for a database that keeps HAProxy (a node with `--forwarder off`), by the
HAProxy proxies' read port, which has no lag threshold: replicas whose link to the primary is up,
else the primary. Databases created before the variable existed get it
at their next link refresh; it reaches the proxies at the database's next deployment (ARCHITECTURE
§16b "Read entries" has the one-time reconnect that deployment causes).

## Replicated database members

`GET /orgs/{org}/services/{service}/members?environment=` returns
`{items: [{ordinal, role, node_id, node_name, node_online, instance_id?, live}], lag_unit}`.
The environment defaults to production. Stored roles are `primary`, `replica`, or `syncing`.
`live` is null when the member cannot be queried; otherwise it contains
`{role, ready, lag}` from the database. Lag units are `bytes` for Postgres, `seconds` for
MySQL and MongoDB, and an empty string for Redis and D2.
Proxies are excluded. Non-clustered services, including a D2 database with one instance,
return 422; another organization's service or environment returns 404.

### Forced promotion (PostgreSQL and MySQL)

PostgreSQL and MySQL primaries never fail over by themselves: with no witness the panel cannot
tell a lost node from a cut link. When the recorded primary's node is lost for good, an owner
promotes a replica. Redis, Valkey and libSQL promote automatically and MongoDB elects; the two
routes below answer 422 `invalid` for them and for a database that is not replicated.

`GET /orgs/{org}/services/{service}/database/promotion?environment=` (any member) changes nothing
and returns the panel's measurement:
`{kind, unit, primary, primary_node, primary_node_name, offline_since?, grace_seconds, eligible,
blockers: [string], members: [{ordinal, role, node_id, node_name, reachable, reported_role?,
streaming, position?, behind, promotable, confirm?, promotion_pending?, note?}]}`.
`unit` is `bytes` of WAL (PostgreSQL) or `transactions` (MySQL GTIDs). `behind` is how much a
reachable replica lacks of what another reachable replica holds, and `confirm` is the exact
phrase that promotes that member (`promote <slug> member <n>`, or `... and lose <behind> <unit>`
when `behind` is above zero). `blockers` are the reasons a promotion is refused now; `eligible`
is true when there are none and a replica can be promoted. The route asks every member that can
answer, so it takes a few seconds with an unresponsive container.

`POST /orgs/{org}/services/{service}/database/promote?environment=` (owner)
`{member, confirm, accept_data_loss}` → 200
`{member, from, loss, unit, reseed: [ordinal], warnings: [string]}`. Refused (409 `conflict`,
nothing changed, the message lists every reason) unless all of these hold:

- the recorded primary's node is offline, no agent is connected for it, and it has been out of
  contact for longer than `--offline-grace` (2 minutes when the node failover is off);
- every other member whose node is connected answers, none reports itself as a primary
  (a promotion Berth never recorded; settle that first) and none still streams from the primary
  (it is alive and only the panel lost it; a PostgreSQL replica that cascades from another
  replica does not count, and its member shows the `note` "streams from …, another replica");
- no deployment or recovery holds the database's slot, and no earlier promotion is unresolved
  for a different member.

`member` must be a replica that answered (not the recorded primary, not one waiting to be copied
again), else 409. A member that lacks writes another reachable replica holds needs
`accept_data_loss: true` (without it: 409 naming the loss); `confirm` must equal the phrase the
assessment names for that member (wrong or missing: 422 `invalid` on `confirm`, the message
carries the phrase). A missing `member` is 422; another organization's service or environment is
404. Audited `database.promote` with `{environment_id, member, from, loss, unit, reseed,
warnings, accept_data_loss}`; an attempt that failed after it began (a state the response says:
"nothing changed", or "unresolved, retry it to settle it") is audited `database.promote_failed`.
A refusal is not audited. Both routes are browser-session only: no OAuth bearer token, so no CLI
or MCP client, reaches them. `warnings` lists steps that did not complete but leave the promotion
standing (a replica or proxy that could not be repointed); they carry no agent output. The old
primary, and every member that held other writes or could not be asked, becomes `syncing` and is
copied again; see ARCHITECTURE §16b "Forced promotion".

Service responses (list, get, create, PATCH) carry `d2: true` for the project's D2 database.
Its `replicas` (1–5) is set through the ordinary service PATCH; with two or more it runs one
primary and replicas with rolling updates. Once it has replicas, `replicas: 1` returns 422.
Workers have no volume and take any `replicas` and `strategy`. A Worker created before that
still carries its `/data` volume runs `replicas: 1` with `recreate` (other values 422) until it
drops the volume once with `{stateful: false, volumes: []}`; any other storage change on a
Worker returns 422.

Instance responses include `member` and `role` for clustered databases. Proxy instances
have role `proxy` and omit `member`. Workbench commands run on the primary; backups prefer
a running replica and fall back to the primary. See ARCHITECTURE §16b for deployment limits.

## Service analytics (Evumi)

A service's production environment can be bound to a site on an Evumi analytics instance. Analytics
is the project capability `analytics` (see "Project capabilities and KV"): only services a member
adds to it are tracked, and only public web services can be added (not a database, worker or
platform service, port 0 or a private service). Every `/services/{service}/analytics/...` route,
and the OAuth callback, answers 404 `not_found` for a service that is not tracked, whose project
has the capability off, or that is not a public web service. A tracked service works only through
its own connection (the one its own authorization created or the one bound to it); another
service's connection is never used, and the only site offered is the one for the service's own
domain. Nothing is discovered in the background. Browser flow routes are session-only; the report and state routes also accept bearer tokens with the
scopes in `bearerScopes`.

| Method | Route | Role | Notes |
|---|---|---|---|
| GET | `/orgs/{org}/analytics/providers` | member | `{items, next}`; no client credentials |
| DELETE | `/orgs/{org}/analytics/providers/{provider}` | owner | 204 |
| GET | `/orgs/{org}/analytics/connections` | member | `{items, next}`; includes `provider_name`, `site_count` |
| DELETE | `/orgs/{org}/analytics/connections/{connection}` | owner | `{revoked}`; bindings using it are unlinked |
| GET | `/orgs/{org}/projects/{project}/analytics/services` | viewer | `{items}` of tracked services: `{service_id, service_name, data_domain, site_id, site_domain, connection_status, data_status}`; `connection_status` is "" before authorization; `data_status` is Evumi's answer for the bound site: `receiving` (a visit in the last 7 days), `stale` (older visits only), `empty`, or "" when unknown; cached 10 minutes. Empty while the capability is off |
| GET | `/orgs/{org}/projects/{project}/analytics/candidates` | viewer | `{items}` of `{service_id, service_name}`: the project's public web services not tracked yet. Empty while the capability is off |
| POST | `/orgs/{org}/projects/{project}/analytics/services` | member | Body `{service_id}`; tracks the service's production environment with no connection and collection `off`. 204; idempotent. A service of another project, or one that cannot be tracked, or the capability off: 404. Audited `analytics.track` |
| DELETE | `/orgs/{org}/projects/{project}/analytics/services/{service}` | member | Turns Edge injection off (as `collection {enabled:false}`), then removes the binding. 204. Audited `analytics.untrack` |
| GET | `/orgs/{org}/services/{service}/analytics/` | viewer | Host state (`status`, `dataDomain`, `availableDomains`, `providers`, `sites`, `binding`, ...) |
| GET | `/orgs/{org}/services/{service}/analytics/site` | viewer | Evumi's site answer, passed through |
| POST | `/orgs/{org}/services/{service}/analytics/connect` | member | Body `{providerId, url, scopes, returnTo, timezone?, dataDomain?}`; returns `{authorizeUrl}` |
| POST | `/orgs/{org}/services/{service}/analytics/bind` | member | Body `{siteId}`; the site must match one of the service's eligible production domains on the service's own connection; returns host state |
| DELETE | `/orgs/{org}/services/{service}/analytics/` | member | Unbinds the site and connection; the service stays tracked; returns host state |
| POST | `/orgs/{org}/services/{service}/analytics/collection` | member | Body `{enabled, timezone?}`; production only; returns host state with `collection` |
| POST | `/orgs/{org}/services/{service}/analytics/reports/{card}` | viewer | Card is one or two segments (`overview`, `breakdown/browser`); body up to 32 KiB; Evumi's response passed through |
| GET | `/analytics/oauth/callback` | public | Browser redirect (303) back to the panel; unknown state goes to `/` |
| POST | `/integrations/evumi/enroll` | config token | Evumi instance enrollment; see below |
| GET | `/integrations/jwks.json` | public | Public signing keys only; `Cache-Control: public, max-age=300` |

Eligible production data domains are the service's issued custom domains (creation order), else
its generated platform name, listed in `availableDomains`. `connect` accepts an optional
`dataDomain` chosen from that allowlist (422 if it is not an eligible production domain of
this service); omitting it keeps the currently bound domain if still active, else defaults to the
first entry. `returnTo` must point at the service's analytics page under
`/o/{org}/services/{service}/analytics`, otherwise 422. `timezone` is an IANA zone name (the web
client sends the browser's); it is used only when Berth creates the Evumi site, which Evumi would
otherwise report in UTC. An invalid name is 422.

Binding never starts collection. `collection.mode` stays `off` until a member turns Edge injection on
with `POST .../collection {enabled:true}` or adds the tracker to the site itself. A bound site that
Evumi reports as receiving data counts as already collecting: enabling injection then sets the mode
to `self` (`analytics_already_collecting`) and never adds a second tracker. The former
`POST .../discover` route and the `discovery` field of host state are gone.
External providers register with `client_secret_basic`; every discovered endpoint must be on the
provider's `app_url` origin.

Service analytics errors:

| Code | HTTP | Meaning |
|---|---|---|
| `analytics_not_bound` | 409 | The service has no bound site |
| `analytics_reauth_required` | 409 | The connection needs a fresh Evumi authorization |
| `analytics_provider_unavailable` | 503 | The Evumi instance cannot be reached |
| `analytics_unsupported_version` | 422 | The Evumi instance speaks an unsupported contract |
| `analytics_already_collecting` | 409 | The website already loads an Evumi tracker; collection mode is set to `self` |
| `analytics_scope_required` | 409 | Collection needs `sites:write`; `required_scope` names it |
| `analytics_site_conflict` | 409 | Evumi already has a different site for this domain |
| `analytics_site_domain` | 409 | The chosen site is not the site for the service's production domain; also returned by `reports/*` and `site` once the domain no longer matches the bound site (state then shows `needs_site`) |
| `analytics_provider_conflict` | 409 | Connect by URL found an existing provider with the same `instance_id` that is managed or at another address; it is never rewritten |
| `rate_limited` | 429 | Per-user report rate limit, or one discovery per service per minute |

Enrollment is called by an Evumi instance, not a browser. `POST /api/v1/integrations/evumi/enroll` takes
`Authorization: Bearer bcfg_...` (a production config token; no session or CSRF) and a body
`{contract, instance_id, app_url, instance_key}`, where `instance_key` is the instance's public
P-256 JWK. The panel reads `/.well-known/evumi` through its own ingress and verifies an ES256
enrollment proof signed by that key. Attempts are limited to 10 per token per minute.

On success it returns 200 with `{contract, provider_id, client{client_id, client_name,
redirect_uris, token_endpoint_auth_method, jwks_uri, scopes}, host{kind, panel_url,
account{id, name}}, refresh_after}`. Enrollment errors:

| Code | HTTP | Meaning |
|---|---|---|
| `unauthorized` | 401 | Missing or unknown config token |
| `not_production` | 403 | The token's environment is not production |
| `not_integration` | 403 | The project has no Evumi integration service |
| `instance_unverified` | 409 | The app URL is not a domain of the service, or discovery or the proof does not match |
| `instance_conflict` | 409 | Another live instance of the organization holds the service |
| `deregistered` | 410 | The provider was removed from Berth |
| `analytics_provider_unavailable` | 503 | Evumi's metadata could not be read, or no ingress node is connected |
| `rate_limited` | 429 | Too many attempts for this token |

## Response headers and error codes

ARCHITECTURE §6 has the rules. API clients can rely on these:

- Every response from the ingress has `Server: Berth`. Generated and preview domains also get
  `X-Robots-Tag: noindex`.
- `X-Berth-Id` (`<nodeTag>::<deploymentId>[::<requestId>]`) names the node and deployment that
  answered. Quote it when reporting a problem; the request id matches the id on an error page.
  `nodeTag` is the first 8 hex characters of SHA-256 of the ingress node's id (`printf %s
  <node id> | sha256sum | cut -c1-8`); the request id is present when the edge answered.
- `Server-Timing` on responses the edge answers: `berth-ingress;desc="<nodeTag>"` always, and on
  responses fetched from the app `berth-upstream;desc="<nodeTag of the instance's node>";dur=<ms>`
  (time from the first attempt to the instance's response headers, including the mesh hop when
  the instance runs on another node). The app's own `Server-Timing` values are kept; cache hits
  carry only `berth-ingress`.
- `X-Berth-Error` names a platform error: `NOT_FOUND` (404), `DEPLOYMENT_NOT_READY` (503),
  `SERVICE_PAUSED` (503, the service was paused by a member), `PREVIEW_SLEEPING` (503), `PREVIEW_PROTECTED` (401), `EDGE_UNAVAILABLE` (503),
  `UPSTREAM_ERROR` (502), `UPSTREAM_TIMEOUT` (504), `WAF_BLOCKED` (403), `WAF_RATE_LIMITED` (429, with
  `Retry-After`: a WAF rate rule), `WAF_UNAVAILABLE` (503),
  `REQUEST_RULES_UNAVAILABLE` (503). An application's own response never carries it.
- Error pages are HTML by default. With `Accept: application/json` the body is
  `{"error":{"code","message","id"}}`.

## Terminal

An interactive shell in a running instance's container (ARCHITECTURE §13).

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/services/{service}/instances?environment=` | running instances (`starting`, `healthy`, `draining`) of the service in the environment (default production), newest first: `{id, deployment_id, node_id, node_name, node_online, state, routed?, health_reason?, created_at, member?, role?}`; `routed` (a boolean, present only for instances with a backend address; absent for background services) is `true` when the instance has routing weight and `false` when it is withdrawn from traffic, whatever its `state`: a `healthy` instance whose container exited after a node reboot, or was stopped outside Berth, shows `routed: false`. `health_reason` (a short English text) is present while a `healthy` instance is failing: its runtime probe failed and its traffic was withdrawn (or it is kept only as the last replica), its container is not running, its automatic restarts are spent, or it was stopped outside Berth. Clients show such an instance as unhealthy; the field is cleared when the runtime probe passes again. The same field is on the instances of `GET /deployments/{id}` |
| GET (WebSocket) | `/orgs/{org}/instances/{instance}/terminal?csrf=&cols=80&rows=24&shell=` | see below |

**Permission.** Owners; members only when the org's `terminal_for_members` is true (default
false, owners change it with `PATCH /orgs/{org}`); viewers never.

**Handshake.** Answered with a plain HTTP error, and the socket never opens, when: there is no
session (401), the caller is not a member of the org (404), the instance is not one of the org's
(404, also for another org's id), the `Origin` header is missing or is neither the panel origin
(`--panel-url`) nor the request's own host (`https://` only on a TLS panel) (403), or the
`csrf` query parameter is missing or differs from the `berth_csrf` cookie (403; browsers cannot
set headers on a WebSocket, so the double-submit token travels in the query). A request that is
not a WebSocket upgrade gets the HTTP error of the first failing check, else 400.

Query: `cols` 1–500 and `rows` 1–200 (defaults 80×24), `shell` `sh` | `bash` | `ash` (absolute
`/bin/<name>`) or absent: the first of `/bin/sh`, `/bin/bash`, `/bin/ash`, `busybox sh` that
exists in the image. Nothing else from the request reaches the command line.

**After the upgrade** every failure is one text frame and a close (1008):
`{"type":"error","code":"<code>","message":"<English, safe to show>"}`. Codes: `forbidden`
(role or org setting), `not_found` (the instance or its container is not running), `invalid`
(bad `cols`/`rows`/`shell`), `node_offline` (the node is offline or disconnected, also during a
session), `session_limit` (3 per user and 10 per org on the panel, 16 per node on the agent),
`node_session_limit` (the panel already relays 16 terminals to the instance's node),
`node_share_limit` (the org already has 8 terminals, half of the node's slots, on that node),
`unavailable` (a panel without the agent server), `no_shell`, `idle_timeout` (15 minutes without
input), `max_duration` (1 hour), input frames over 64 KiB (the socket is closed with 1009,
message too big; split pastes into smaller frames), `output_overflow` (the browser fell 256 messages
behind), `input_overflow` (the process does not read its input), `node_busy` (the node's stream
did not take terminal input for 5 s), `revoked` (see below), `internal`.

**Revocation.** An open terminal re-checks its access every 30 s, and at once when a member is
removed or has their role changed, when `terminal_for_members` changes, and on logout: the
login session must still be valid, the caller still a member whose role may open terminals
(owner, or member while `terminal_for_members` is on), and the instance still running in the
same container. A failed check ends the socket with
`{"type":"error","code":"revoked","message":"..."}` and close 1008 (`not_found` instead when the
instance stopped), and hangs the process up. An expired session is noticed at the next 30 s check.

**Framing.**

- Binary frames are terminal bytes in both directions: keystrokes (UTF-8) from the browser, PTY
  output from the container (passed through the agent's redactor, best effort; see §13 of the
  architecture: a shell can still print environment values in other forms).
- Server → client text: `{"type":"ready","shell":"/bin/sh"}` once the process runs, and when it
  ends `{"type":"exit","code":N}` followed by a normal close (1000). `code` is -1 when unknown.
- Client → server text: `{"type":"resize","cols":N,"rows":N}` (clamped to the limits above);
  other text frames are ignored.
- The client ends a session by closing the socket; the process is hung up (SIGHUP, then SIGKILL
  2 s later). The panel pings every 30 s.
- Input is paced at 256 KiB/s per session after a 64 KiB burst: the panel stops reading the
  socket while it waits, so a large paste arrives intact, only slower.

**Audit.** `terminal.open` and `terminal.close` (target `instance:<id>`, meta `instance`,
`service`, `environment`, `shell`, and on close `duration_seconds`, `exit_code`, `reason`:
`exit`, `closed`, `revoked` or an error code). Typed input and output are never logged or audited.

### Instance diagnostics

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/instances/{instance}/diagnostics` | what the container engine reports about a running instance, for images without a shell (where the terminal answers `no_shell`) and for any other. Nothing runs in the container. Same roles as the terminal (owners; members while `terminal_for_members`; QA not in production; viewers never) and, for a CLI grant, the `terminal` scope; 403 for database proxy instances. `Cache-Control: no-store`; 20 requests a minute per user (429 `rate_limited`); audited as `instance.diagnostics` (target `instance:<id>`, no meta: never what it showed) |

Answer: `{collected_at, state, started_at?, finished_at?, restart_count, exit_code?, exit_message?, oom_killed, engine_error?, image, image_id?, repo_digests?, entrypoint?, command?, runtime?, mounts: [{target, kind, name?, read_only, size_bytes?}], ports: [{container_port, protocol, host_port?}], memory_usage_bytes?, memory_limit_bytes, cpu_milli?, process_titles?, processes?, notes?}`. `state` is the engine's (`running`, `restarting`, `exited`, ...). `exit_code` and `exit_message` (the wording of the deployment timeline, including "usually out of memory" for 137 under a memory limit) appear once the container has exited at least once; `oom_killed` is the engine's flag, which gVisor does not always set. `entrypoint` and `command` are the argv the container was created with, passed through the redaction of its logs; they are left out (with a note) when the agent cannot load the values to redact. Environment values are never returned. `mounts[].kind` is `volume`, `anonymous_volume`, `tmpfs` or `bind`; there are no host paths, `name` is the volume's name and `size_bytes` its size when the engine has measured it (the engine measures lazily, so the first call may omit it). `memory_limit_bytes` is 0 without a limit; `memory_usage_bytes` excludes reclaimable cache like `docker stats`; `cpu_milli` (1000 per core) is the rate over about one second of the engine's sampling. `processes` are rows of the engine's `top`, redacted, one cell per `process_titles` entry; under gVisor the engine lists the sandbox's processes on the host, which may not include the application's own (a note says so). `notes` says what could not be collected. Errors: 404 an id that is not the org's; 409 the instance is not running or its container is not on the node any more; 503 the node is offline (`node_offline`) or the panel has no agent link; 501 `agent_too_old`: the node's agent predates this command (upgrade it); 502 the agent failed.

## Nodes (platform; P1, visible to owners of the first org = platform admins)

| Method | Path | Body / notes |
|---|---|---|
| GET | `/nodes` | admin: list of nodes. Each carries `connectivity: {window_seconds, drops, away_since?, recent: [{left_at, back_at?, away_seconds, reason, path, clean}]}`: `drops` counts the unclean disconnects of the node's control connection in the last `window_seconds` (86400), `away_since` is set while the node is away, and `recent` lists the disconnects of the last 7 days, newest first, at most 20. `clean` marks an orderly close, which is not counted: the agent closed its side of the stream before it stopped (`reason: "agent closed the stream"`), the panel closed or replaced the stream, the panel is stopping, or the stream ended within a minute of the agent answering an update command that restarts it (older agents do not close their side). Every other end is a drop, including a connection that was reset or lost without a transport error (`Unavailable: connection lost or stream reset`), a send to the agent that timed out, and missed heartbeats; `path` is `mesh` or `public`. History is kept 30 days |
| GET | `/nodes/{node}/metrics?since=` | admin: `{points: [node memory], resolution_seconds, tier}` oldest first; `since` (RFC 3339) defaults to 1 h ago and is clamped to `1095` days (3 years) back, auto-routing across `1m` hot, `1h` hot rollup, and `1d` warm yearly shards (`used_mb_max`, `workloads_mb_max` populated on rollup tiers); 422 `field: since` when it does not parse, 404 for an unknown node |
| GET | `/nodes/resources` | admin: `{at, summary, items, next: ""}` with cluster planning totals and each node's resource detail (below) |
| POST | `/nodes/join-tokens` | admin: `{ingress: bool}` → 201 `{token, command, expires_at}`; the token is shown once. 503 without node enrollment |
| PATCH | `/nodes/{node}` | admin: any of `{region, public_address, worker, builder, cordoned}`. `region`: lowercase label such as `hk` or `us-west` (`""` clears; audited `node.region`), used by geographic routing and service deployment regions; changing it moves nothing, the next placement uses it, but it pushes configuration at once to the node and to the nodes whose configuration depends on it (the Valkey cell a node uses, the nearest read member, where consumers of a queue that routes to consumers are); (at least one, else 422 `field: public_address`). `public_address`: an IP address (no zone, not unspecified) or a DNS name shown as the node's public host for database external access instead of the IP its agent reports; `""` clears it. Stored lowercased; anything else is 422 `field: public_address`; audited as `node.public_address`. `worker`: runs instances. `builder`: preferred for builds; may be set with `worker: false` (a Mac mini or NAS that only builds; without a registry builds still run on workers, since the image stays where it was built). `cordoned`: gets no new work; services whose volumes or external port are on it keep landing there. Fields not sent keep their value; audited as `node.scheduling` with all three. `database_ingress`: authorizes the node to host database external ingress listeners (multi-ingress mode, ARCHITECTURE §14); withdrawing it closes the node's listeners at once; audited `node.database_ingress`. Agents never write these. Returns the node |
| POST | `/nodes/{node}/drain` | admin: cordons the node, then queues a move (a `config` redeploy of the live image when it is in the registry) of every stateless service with an instance there. → `{moved: [item], blocked: [item]}`, item `{org_id, service_id, service_name, environment_id, reason?}`; `reason` of a blocked one is `volumes` (node-local data) or `external_access` (the database's external port is reserved there); they stay until their data is moved. Audited as `node.drain` (meta: counts). 503 without an orchestrator |
| GET | `/nodes/panel-move` | admin → `{move, role, nodes: [{id, name, connected, knows_new_panel, endpoints_supported, epoch_supported}], standby, target_step, target_error, registry, headscale, blockers, warnings}`; `move.headscale` names the Headscale container the move takes along (absent: Headscale is not moved) and `headscale_down` is set while a switch that did not happen left Headscale stopped on the panel's machine and the panel is starting it again; `headscale: {state, error}` is the destination's side of it (`image`, `ready`, `installing`, `running`, `failed`); `target_step` is the destination node's own progress (`config`, `standby`, `waiting`, `restore`, `active`, `failed`), `warnings` what does not move with the panel; `move` is null without one. `role` is `source` on the panel being left and `destination` on the one restored from the move |
| POST | `/nodes/panel-move` | admin: `{node_id}` → 201 `{move}`. Prepares a move of the panel to that node: adds the new panel's gRPC address to the nodes' endpoint lists and its HTTP origin to the relays' backends, takes a preparatory snapshot and has the node's agent set the node up (the move's token goes to the agent over its stream and is in no API answer). 409 with the reason: a move exists, the node is offline, is the panel's own machine, has no mesh address, is another architecture, its agent is too old or could not start, Headscale's image could not be saved, or the mesh's names are passed through the control node's ingress and the node is not an ingress node |
| POST | `/nodes/panel-move/switch` | admin: `{confirm: "exact target node name", force?}` → 202 the move in phase `switching`. Retires this panel: it stops within seconds and only serves its final snapshot afterwards. 409 with the blockers unless `force` |
| POST | `/nodes/panel-move/cancel` | admin → 204; before the switch only (409 after): restores the lists and removes the snapshot |
| POST | `/nodes/panel-move/complete` | admin → 204 on the new panel once it was promoted (409 otherwise) |
| POST | `/nodes/{node}/offline` | admin, session/CSRF or platform-admin token: `{confirm: "exact node name"}` → 200 node with optional `offline_report`. Wrong name → 422 `field: confirm`; move already running, no other eligible worker, or last connected in-service ingress → 409. Once its move is done the node is no longer an ingress target: automatic DNS removes its addresses from the domains it manages (records written by hand must be moved separately), and `/nodes/{node}/online` makes it a target again. Cordons and moves workloads in the background, including supported stateful volumes; errors remain visible in node state/report. Audited `node.offline` |
| POST | `/nodes/{node}/online` | admin: clears offline state and cordon; does not move services back. 409 while a move runs. Audited `node.online` |
| GET / PUT | `/nodes/panel-backends` | admin: `{backends: ["http://100.64.0.9:7000"]}`. Standby panel HTTP origins, at most eight, normalized and deduplicated; no credentials, path, query or fragment. Plain `http` is accepted only toward a literal loopback, private (RFC 1918, fc00::/7), link-local or tailnet (100.64.0.0/10) address; a hostname or public address must be `https` (422 otherwise). Empty clears. Saved list is pushed to ingress nodes and survives a failed push for the next refresh. Audited `node.panel_backends` |
| GET | `/nodes/panel-endpoints` | admin: `{endpoints: ["host:port"], nodes: [{node_id, supported, endpoints, mesh_control_supported, mesh_control}], mesh_control: {configured, address}, retired: ["host:port"]}`: the addresses agents dial before their `--panel` (in order, `--panel` last; agents skip addresses in `retired`, see PUT), and per connected node the list it has (`supported: false`: an agent too old to take one) and the control plane mesh address it has (`mesh_control_supported: false`: an agent that never takes one). `mesh_control` is the control plane's own mesh address agents move their stream to (docs/CONTROL-PLANE-OVER-MESH.md): `configured: false` without a mesh; `configured: true` with `address: ""` means the panel host is not a mesh member, so streams stay public. 503 without node enrollment |
| PUT | `/nodes/panel-endpoints` | admin: `{endpoints: ["host:port"], retired?: ["host:port"]}` (`endpoints`: at most 8, hosts lowercased, repeats dropped; else 422 `field: endpoints`) → same shape as GET. `retired` (at most 16, same format; else 422 `field: retired`) lists addresses of a control plane that is gone for good, such as the old host after a panel move: agents stop dialing them, even when their own `--panel` names one, and keep that across restarts. Absent leaves the stored list unchanged, `[]` clears it; an address in both `endpoints` and `retired` is 422 `field: retired`, and setting `endpoints` without `retired` removes the addresses it names from the stored retired list. With `retired` and no `endpoints` only the retired list changes. An agent never retires the address its own stream runs on and never ends up with nothing to dial. Older agents ignore it. An endpoint of the form `name:443` (a DNS name) is served through the ingress: every ingress node passes TLS for that name through to the panel's gRPC listener, so agents have a path that needs neither the mesh nor the gRPC port (docs/CONTROL-PLANE-OVER-MESH.md); the routes are pushed with the change. Such a name may not be one the panel or the mesh is served on, nor a domain of a service (422 `field: endpoints`), and no tenant domain may take it afterwards. Stored, added to the gRPC listener certificate's SANs and pushed to every connected agent (`SetPanelEndpoints`); agents that connect later get it on Hello. `[]` clears it. Audited as `node.panel_endpoints` |
| DELETE | `/nodes/{node}` | admin: stops the node's containers while it is still connected, marks every instance on it stopped (out of the routes; its external ports and its stateful services' single-copy guard are released), drops its cleanup queue and its external-access pins, revokes its certificate, removes it from Headscale and queues a redeploy of each service that ran there. Data volumes on the machine are left alone; services with volumes start on new, empty ones elsewhere (with a warning) |

Platform admin = owner role in the org created by `/setup`.

Node responses add `offline_state` (`""`, `moving`, `offline`, `failed`), optional
`offline_error` and `offline_at`. The node list includes `offline_report` when a report exists
in this panel process: `{node_id, state, items: [{org_id, service_id, service_name,
environment_id, status: "moving"|"moved"|"failed", reason?, copied_bytes?}]}` (`copied_bytes`:
bytes of the service's volumes copied to the destination so far). Clients poll the list while
moving. The persisted state survives a panel restart, and a take-offline that was `moving`
continues by itself once the node and a destination worker have reconnected (within 5
minutes; else the node becomes `failed` and can be retried): services already moved are not
moved again, an interrupted volume copy starts over, and the report is rebuilt from the
services still on the node, so items finished before the restart are no longer listed. Until
then the node stays `moving` and offline/online requests for it answer 409.

`GET /healthz` is unauthenticated and returns plain text with `Cache-Control: no-store`: 200
while serving, 503 `draining` during graceful shutdown and 503 `standby` on a panel started
with `--standby` (which answers every other request 503 `{"code": "standby"}` and accepts no
agent). It bypasses panel redirects and preview wake pages, and is intended for direct backend
readiness probes.

A node is `{id, name, status, ingress, worker, builder, cordoned, arch, backend_ip, public_ip?, public_address, mesh_relayed, runsc,
version, container_engine, engine_version, tailscale_version, cpu_milli, memory_mb, external_allowlist, external_allowlist_error?, external_ports,
edge_proxy, edge_port?, warnings, last_seen, capacity_reported_at, created_at, memory, usage, control}` (`control`: the live control stream, `null` when the node is not connected: `{path: "mesh" | "public", remote_addr, dial_addr?, switch_error?}`; `path` is derived from the peer address of the live stream (inside the tailnet ranges → `mesh`), `remote_addr` is that address, `dial_addr` the panel address the agent dialed and `switch_error` why its last switch to the mesh address failed, both empty for older agents; docs/CONTROL-PLANE-OVER-MESH.md. `arch`: the agent's `GOARCH`, `""` for older agents; `container_engine`: the engine the agent drives, `"docker"` or `"podman"` (`"docker"` for agents that do not report one), and `engine_version` its version, `""` until the agent reports it; `tailscale_version`: the node's Tailscale client (`"1.104.7"`), from Hello and heartbeats, `""` when it has none, it cannot be read or the agent is too old to report it; `public_ip`: what the agent detected: its `--public-ip`, a
public interface address or the cloud metadata external IP, refreshed by heartbeats;
`public_address`: the admin's override, `""` when unset; `external_*`: whether the agent enforces database external
port allowlists, why not, and how many external ports it publishes; `edge_proxy`: an ingress
node's edge proxy is listening, `edge_port` its loopback port, never a database external port). `warnings` is always an array
(empty when all is well) of human-readable sentences for the operator, refreshed from the
agent's Hello and heartbeats; one per problem, currently: container network isolation not
enforced (the agent is not root, iptables failed, or an older agent; the reason is appended),
database external access allowlists not enforced (only on a node that publishes external
ports; the reason is appended), the edge proxy of an ingress node not running (protected
hostnames answer 503 there; the reason is appended), the forwarder's dataplane process not
answering (connections it carries stay open, route changes wait until it is back; the reason is
appended), mesh traffic relayed through DERP, and gVisor (`runsc`) missing. Clients show them as they are
and must not parse them.

`usage` is the host's CPU and data-disk use from the last heartbeat of the node's live
connection, `null` when it is not connected or the panel has not heard from it for 45 s (measured
on the panel clock, `last_seen`, never the agent's): `{at, cpu_used_milli, disk_total_mb,
disk_free_mb}` (`at`: the panel's time of that report; `cpu_used_milli`: 1000 = one busy CPU over
the heartbeat interval, `0` when the agent cannot read CPU counters; disk in MiB as df counts it,
`disk_total_mb: 0` for an agent too old to report its disk size).
It is not stored: CPU and disk trends are what a client sees while polling the list.

`memory` is the node's newest minute of node memory, `null` when it reported none in the last
5 minutes. Node memory is `{at, detailed, total_mb, used_mb, workloads_mb, buildkit_mb, ingress_mb,
proxies_mb, registry_mb, agent_mb, panel_mb, headscale_mb, other_mb}` (MB, averaged over the minute):
`used_mb` is the host's MemTotal − MemAvailable; `workloads_mb` the service containers;
`buildkit_mb` the buildkitd daemons; `ingress_mb` Traefik; `proxies_mb` the east-west proxies;
`registry_mb` the panel registry; `agent_mb` and `panel_mb` the resident sets of berth-agent and
berth-panel (`panel_mb` only on the node the panel runs on); `headscale_mb` the mesh's Headscale
container, `null` when the node runs none or its agent does not report it (its memory is then part
of `other_mb`); `other_mb` is the rest of `used_mb`
(the OS, dockerd, tailscaled, other processes; never negative). Container values
exclude reclaimable page cache, as `docker stats` does. `detailed: false` means the agent is too
old to report a breakdown: `total_mb` and every part but `panel_mb` are 0 (`headscale_mb` `null`) and `other_mb` is
`used_mb − panel_mb`.

`capacity_reported_at` is the time of the last Hello with reported hardware capacity;
heartbeats advance only `last_seen`. Older rows have an unknown report time until the next
Hello. `/nodes/resources` represents unknown timestamps and unknown CPU/memory as `null`.
It preserves the last hardware report of offline or ineligible nodes while excluding them
from available capacity. Removed nodes are absent.

Resource detail also carries `disk_total_mb` and `disk_free_mb` (MiB, the data disk from the
node's last heartbeat), `null` for an offline node or an agent too old to report them. Disk is not
part of the CPU and memory budget; placement only avoids a node whose free disk is below the
threshold (ARCHITECTURE "Node disk protection").

Resource detail contains `id`, `name`, `status`, `worker`, `ingress`, `schedulable`, `reason`,
`hardware`, `reserved`, `allocatable`, `allocated`, `available`, `last_seen`, and
`capacity_reported_at`. Resource pairs use `cpu_milli` (1000 = one CPU) and `memory_mb`
(MiB). Summary fields include `hardware`, `reserved`, `allocatable`, `allocated`, `available`,
`eligible_nodes`, `unknown_nodes`, and `reserve_percent`. Only online, connected, eligible
workers with reported CPU and memory contribute; removal and mesh-readiness exclusions
match the scheduler. See the quota rules below for the planning reserve and allocations.
`reason` is empty for eligible nodes, otherwise `pending`, `offline`, `not_worker`,
`excluded`, or `unknown_capacity`. Allocation and available values are null if a live
instance's service cannot be resolved, rather than treating its resources as free.

## Updates (platform; self-update of the panel and the agents, ARCHITECTURE §19)

Platform admins only (403 for everyone else). Every write is audited in the platform org.

| Method | Path | Body / notes |
|---|---|---|
| GET | `/updates` | the update status (below) |
| POST | `/updates/check` | checks the public R2 channel now and returns the status. At most one check per 30 s: an earlier call answers the cached status |
| PATCH | `/updates/settings` | `{auto_upgrade?, window_start?, window_end?, prerelease?}` (`window_*` are `HH:MM` in UTC; the window may wrap past midnight; equal start and end = all day) → status. 422 with `field` for a bad time. Audited `update.settings` |
| POST | `/updates/upgrade` | `{version, allow_unsigned?}` → 202 status. `version` must equal the status' `latest` while `available`; else 409 `conflict`. A release without `SHA256SUMS.minisig` needs `allow_unsigned: true` (else 422 `field: allow_unsigned`). 409 while an upgrade or agent rollout runs. Audited `update.started` |
| POST | `/updates/agents` | `{node_ids?}`: rolls the agents to the panel's version (all lagging online nodes when omitted) → 202 status. 409 while one runs, 422 `field: node_ids` for an unknown or offline node or one that cannot update itself. Audited `update.agents_started` |

Status:

```
{
  current: "v0.0.2",            // the running panel
  dev: false,                   // a development build: never offered an update
  latest: "v0.0.3",             // newest published release for the channel ("" = unknown)
  available: true,              // latest > current and its manifest has every required asset
  publishing: false,            // the release manifest is incomplete ("发布中")
  signed: true,                 // the release has SHA256SUMS.minisig
  notes: "markdown text",       // latest channel body from R2, including when already current (untrusted text)
  release_url: "https://github.com/<repo>/releases/tag/v0.0.3",
  published_at: "...",
  checked_at: "...", next_check_at: "...",
  error: "", error_code: "",    // last check: not_found | rate_limited | network | invalid_manifest | ""
  settings: {release_base_url: "https://releases.evumi.dev/berth", auto_upgrade, window_start: "03:00", window_end: "05:00", prerelease},
  restart: "systemd" | "exec",  // how the panel restarts itself after the binary swap
  upgrade: {                    // the current or last upgrade of this process (state "idle" when none)
    state: "idle" | "downloading" | "verifying" | "backing_up" | "installing" | "restarting" | "agents" | "done" | "failed",
    target, error, started_at, finished_at,
    download: {asset, received_bytes, total_bytes, bytes_per_second, attempt, updated_at}, // optional; current asset
    agents: {total, done, failed, node?: "<node being updated>"}
  },
  last_result: {from, to, ok, rolled_back, error, at} | null,  // the last panel swap, kept across restarts
  nodes: [{id, name, ingress, status, version,
           update: "current" | "pending" | "updating" | "failed" | "manual" | "offline",
           error?, manual_command?}]
}
```

`nodes[].update`: `current` runs the panel's version; `pending` lags and can update itself ("待升级");
`updating` is in the running rollout; `failed` failed in the last rollout (`error`); `manual` is
an agent too old to update itself (`manual_command` is the one-line command to run on the node);
`offline` lags and is not connected (updated when it reconnects with `auto_upgrade` on).
`upgrade.download` reports actual bytes written for the current asset, its release metadata size,
average transfer speed (bytes/s), and one-based connection attempt. It is retained on failure;
it resets for each asset and may decrease if the server ignores Range and the transfer restarts.
Transfers have a two-hour budget per asset, reconnect after 90 seconds without data, and make
at most four attempts. Resume applies within the current upgrade attempt, not across panel
restarts or a manually restarted upgrade. Signature and checksum verification still follow.
`settings.release_base_url` identifies the public HTTPS release source. Checks and downloads
never consult GitHub credentials. Release notes and the HTTPS release-page link are optional
R2 channel metadata. They remain available after upgrading to the channel version; missing
fields in older manifests are accepted. Markdown is rendered as escaped text, never HTML.
`/updates/token` and `/updates/github-installations` are
removed (404), and `app_installation_id` is no longer accepted in settings. Migration 0050
clears old stored upgrade credentials. Agents fetch verified binaries from `/downloads/`.

## Mesh (platform admins)

The Headscale the panel talks to: how it does, and, once it is handed over to Berth, its
upgrades, restarts, certificate and API key. Platform admins only (403 for everyone else). No
answer ever carries a key, only its prefix. Every write answers with the status: 202 while an
operation runs, else 200.

| Method | Path | Body / notes |
|---|---|---|
| GET | `/platform/mesh` | → status (below) |
| POST | `/platform/mesh/check` | no body → status. Reads everything again now, including whether Berth can take the Headscale over |
| POST | `/platform/mesh/adopt` | no body → status. Hands the running container over to Berth without touching it; also accepts a container that was changed outside Berth (`drift`). 409 while `adoption.reasons` is not empty |
| POST | `/platform/mesh/release` | no body → status. Hands it back; the container is not touched |
| POST | `/platform/mesh/upgrade` | `{}` → status. Upgrades to `upgrade.target`; a failure is rolled back. 409 while `upgrade.blocked` is not empty |
| POST | `/platform/mesh/rollback` | `{}` → status. Returns to `upgrade.previous`, kept until `upgrade.previous_until` |
| POST | `/platform/mesh/restart` | `{}` → status |
| PUT | `/platform/mesh/certificate` | `{mode: "files" \| "berth"}` → status. `files`: another tool renews the files; `berth`: Berth issues, installs and renews; sending it again makes Berth write the certificate again after `cert_overwritten`. 409 while `cert_berth_blocked` is set |
| POST | `/platform/mesh/api-key/rotate` | `{}` → status. Makes a new key and keeps it in the panel's database; with `api_key.source: "environment"` this is how Berth starts keeping the key |
| POST | `/platform/mesh/setup` | `{domain}` → status. Installs Headscale on the control node; the panel restarts once. 422 `field: domain`, 409 while `setup.blocked` is not empty |
| POST | `/platform/mesh/setup/cancel` | no body → status. Possible until the step `restart` (409 after). `operation.cancelling` is set until what was installed is removed; then `operation` is `null` |

One operation runs at a time (409 `conflict`). A 409 or 422 of these routes also carries
`error.reason`, a `Reason` (below). Poll the status while `operation.state` is
`running`. During a set-up's `restart` step the panel itself is away for some seconds: failed
requests are expected then.

Status (lists may be `null`):

```
{
  mode: "disabled" | "external" | "managed",   // none configured | run by the operator | handed over to Berth
  config_source: "flags" | "database" | "",    // where the Headscale settings come from; flags win
  private_network: false,       // several nodes reach each other without a mesh (--backend-ip)
  login_server: "https://mesh.example.com", container: "berth-headscale",
  health: "ok" | "down" | "unknown", health_since, health_error,
  version: "0.29.9",            // "" = could not be read
  nodes_online: 3, nodes_total: 4,   // meaningless until checked_at is set
  memory_mb: 48 | null, checked_at,
  certificates: [{host, not_after, issuer, error, restart_needed}],   // as served; restart_needed: a newer one is on disk
  cert_mode: "files" | "berth" | "",           // "" unless managed
  cert_berth_blocked: Reason | null,           // why Berth cannot take the certificate over
  api_key: {prefix, expires_at, source: "environment" | "database" | "", rotates, error},
  adoption: {available, reasons: [Reason], checked_at} | null,   // null while managed or disabled
  drift: Reason | null,         // changed outside Berth: operations are refused until it is adopted again
  managed_at,
  upgrade: {available, target, blocked: [Reason], relayed_nodes: [{id, name}], previous, previous_until},
  operation: {                  // running or last one; null = none yet
    id, kind: "setup" | "upgrade" | "rollback" | "restart" | "certificate",
    state: "running" | "done" | "failed" | "rolled_back", step, from, to, error, started_at, finished_at,
    missing_nodes: [{id, name}],               // in the mesh before, not back after
    dns?: {name, type, value},                 // the record to add while step is "dns"
    cancelling?: true
  } | null,
  issues: [{code, severity: "info" | "warning" | "critical", message, params?, nodes?: [{id, name}]}],
  setup: {domain, public_ip, dns_managed, blocked: [Reason], tailscale_command} | null   // only while disabled
}
```

A `Reason` is `{code, message, params?}`; `message` is English, for clients that do not know the
code. `upgrade.relayed_nodes` lose each other while Headscale restarts; direct connections stay up.
Issues with `nodes` are about those nodes, the others about the whole mesh.

Steps, in order: `setup` preflight, dns, certificate, install, api_key, restart, join;
`upgrade` prepare, pull, backup, trial, switch, verify, nodes, commit; `rollback` prepare,
switch, verify, commit; `restart` restart, verify; `certificate` issue, install, restart, verify.

Headscale's own data is not in the panel backup: if its machine is lost, every node has to join
again.

## Panel domain (platform admins)

A platform admin binds a domain to the panel after installing it by IP (ARCHITECTURE §6
"Panel domain"). Every route is platform-admin only (others get 403 `forbidden`); 503
`unavailable` when the panel runs without the setting (tests).

| Method | Path | Body / notes |
|---|---|---|
| GET | `/platform/panel-domain` | → state (below) |
| PUT | `/platform/panel-domain` | `{domain, https_only?, skip_dns_check?}` → state. A new `domain` is validated (one lowercase hostname, at least two labels, no wildcard, IP, port, scheme or `localhost`: 422 `field: domain`), must not be a mesh hostname (422) or any service's domain (409 `conflict`), and must pass the DNS check below unless `skip_dns_check` is true (422 `field: domain`, the message says what it resolves to and what was expected). Saving routes the name to the panel at once and orders its certificate; the panel URL does **not** change until `switch`. Sending the current `domain` changes only `https_only`. `https_only: true` needs a switched domain (422 `field: https_only`). Audited as `platform.panel_domain.set` in the platform org |
| DELETE | `/platform/panel-domain` | 204. Removes the setting: the panel URL goes back to `--panel-url` (or the `--http` address), the domain's router goes and its certificate is no longer renewed. Audited `platform.panel_domain.delete` |
| POST | `/platform/panel-domain/switch` | no body → state. Makes `https://<domain>` the panel URL. 409 `conflict` when no domain is set, it is already active, or its certificate is not issued. Audited `platform.panel_domain.switch` |
| POST | `/platform/panel-domain/dns-check` | `{domain}` → `{domain, status, resolved: [ip], expected: [{ip, node}], message}`. `status`: `ok` (an A/AAAA answer is an expected address), `mismatch`, `not_found` (no records), `error` (lookup failed), `no_ingress` (nothing to compare with). `expected` are the public addresses of online ingress nodes (`public_address` when it is an IP, else what it resolves to, and `public_ip`; `node` is the node name) plus `--public-ip` (`node: ""`). Invalid domain: 422 `field: domain` |

State:

```
{
  "domain": "berth.example.com",      // configured, "" none
  "active": "",                        // the domain the panel was switched to, "" none
  "https_only": false,                 // only while active is set
  "panel_url": "http://203.0.113.7:7000",   // effective panel URL now
  "bootstrap_url": "http://203.0.113.7:7000", // the URL without the setting (--panel-url or --http)
  "cert": {"status": "pending", "error": "", "not_after": "…", "retry_at": "…"},
  "active_cert": {…},                  // only while active is set and differs from domain
  "github": {"setup_url": "https://berth.example.com/api/v1/github/setup",
             "webhook_url": "https://berth.example.com/api/v1/github/webhook",
             "callback_url": "https://berth.example.com/api/v1/github/oauth/callback"}, // only with a GitHub App
  "grpc_address": "203.0.113.7:7001",  // agents keep dialing this; never changed by a switch
  "updated_at": "…", "switched_at": "…"
}
```

`cert.status`: `none` (no domain set), `pending` (being ordered, or waiting for the hourly order cap), `issued`
(`not_after` set; a failed renewal keeps `issued` and sets `error` and `retry_at`), `failed`
(the CA's error, no secrets, and the next attempt: 5 min after the first failure, doubling up
to 24 h), `disabled` (the panel runs with `--no-acme`; a domain can be saved but not switched
to). Certificates of the panel domain are renewed like every other one and pushed to every
ingress node.

After a switch, the panel URL in install commands (`POST /nodes/join-tokens`, `/install.sh`),
gate redirects and the edge table, GitHub statuses, share links and toolbar links,
`BERTH_CONFIG_URL` of containers started from then on, cookies' `Secure` flag and the
terminal's Origin check follow at once; the previous origin stays accepted. The GitHub App's
webhook follows through `POST /platform/github-app/urls`; its Setup URL and Callback URL are
configured on GitHub and must be changed there (`github` holds the new values). The admin's session is per host: on the new address they sign in again.
Access through the panel's listener by IP:port keeps working unless `https_only` is on, and by
loopback (`localhost`, `127.0.0.1`, `[::1]`) always. `berth-panel --reset-panel-domain` (panel
stopped) removes the setting when a wrong value locks the admin out.

## GitHub (P1)

The GitHub App is created from the UI by a platform admin (GitHub's App Manifest flow) and each
org connects its GitHub accounts with "Connect GitHub" (install + user authorization). No flag
and no restart are needed; flags (`--github-app-id` …) remain for headless installs and win when
set (the UI then shows the app read only, `source: "flags"`).

| Method | Path | Body / notes |
|---|---|---|
| GET | `/github/app` | any signed-in user → `{configured, slug, html_url, source: "ui"\|"flags"\|"none", oauth, platform_admin, can_create}`. `can_create`: the caller is a platform admin and there is no app |
| GET | `/platform/github-app` | platform admin → status (below). Never holds a secret |
| POST | `/platform/github-app/manifest` | platform admin: `{owner: "user"\|"organization", organization?, name, public, org?, enable_runners?}` → `{action_url, manifest, state, form_url}`. `name` 1–34 chars (`[A-Za-z0-9][A-Za-z0-9 ._-]*`), `organization` a GitHub login (422 with `field`). `org` is the Berth org whose platform settings the browser returns to (must be one the caller belongs to). When `enable_runners: true`, the manifest also requests `administration: write` and subscribes to `workflow_job` for Berth self-hosted GitHub Actions runners (default `false`). 409 `conflict` when an app exists or flags configure it. The browser then opens `form_url` |
| GET | `/github/manifest/form?state=` | browser page (the admin's own session only) that posts `manifest` to `action_url` (`https://github.com/settings/apps/new?state=…` or `/organizations/<org>/settings/apps/new?state=…`). Its own CSP: `form-action` the GitHub origin only, script by nonce |
| GET | `/github/manifest/callback?code=&state=` | the manifest's **Redirect URL**: GitHub sends the browser back with a one-hour code. The panel consumes the state, re-checks that the caller is a platform admin, converts the code (`POST /app-manifests/{code}/conversions`), stores the app and swaps it in at once, then redirects to `/o/{org}/settings/git?github_app=created` (or `?github_app=error&reason=<code>`). Audited `platform.github_app.create` |
| POST | `/platform/github-app/urls` | platform admin: `{confirm_manual?}` → status. Points the app's webhook at the current panel URL through `PATCH /app/hook/config` (app JWT). GitHub has no API for the Setup and Callback URLs: with `confirm_manual: true` the panel records that the admin changed them on GitHub. Audited `platform.github_app.urls` |
| DELETE | `/platform/github-app` | platform admin → 204. Forgets the stored app (it stays on GitHub; the status links to it) and turns GitHub off at once. Org connections stay recorded and come back only with the same app. 409 with flags. Audited `platform.github_app.delete` |
| POST | `/orgs/{org}/github/connect` | member: `{return_to?}` → `{url}`: the app's install page with a single-use state bound to the caller, their session and the org. `return_to` is a path inside `/o/{org}/` (anything else becomes `/o/{org}/settings/git`) |
| GET | `/github/setup?installation_id=&setup_action=&state=` | the app's **Setup URL** (browser). Consumes the install state, re-checks the member role, checks the installation with the app JWT, then redirects to GitHub's user authorization (`/login/oauth/authorize`, second state). `setup_action=request` (an organization member asked its owners) goes back with `?github=requested`. Without a valid state (an installation changed on GitHub): back to the org that holds it with `?github=updated`, else `/?github=error` |
| GET | `/github/oauth/callback?code=&state=` | the app's **Callback URL**: exchanges the code for a user token, lists `GET /user/installations`, revokes the token (`DELETE /applications/{client_id}/token`) and connects the installation only if this GitHub user can access it. Redirects to `return_to?github=connected` or `?github=error&reason=<code>` |
| GET | `/orgs/{org}/github/installations` | `[{installation_id, account_login, account_type: "User"\|"Organization", repository_selection: "all"\|"selected", status: "active"\|"suspended"\|"missing"\|"unknown", manage_url, connected_at}]` (GitHub's view cached 1 min; `missing`: uninstalled, or an installation of an app the panel no longer uses) |
| DELETE | `/orgs/{org}/github/installations/{installation_id}` | owner → 204. Unlinks it from the org (it stays installed on GitHub) and disconnects the org's services of its repositories (`github_repo_id` cleared, `repo_url` kept; when the repositories cannot be listed, every connected service no remaining installation reaches). Another org's installation is 404. Audited `github.disconnect` |
| GET | `/orgs/{org}/github/repos` | repos of the org's installations (cached 1 min): `[{id, full_name, clone_url, html_url, default_branch, private, installation_id}]`. Uninstalled or suspended installations are skipped |
| POST | `/github/webhook` | public; HMAC-SHA256 `X-Hub-Signature-256` required (constant-time), empty secret rejects all (503). Replays answer 200 and do nothing: a delivery is recognised for 24 h by its `X-GitHub-Delivery` id **and** by the SHA-256 of the signed body (the id is not signed). A copy that arrives while the same delivery is still being processed answers 503 with `Retry-After: 60` (GitHub retries it). Valid events answer 202 and are processed after the response; a delivery whose processing failed is forgotten, so a redelivery from GitHub (same id and body) processes it again |

Status (`GET /platform/github-app`):

```
{
  "configured": true, "source": "ui",            // ui | flags | none
  "app_id": 104233, "slug": "berth-acme", "name": "berth-acme",
  "owner": "acme", "owner_type": "Organization", "public": false,
  "html_url": "https://github.com/apps/berth-acme",
  "settings_url": "https://github.com/organizations/acme/settings/apps/berth-acme",
  "created_at": "…", "oauth": true,              // connects verify the GitHub user
  "permissions": {"contents": "read", "metadata": "read", "pull_requests": "write", "statuses": "write"},
  "events": ["pull_request", "push"],
  "urls": {"homepage": "…", "webhook_url": "…/api/v1/github/webhook", "setup_url": "…/api/v1/github/setup",
           "callback_url": "…/api/v1/github/oauth/callback", "redirect_url": "…/api/v1/github/manifest/callback"},
  "registered": {…},                             // what GitHub has, as far as the panel knows (ui apps)
  "needs_url_update": false,                     // registered differs from urls
  "panel_url": "https://berth.example.com", "public_https": true,
  "default_name": "berth-berth-example-com", "web_url": "https://github.com"
}
```

`urls` are built from the public panel URL (panel domain, else `--panel-url`), else from the
address the browser reached the panel at. `public_https` is false for http, IP or `localhost`
addresses: the app can still be created, but GitHub cannot deliver webhooks until the panel has
a public https address (then use `POST /platform/github-app/urls`).

- **Permissions.** `contents: read` (clone tokens, branch heads), `metadata: read` (required),
  `pull_requests: write` (the preview and production comments, through the issue comments API), `statuses:
  write` (a commit status per deployment). Events: `push`, `pull_request`; GitHub sends
  `installation` and `installation_repositories` to every app.
- **Secrets.** The private key, webhook secret and OAuth client secret are sealed with the
  master key in `system_settings` (`github_app`); no API returns them and they are never logged.
  User OAuth tokens are never stored: each lives only for one `GET /user/installations` and is
  revoked right after.
- **States.** Every round trip (create, install, authorize) carries its own state: 256 random
  bits kept in the panel's memory, bound to the user and the session cookie that started it,
  for one kind of flow, accepted once, valid 30 min (authorize: 10 min). A state shown by another
  user or session is refused without being used up. A panel restart forgets them (start again).
  Redirect targets are panel paths only.
- **Connecting an installation.** The installation must exist for this app (app JWT), the GitHub
  user who authorizes must be able to access it (`/user/installations`), and it must not be
  linked to another org (`github_installations.installation_id` is unique). An app given by
  flags without `--github-client-id`/secret cannot verify the user; it falls back to accepting
  only an installation created or updated after the state was issued (minus 2 min). Failures
  come back as `?github=error&reason=`: `invalid`/`state` (state), `not_accessible` (this GitHub
  user cannot see it), `conflict` (another org; worded so it does not say who), `not_found`,
  `denied` (cancelled on GitHub), `github_error`, `forbidden`, `unavailable`.
- **Services.** `POST /projects/{project}/services` accepts `source.github_repo_id` for git
  sources only when one of the org's installations can access that repository (verified against
  GitHub, else `422`, field `source.github_repo_id`). `repo_url` is then replaced by the
  repository's clone URL and an empty `branch` by its default branch. Deployments of such a
  service clone GitHub's `clone_url` for that repository id (looked up through the installation,
  cached 1 min; it must be https on the configured GitHub host), never the stored `repo_url`,
  with an installation token scoped to that one repository with `contents:read`. The
  repository URL of such a service cannot be changed (see Services).
- **Webhook events.** `push` to a service's branch (empty branch = the repository's default
  branch) queues a production deployment (`trigger: push`, commit SHA and first line of the
  message) of every git service connected to that repository in the org that owns the
  installation. A push is ignored when its `repository.pushed_at` is older than the latest push
  processed for that branch (or the same push again), and per service when the newest
  deployment of the service in production that did not fail or get cancelled is already that
  commit. `pull_request` `opened|reopened|synchronize|closed` manage previews (below).
  `installation` `deleted` removes the link and disconnects the services of its repositories;
  other `installation` actions (`suspend`, `unsuspend`, `new_permissions_accepted`) and
  `installation_repositories` `added` drop the cached tokens, repositories and installation
  details; `installation_repositories` `removed` also disconnects the services of the removed
  repositories (`github_repo_id` cleared, `repo_url` kept). The org always comes from the
  panel's own installation table, never from the payload.
- **Feedback.** Every deployment of a connected service sets a commit status
  (`berth/<service>/<environment>`: pending → success | failure | error) and every preview keeps
  one pull request comment up to date (edited in place, recreated if deleted) with each
  service's status and URL. A production deployment of a GitHub service also keeps one
  `<!-- berth:production env=<id> -->` comment, separate from preview comments, on each open pull
  request whose head is the service's production branch in the same repository (forks get
  none): the latest deployment of each production service from that branch, with status, URL
  when live, short commit and deployment link. The comment is found again by its marker and the
  app's identity, so a restart edits it instead of adding one; superseded deployments add
  nothing, and no open pull request means no comment. GitLab and Gitea have no production
  comment. Feedback is sent in the background with retries and rate-limit
  waits; it never delays a deployment and never contains variable values or error text.

## GitLab and Gitea connections

An org connects a GitLab or Gitea (or Forgejo) instance with its URL and an access token; there
is no app to register. The connection is used to list repositories, create the repository
webhooks, clone, and write commit statuses and the preview comment. Pushes and merge/pull
requests then run through the same pipeline as GitHub's (see Previews).

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/git/connections` | member → `{connections: [GitConnection]}` |
| POST | `/orgs/{org}/git/connections` | owner: `{provider: "gitlab"\|"gitea", base_url, token, name?}` → 201 GitConnection. The token is checked against the instance first. 422 with `field`: `provider`; `base_url` (not an https origin, unreachable, or resolves to a private address whose host is not a trusted Git host); `token` (refused, or missing a permission: the message names it, e.g. GitLab scope `api`). Audited `git.connect` |
| PATCH | `/orgs/{org}/git/connections/{connection}` | owner: `{name?, token?}` → GitConnection. A new token is checked like on create; the webhook secret never changes. Audited `git.update` (no token in the record) |
| DELETE | `/orgs/{org}/git/connections/{connection}` | owner → 204. Removes Berth's webhooks on the instance (best effort) and the connection; its services keep `repo_url` and lose `git_connection_id`/`git_repo_id` (they clone anonymously and no longer deploy on push). Audited `git.disconnect` |
| GET | `/orgs/{org}/git/connections/{connection}/repos` | member → `{repos: [{id, full_name, clone_url, web_url, default_branch, private, can_admin}]}` (at most 1000; GitLab lists projects where the token is at least Developer). `can_admin: false`: the token cannot create a webhook there, so pushes do not deploy |
| POST | `/git/webhook/{connection}` | public. Unknown connection 404. Gitea: `X-Gitea-Signature` (HMAC-SHA256 of the body, hex); GitLab: `X-Gitlab-Token` (the shared secret, constant-time compare). Bad signature 401. Replays are recognised by the delivery id (`X-Gitea-Delivery`; GitLab `Idempotency-Key`, else `X-Gitlab-Event-UUID`), prefixed with the connection, **and** by the body hash. 202 and processed after the response, like the GitHub webhook |
| GET | `/platform/git-trusted-hosts` | platform admin → `{hosts: ["git.internal:443"]}` |
| PUT | `/platform/git-trusted-hosts` | platform admin: `{hosts: [...]}` (host or host:port, at most 100; stored as host:port) → `{hosts}`. Audited `platform.git_trusted_hosts` |

GitConnection:

```
{ "id": "gcn_…", "org_id": "org_…", "provider": "gitlab", "base_url": "https://gitlab.com",
  "name": "gitlab.com", "account": "project_42_bot", "token_last4": "a1b2",
  "token_expires_at": "2027-01-01T00:00:00Z",     // omitted: never expires or unknown
  "status": "ok", "problem": "…",                 // "error" after the instance refused the token
  "created_by": "usr_…", "created_at": "…",
  "webhook_url": "https://panel.example.com/api/v1/git/webhook/gcn_…", "services": 3 }
```

- **Secrets.** The token and the webhook secret (generated by Berth) are sealed with the org's
  key (`secrets.Box.SealOrgSecret`, purposes `git-token` and `git-webhook`). No API returns
  them; responses carry the last four characters of the token only.
- **Recommended tokens.** GitLab: a group or project access token (a bot scoped to that group or
  project), role Maintainer, scope `api`. Gitea and Forgejo: the token of a dedicated bot user
  with repository read and write and issue write.
- **Build credentials.** A GitLab build gets a project deploy token minted for it
  (`read_repository` only, named `berth-<deployment id>`, expiring after 3 hours) and revoked
  when the build ends; the agent authenticates with its username (`Build.git_user`). When GitLab
  refuses to mint one (the token is not Maintainer, or deploy tokens are disabled) and for Gitea,
  which has no such credential, the build receives the connection token itself (over mTLS,
  redacted from logs, never in argv), so keep that token's rights minimal.
- **Expiry reminders and re-validation.** Every 12 hours (and shortly after start) the panel
  checks each connection's token against its instance: a refusal sets `status: "error"`, a
  success clears it, and the `account` and `token_expires_at` the instance reports now replace
  the stored ones (the owner may have extended the token there); network errors change nothing.
  A token with an expiry sends the `git.token_expiring` notification (see Notifications) once
  when it is within 14 days of expiry, once within 3 days and once when it has expired; the
  stage sent is remembered per connection and starts over when the token is replaced or its
  expiry moves later. The message names the connection, provider, host and expiry date, says to
  replace the token in Settings → Git, and links to `/o/{org}/settings/git` when the panel URL
  is known; it never contains the token. Webhook channels receive `connection`, `provider`,
  `hostname`, `expires_at` (a date) and `days` besides the usual fields.
- **Private instances.** The panel reaches instances through a guarded client: no loopback,
  private, mesh or metadata addresses, no redirects. A platform admin can list trusted hosts;
  only those may resolve to a private (RFC 1918, CGNAT/mesh, ULA) address, never to loopback,
  link-local or the panel's own addresses. Builds of such a service tell the agent the one host
  it may reach on a private address (`Build.allow_private_host`).
- **Services.** `POST /projects/{project}/services`, `PATCH /services/{service}` and the
  project's Worker accept `source.git_connection_id` + `source.git_repo_id` (git sources only;
  not together with `github_repo_id`). The repository must be reachable through the org's
  connection (else 422, field `source.git_repo_id`; another org's connection is
  `source.git_connection_id`). `repo_url` then comes from the instance (https, on the
  connection's host) and an empty `branch` becomes the default branch. Berth creates the
  repository webhook when the token may, and removes it when the last service of the
  repository is deleted or moved. Deployments clone the instance's clone URL for that
  repository id with the connection's token, never the stored `repo_url`.
- **Events.** GitLab `Push Hook` and Gitea `push` to a service's branch queue a production
  deployment (`trigger: push`, `created_by: git`). Neither provider says when a push happened,
  so a push deploys only while its commit is still the branch head on the instance (checked
  when the event is processed): a delivery retried after a newer push never rolls back. GitLab `Merge Request Hook` `open`,
  `reopen`, `update` (only with new commits), `close`, `merge` and Gitea `pull_request`
  `opened`, `reopened`, `synchronized`, `closed` manage previews exactly like GitHub's. Every
  merge/pull request event is checked against the instance's API first (the hook secret is
  shared by the connection's repositories): the head commit, branch and source repository —
  hence fork or not — come from the instance, never from the payload, and an event that
  contradicts the request's state (a close of an open one) is ignored. When the instance
  cannot be asked (an expired token, an outage), a close still tears the preview down, and
  nothing else is acted on. Disconnecting a connection returns at once; its open previews are
  then torn down in the background (and once more after the webhook timeout, for an event
  accepted just before). A merge
  request whose source project differs from its target (a fork) waits for approval. Fork heads
  are fetched from the target repository's `refs/merge-requests/<iid>/head` or
  `refs/pull/<n>/head` (`Build.fetch_ref`), so the fork itself need not be reachable.
- **Feedback.** Commit statuses (`berth/<service>/<environment>`; GitLab states `pending`,
  `success`, `failed`, `canceled`) and one preview comment per merge or pull request, edited
  in place, through the same outbox as GitHub's. GitLab and Gitea have no Deployments API
  equivalent here.

## Previews (P1)

- Created by GitHub `pull_request` webhooks (and GitLab merge request and Gitea pull request
  webhooks of a Git connection) for projects with `previews_enabled` that have a
  service connected to the pull request's repository. A preview is keyed by (project,
  connection — empty for GitHub, base repository id, PR number): pull requests of two repositories with the same number are two
  previews. Environment name `pr-<n>`; in a project whose services come from more than one
  GitHub repository, `pr-<n>-<repo>` (the repository name in lowercase letters, digits and `-`,
  at most 20 characters; `pr-<n>-r<repo id>` if that name is taken). The environment carries
  `pr_repo_id`.
- `GET /orgs/{org}/projects/{project}/environments` lists them (`kind = preview`, `status`,
  `pr_number`, `branch`, `head_sha`, `from_fork`, `last_active`, `url` = the first generated
  hostname).
- Deploys: services connected to the pull request's repository deploy its head commit
  (`trigger: pr`) on `opened`, `reopened` and `synchronize`; every other service of the project
  is started once, when nothing of it runs in the preview. Every preview deployment is queued
  with its commit (the approved head for the pull request's repository; the branch head or last
  live image for others), and the orchestrator refuses to build or start anything in a preview
  that is `pending_approval` or `deleted` (the deployment fails with that reason). `closed`
  (also for a project that turned previews off since) marks it `deleted`, cancels its
  deployments, stops every instance, removes its volumes and its environment network on every
  node (queued for a node that cannot be reached), deletes its domains and revokes its share
  links. Its rows, variables and history stay; `reopened` reuses it, on new, empty volumes. A
  sleeping preview keeps its volumes (sleep only stops containers).
- Hostnames: `<service>-<env name>.<org slug>.preview.<base domain>` (covered by the wildcard
  `*.<org slug>.preview.<base domain>` with DNS-01), else
  `<service>-<env name>-<org slug>.<public ip>.sslip.io`. System variables `PREVIEW_URL`
  (`https://` + the service's generated hostname) and `PR_NUMBER`. Every environment, preview
  or not, also gets `BERTH_PUBLIC_URL`: `https://` + the first custom domain, otherwise the
  generated one (the address the service page shows); it is unset when the service has no
  domain and is fixed when the container is created.
- **Fork pull requests** (head repository differs from the base) start as `pending_approval`:
  nothing is deployed and no variable is copied. `POST /environments/{env}/approve` (member,
  optional body `{head_sha}`: when set it must equal the commit waiting for approval, else 409;
  also 409 when a new commit arrived while the approval was being recorded) copies the preview
  keys and deploys. Every new commit on a fork goes back to
  `pending_approval`: its queued, building and starting deployments are cancelled, and the
  approved version's instances keep running until the next approval.
- **Variables** (rule 7): a preview starts with no variables except the keys the project lists
  in `preview_copy_keys`, copied server side from production when the preview is created (fork:
  when approved). Set them with `PATCH /projects/{project}` `{preview_copy_keys: ["KEY", ...]}`
  (at most 200 valid keys; the list replaces the previous one; `GET`/`PATCH` of a project return
  it). Other preview variables are set like any environment's; `variables/copy` copies chosen
  keys later.
- **Idle reclamation and resume.** Default `preview_idle_hours=24`. After no successful 2xx/3xx traffic or new deployment for that period, the minute sweep moves a preview to `archiving`, cancels work, removes containers/volumes/networks, but retains shared preview capability data. This also applies to manual cloud-function previews. Offline-node cleanup is durable; resume stays disabled until removals are acknowledged. Then it becomes `archived`. Configuration, variable definitions, domains, PR identity and history remain. Deleted runtime data cannot be recovered.
- `POST /environments/{env}/resume` (member) and the compatible `/wake` endpoint recreate an archived preview with fresh dedicated volumes and retained shared capability data; a fork returns to `pending_approval`. Legacy sleeping previews can also be explicitly woken. GET on its hostname returns a 503/no-store/noindex explanation and a panel link without allocating work or refreshing automatically.
- **Limit.** Active/sleeping/pending previews count against preview quota. Archived previews release runtime quota; resume must pass the current quota. Idle eviction reclaims data rather than implicitly waking another environment.

## Preview protection and toolbar

ARCHITECTURE "Preview protection and toolbar" has the flow and the trust model.

- **Project settings.** Every project carries
  `protection: {previews, production, forward_user}` (defaults `true`, `false`, `false`) and
  `toolbar: {previews, production}` (defaults `true`, `false`) in `GET`/list/`PATCH` of
  `/orgs/{org}/projects/{project}`. `PATCH` takes partial objects
  (`{"protection": {"production": true}}`); absent fields keep their value. Member role.
  A change is audited (`project.protection`) and pushed to the ingress nodes before the
  response. When that push did not reach every ingress node the change is still saved and the
  response adds `routes_warning` (a sentence, naming no node): protection may not be in force
  everywhere until the next route push. Projects that existed before this feature have previews protected and the toolbar
  on previews.
  - A **protected** environment answers only visitors signed in to Berth as a member (any role)
    of the org, or holding a share link. A member with `access_scope: selected_projects` needs a grant
    on the project. Browsers are sent to the panel to sign in; other
    clients (no `Accept: text/html`, or not `GET`/`HEAD`) get `401` with
    `WWW-Authenticate: Berth realm="preview"`.
  - `forward_user` adds `X-Berth-User: <email>` to requests of signed-in visitors (not share
    link visitors). Any `X-Berth-*` header a client sends is always removed, also spelled
    with `_` (`X_Berth_User`).
  - Responses of protected environments are `Cache-Control: private` (an app's `public` and
    `s-maxage` are dropped; `no-store` stays) with `Vary: Cookie`.
  - The **toolbar** is injected into `200 text/html` responses of browser navigations, while
    streaming (the response is chunked; `Vary: Accept`).
  - An ingress node whose edge proxy is not running answers protected hostnames with 503 and
    serves toolbar-only hostnames without the toolbar (ARCHITECTURE "Edge availability").
  - Paths under `/_berth/` on every protected or toolbar hostname belong to Berth and never
    reach the app.
- **Gate (panel, not under `/api/v1`).** `GET /gate/authorize?host=<hostname>&rd=<path>&state=<s>`
  is where an edge sends a browser. Without a panel session: `302 /login?next=<this URL>`.
  Unknown hostname: 404; caller not a member of the hostname's org, or limited to
  selected projects without this one: 403; environment not
  protected: `302` to the hostname without a token. Otherwise `302
  https://<hostname>/_berth/callback?t=<gate token>&rd=<path>`. `rd` must be a path on the same
  origin (else `/`); `state` is 16 to 64 of `[A-Za-z0-9_-]` (else 400) and becomes the token's
  `nonce` (the edge sends 50 characters: flow id, state secret, bind cookie hash). Pages, not
  JSON. Tenant URLs use `https` and `--tenant-https-port` (0: 443).
- **Edge paths** (on the tenant hostname):
  - `GET /_berth/callback?t=&rd=`: sets the gate cookie, `302 rd`. Refused (bad token, no
    matching state or bind cookie): `302 rd` once (the login restarts), then `302
    /_berth/signin-failed?rd=` (a page). Never a page at the URL that holds the token.
  - `GET /_berth/logout`: a confirmation page with a sign-out button. `POST /_berth/logout`
    from the same origin (`Sec-Fetch-Site: same-origin`, else `Origin` must be the hostname;
    otherwise 403): clears the gate, share and bind cookies, `303 /_berth/logout?done=1`.
  - `GET /_berth/toolbar.js|toolbar.css` (public).
  - `GET /_berth/toolbar.json`: behind the gate on protected hostnames:
    `{host, env: {name, kind}, service, branch, commit: {sha, message}, pr: {number, url} | null,
    status, protected, links: {open, logs, share, pr}, logout}`. On unprotected hostnames
    (public): `{env: {kind}, status, protected: false, reduced: true}` only.
- **Share links.**

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/environments/{env}/share-links` | any role: `{items: [share link]}` newest first, at most 200; links that expired or were revoked more than 7 days ago are left out |
| POST | `/orgs/{org}/environments/{env}/share-links` | member: `{ttl_hours?}` (1–168, default 24; an empty body, with or without `Content-Type`, is `{}`) → 201 `{share_link, url}`. `url` = `https://<host>/?_berth_share=<token>` is returned only here. 409 when the environment is not protected or has no hostname; 503 when the panel has no gate |
| DELETE | `/orgs/{org}/share-links/{id}` | member: revoke → 204 (also when already revoked); edges refuse it from the route push. When that push did not reach every ingress node: 200 `{revoked: true, routes_warning}` (the link may still open the environment there until the next push) |

Share link: `{id, org_id, environment_id, host, created_by, created_by_email?, created_at,
expires_at, revoked_at}` (`revoked_at` null while active; `created_by_email` is left out when
the creator's account no longer exists). Creating and revoking are audited
(`share_link.create`, `share_link.revoke`); sign-ins through the gate are not.
The link opens every hostname of that environment. Opening it in a browser sets the share
cookie and redirects to the same URL without `_berth_share` (other query parameters kept as
they were). A browser already signed in as a member keeps that login.

## Templates, compose and databases (P2)

| Method | Path | Body / notes |
|---|---|---|
| GET | `/public/templates` | Public (no auth): same read-only template catalog response as `GET /templates` (`{items: [...], next: ""}`), cached with `Cache-Control: public, max-age=60, stale-while-revalidate=300` and `ETag` (`304 Not Modified` on matching `If-None-Match`). Serves built-in and remote public catalog metadata only; never includes compose source or tenant data |
| GET | `/templates` | `{items: [{id, name, description: {en, zh}, icon, category?, website, services: [names], images?: {COMPOSE_SERVICE: image}, database?: {name, kind, link_to}, databases?: [{name, kind, link_to, env_prefix, bind: new\|existing\|either, pool_mode?: transaction\|session, image?}], duckdb?: {service, mount_path?, r2?: {bucket, endpoint, region?, prefix, access_key_id, secret_access_key}}, variables: [{key, description: {en, zh}, generate?: password\|password_symbols\|secret\|uuid\|base64\|bcrypt, from?, default?, required}], source: builtin\|remote, commit?}]}`. `remote` templates come from `--template-catalog-url` (env `BERTH_TEMPLATE_CATALOG_URL`, the https `<base>/v1/latest.json` pointer; default the official catalog `https://releases.evumi.dev/berth-templates/v1/latest.json`, `off` disables it) and pass the same validation as built-in ones; `commit` is the remote catalog's source commit, and a remote id that matches a built-in one is dropped. `category` is optional, one of `ai, analytics, automation, cms, communication, database, development, files, finance, identity, media, monitoring, productivity, search, security, other` (a built-in template or a custom install with any other value is refused; in the remote catalog an unknown value is dropped with a warning, so a later catalog may add categories). The remote catalog is decoded leniently: a field this panel version does not know is ignored (the built-in catalog and custom installs stay strict), so a catalog may add fields once panels that tolerate them are out. Integrity does not depend on the decoder: the pointer (signed when required) names the catalog's sha256 and size |
| POST | `/orgs/{org}/projects/{project}/templates/{template}` | member: `{variables?: {KEY: value}, databases?: {ENV_PREFIX: {mode: "new"\|"existing", service_id?}}, registry_credentials?: {COMPOSE_SERVICE: credential_id}}` → 201 `{services, database?, databases?, bound?, public_ports?, warnings}`. Secrets marked `generate` are created server side (given values win); a generated `password` is 24 alphanumeric characters and always contains an upper-case letter, a lower-case letter and a digit (so an application's password policy accepts it; database passwords follow the same rule); unknown keys and missing `required` ones are 422. `?dry_run=1` → 200 `{services: [], planned, database?, databases?, bound?, warnings}` without writing |
| POST | `/orgs/{org}/projects/{project}/custom-template` | platform admin (403 otherwise; bearer scope `platform:admin`): install a template that is not in any catalog. `{template: "<template YAML>", variables?, databases?, registry_credentials?, variable_environment?}` (the last four exactly as above) → 201 / `?dry_run=true` 200 like the catalog install. The document goes through the same strict loader as the built-in catalog (unknown fields, unpinned images, bad `category`, bad `from`, ... are 422 `field: template` with the loader's own message) and the same installer, quota and plan checks. The whole body is limited to 256 KiB (413). The project is looked up in the org first (404). Audited as `service.create` with `custom_template: true` in the metadata, never a value. The CLI is `berth project install-custom-template --template-file FILE [--dry-run true]` |

Template image services automatically select the organization's saved pull credential when
exactly one matches the resolved image's registry host. No match means anonymous pull;
multiple matches require an explicit choice (422 `registry_credentials.<compose name>`).
`registry_credentials` overrides this per Compose service: an ID selects that credential,
and an explicit empty string opts out of automatic matching. Registry hosts are compared
canonically: case-insensitive, an explicit `:443` dropped, and Docker Hub's aliases
(`docker.io`, `index.docker.io`, `registry-1.docker.io`, `registry.hub.docker.com`, short
references) are one registry. An attached image is rewritten to name the registry exactly as
the credential does (deployment compares them verbatim). An explicit choice of a credential
requires an owner (403 for members), including dry runs. An automatic match for a member is
not attached: the image is pulled anonymously (as before automatic matching) and `warnings`
gets `{service, key: "registry_credentials", message}`; ambiguous matches are then not an
error for members either. The ID is loaded through the organization store (missing or
foreign IDs are 404), must match the image registry, and is persisted as
`source.registry_credential_id` for later deployments and rollbacks. Unknown service names,
non-image services and choices on Git templates are 422. Requests accept at most 64 choices.
Catalog `images` contains the raw Compose image references for the picker; the server resolves
variables before matching and never accepts a client-supplied image or registry host here.

PostgreSQL services accept `source.database_pool_mode: "transaction" | "session"` on create
and PATCH. An omitted or empty value uses transaction pooling. Other database kinds reject
this setting. Save and deploy the service to activate a change. Session mode supports session
advisory locks and LISTEN/NOTIFY. Its clients are disconnected during a database restart or
primary switch and must reconnect and reacquire locks. In-flight transactions may be interrupted.

Startup parameters through the pooler (both modes): `options=-c search_path=x` is applied to the
connection only on PostgreSQL 18 and later, where the server reports `search_path` and the pooler
can track it (`SET search_path` is tracked there too). On PostgreSQL 15 to 17 a startup
`search_path` (in `options` or on its own) is **ignored** on every connection (applied, it reached
only brand-new pooled connections, which was worse than never), so use
`ALTER ROLE ... SET search_path`, or `SET search_path` in session pool mode (it lasts for the
client's session). In transaction mode do not rely on `SET` of session settings on 15 to 17: it
can reach other clients. Other parameters inside `options`, and the startup parameters `statement_timeout`,
`idle_in_transaction_session_timeout` and `lock_timeout`, are accepted and **ignored** (never
rejected); set them with `SET` after connecting (session mode keeps them for the connection) or
with `ALTER ROLE ... SET`. There is no unpooled endpoint for services.

A PostgreSQL template database may specify `pool_mode` with the same two values. New databases
use that mode. Binding an existing database requires a matching saved setting and verifies all
serving proxies before creating the isolated role/database. A mismatch is rejected before the
application is installed. Deploy the selected mode in production and, when active preview environments exist, the
shared preview scope before binding. A dormant preview scope does not block production-only
bindings. Omitting `pool_mode` keeps previous template behavior: binding does not check
proxy pooling configuration, even when the database has an explicit saved mode. Ordinary
cross-project sharing likewise has no pooling requirement.

A compose entry's `databases` (ARCHITECTURE "Template databases") replaces the single legacy
`database`: each entry is `new` (installed and owned by this install, the only mode `database`
ever had), `existing` (`databases.{ENV_PREFIX}.service_id` must name one of the project's own
databases of that `kind`; a wrong kind, a service that is not a database, or one outside this
org/project is 422) or `either` (the caller picks; omitting a choice defaults to `new`). Only
postgres, redis and libsql support `existing`/`either`; a D2 libSQL database cannot be bound (422). A bound database is never created, deployed or
deleted by this install; `bound` in the response lists `{env_prefix, service_id}` for each one.
A `databases` entry may set `image`: the template's database runs that image exactly as an API
`database_custom_image` (see "Database versions, custom images and volume size"), so the
template loader requires a valid image reference pinned by digest (`name@sha256:<64 hex>`), not
under `berth/`, and the install refuses the panel registry's names (422). The image is public
(a template carries no pull credential). A bound (`existing`) database ignores `image`: it keeps
the image it already runs. The stock PostgreSQL image has no pgvector, PostGIS or TimescaleDB:
an app that needs them sets `image: pgvector/pgvector:<tag>@sha256:...` or
`postgis/postgis:<tag>@sha256:...` (built on the same PostgreSQL major as the default version).
`databases` in the response lists every database this install created (`new`), alongside the
legacy singular `database` (its first one, for callers that only know about one). Binding an
existing postgres database creates a dedicated database/role for this application alone
(never the bound database's own credentials); binding redis allocates it a database index none
of the instance's other bound applications already uses; binding libsql shares the whole
database and its `LIBSQL_URL`/`LIBSQL_AUTH_TOKEN` (one server is one database with one token). Deleting the application later needs
`?confirm=<service slug>` on `DELETE .../services/{service}` if it isolated a Postgres
database/role this way (see below); the bound database itself is unaffected either way.

A compose entry's `duckdb` gives the named compose service a DuckDB database (`duckdb` above).
Its `r2` names template variables: when the bucket variable is filled the database uses
`storage: "r2"` and the endpoint, prefix and both credential variables are required (422
naming the missing one), otherwise `local`. `generate: base64` makes a 32-byte key in
standard base64. `generate: password` is 24 letters and digits (at least one of each case and a
digit); `generate: password_symbols` is 24 characters with an upper-case letter, a lower-case
letter, a digit and at least one symbol from `-_.~!*+=` (for apps whose password policy demands
a special character). The symbols are safe in env values, YAML, Compose interpolation and URL
userinfo, and the first character is always alphanumeric.

A variable with `generate: bcrypt` is derived: `from: OTHER_KEY` names another variable of the
template that is not derived itself (422 at load otherwise, and `from` is refused on every other
kind), and the value is the bcrypt hash (cost 10, `$2a$10$...`) of that variable's final value,
whether it was generated or typed by the caller. A caller-supplied value for the derived
variable itself wins and is kept as it is. A `from` value longer than 72 bytes is 422 (bcrypt's
limit). The hash contains `$`; compose interpolation substitutes it exactly once, so `${KEY_HASH}` in the
compose file reaches the service unchanged. Derived values are secrets like any other (hidden,
redacted). Other environments of a Git template get their own password and the matching hash.

A compose catalog entry's `rollouts` maps a compose service name to its deploy settings:
`strategy` (`bluegreen`, `rolling` or `recreate`) is optional, and when omitted the service
keeps the default rule (recreate for a service with volumes and no `volume_overlap`, otherwise
`bluegreen`); `volume_overlap`; `health_path`; and `start_timeout_seconds`, an integer from 120
to 3600 that sets the service's start timeout (omitted: the default). A catalog service may have
no port (a worker or background process). Template volumes follow the mount path rule too: a
compose with a volume under a system directory fails to load. Remote catalogs must not use
`start_timeout_seconds` until panels that know it are deployed: an older panel's strict
loader rejects the unknown field, so it cannot load that template.

Git catalog entries add `kind: "git"`, `repo`, `branch`, `subdir` and `worker_database` (`none` or `libsql`);
legacy entries use `kind: "compose"`. Git installation fetches the template repository once
(github.com tarball pinned to the branch head commit; private repositories use the panel's
scoped git token) and copies its files into an editable app Worker (`mode: "app"`), atomically
with encrypted variables and an optional managed libSQL database linked to `worker`. The
repository is not consulted again. The request also accepts `variable_environment: "preview" |
"production"` (Git default: production). Supplied variable values go only to that environment;
generated secrets are independent in other environments. Production is the default target and
no preview environment is created; `"preview"` finds or creates the manual preview (preview
quota applies). The database is queued before the Worker, so its predeploy migration runs
against a ready database. Git results additionally include `environment` (the target),
`commit` (the template commit copied), `preview` (only when targeting preview) and, when queued,
`deployment`. Queueing happens after installation commits; a queue failure is a warning with
the installed services retained. A template that cannot be fetched or is not a valid app
(missing `package.json` / `berth.json` with a `worker` section, binary files, over the app
limits) is 502 `template_fetch_failed` and nothing is created. Dry runs neither fetch nor
create resources. No repository is copied into the caller's GitHub account.

| POST | `/orgs/{org}/projects/{project}/compose` | member: `{compose_yaml, repo_url?, branch?}` → 201 `{services, warnings}`; `?dry_run=1` → 200 `{services: [], planned: [{service, variables: [keys], depends_on, compose_name}], warnings}`. All or nothing: any rejected service is 422 with every problem in `message` |
| POST | `/orgs/{org}/projects/{project}/services` (`source.type = database`) | member: `{name, source: {type: database, database_kind, database_version?, database_custom_image?, image?, registry_credential_id?}, resources?, link_to?: [service ids], backup_hour?, backup_schedule?, per_environment_previews?, volume_size_gb?}` → 201 service + `{link_to, backup_hour, backup_schedule, url_variable, link_variables, preview_mode, preview_gateway_port?}`. Automatic backups default to off. Enabling a schedule requires an organization backup target (422 if missing). New databases are shared by the project's previews (`preview_mode: "shared"`) unless `per_environment_previews: true`. `database_version` is a catalog id (`GET /database-catalog`, default the kind's default); an unknown one is 422 `source.database_version`. Below for custom images and `volume_size_gb` |
| GET | `/database-catalog` | any signed-in user: `{engines: [{kind, port, url_variable, default_version, memory_mb, versions: [{id, label, engine, image, mount_path, default, max_members, eol?, deprecated?, license}], features: {replication, proxy?, probe?, external_tls}}], storage: {driver: "local", enforced: false, min_gb, max_gb, warn_percent}}` |
| GET | `/orgs/{org}/services/{service}/storage?environment=` | viewer; database services (422 otherwise), default production: `{service_id, environment_id, persistent: true, driver: "local", enforced: false, size_gb, warn_percent, mount_path, volumes: [{member, role?, node_id, volume, used_bytes \| null, measured_at?, state: ok\|warning\|over\|unknown}], backups: {schedule_hour, target_configured, last_succeeded_at?, last_succeeded_size_bytes?}}`. Usage is measured on each volume's node (`VolumeUsage`, Docker's figure, cached up to a minute); an offline node or older agent leaves `used_bytes: null`, `state: unknown` |
| PUT | `/orgs/{org}/services/{service}/storage?environment=` | member: `{size_gb}` (1–16384) raises the data volume's size threshold and returns the view above. Lower values are 422 `volume_size_gb`; platform databases 422. Nothing changes on disk and no redeploy is queued. Audited `service.volume_size` `{from_gb, to_gb}` |
| GET | `/orgs/{org}/services/{service}/links` | database services: `{...service, link_to, backup_hour, backup_schedule, url_variable, link_variables, preview_mode, preview_gateway_port?}`. `preview_mode` `""`: a database from before shared previews, one copy per preview (nothing was migrated) |
| PUT | `/orgs/{org}/services/{service}/preview-database` | owner (CSRF applies): `{mode: "shared"\|"environment"}` → 200 `{mode, previous, gateway_port, rewritten, customized, redeploy, scope_queued, previews_queued}` (entries `"<service id>/<environment id>"`, never values). 422: not a database or an unknown mode; 409: a platform (D2) database, one being deleted, or all 64 of the project's gateway ports are in use; another org's service 404. Below |
| POST | `/orgs/{org}/services/{service}/links` | member: `{service_id}`: link an application later; its `link_variables` (`<KIND>_URL`, for libSQL also `LIBSQL_AUTH_TOKEN`) are set in every environment. 409 `conflict` (the message names the other database) when the link would cross the project boundary while the application already gets that kind's URL from another link: a shared database over any link of its kind, or a project database over a shared one |
| DELETE | `/orgs/{org}/services/{service}/links/{target}` | member: removes the link. Within a project the URL variable stays (delete it like any variable); an org-shared consumer loses the gateway address and the variables the link set in its production environment, and its dedicated Postgres database is kept |
| PUT | `/orgs/{org}/services/{service}/org-share` | owner (CSRF applies), Postgres and Redis only: `{shared: bool}` → 200 the `links` view. 422: `shared` missing, not a database, another kind or a platform database; 409: sharing a database being deleted, all 64 of the org's shared gateway ports in use, or unsharing while services of other projects are linked; another org's service 404. Audit `service.org_share` with `{shared}`. Below |
| GET | `/orgs/{org}/shared-databases?project=` | the org's shared databases, names only (never a credential): `[{id, name, kind, project_id, project_name, linked_services}]`; `project` leaves out that project's own databases |
| GET | `/orgs/{org}/projects/{project}/dependencies?environment_id=` | viewer (`Cache-Control: no-store`, default production, read-only): `{environment_id, declared: [{project_id, source_service_id, target_service_id, env_key?, created_by?, created_at}], inferred: [{source_service_id, target_service_id, via_keys: [string], match_kind: "internal_host"\|"slug"\|"public_domain"}]}`. `inferred` discovers service-to-service and service-to-database dependencies inside `internal/panel/secrets` by matching effective runtime variables against non-secret sibling hostnames (internal DNS, shared gateway hosts in production, Docker network slugs, generated domains, and custom domains with `cert_status == "issued"`, excluding CORS/origin-allowlist keys); variable values never leave `internal/panel/secrets`. Bearer tokens without `variables:read` receive `declared` with empty `inferred` |
| POST | `/orgs/{org}/projects/{project}/dependencies` | engineer/project admin/owner: `{source_service_id, target_service_id, env_key?}` → 200 `{project_id, source_service_id, target_service_id, env_key?, created_by?, created_at}`. Declares an explicit dependency between two non-database services of the same project (idempotent). When `env_key` is provided (valid variable name, not `BERTH_*`, target not static; bearer tokens additionally require `variables:write`), also writes the target's `serviceaddress.Hostname` internal URL (`http://<host>:<port>`) to `source_service_id` across active environments. 422 on self-dependency, database/D2 source or target, static target with `env_key`, or invalid `env_key`. Audit `service.dependency.add` without values |
| DELETE | `/orgs/{org}/projects/{project}/dependencies/{source}/{target}` | engineer/project admin/owner: 204 removes a declared service-to-service dependency; any previously written environment variable stays intact. Audit `service.dependency.delete` |

`PUT .../org-share` (ARCHITECTURE "Org-shared databases") lets applications of the org's other
projects link to a Postgres or Redis with `POST .../links`; before it, or for another org, that
link is 404 like an unknown service. A consumer's variables go to its production environment
only. The `links` view gains `org_shared` and `shared_consumers: [{service_id, service_name,
project_id, project_name}]`; consumers are not in `link_to`. Deleting the database or its project
is 409 while a consumer is linked.

`PUT .../preview-database` (ARCHITECTURE "Shared preview databases") changes only the pull
request previews' link variables, in one transaction, and only those still holding the value
the previous mode set; a hand-edited one is listed in `customized` and left alone. Production
variables, every preview's own database copy (container, volume, credentials) and the shared
copy's data are never changed, moved, merged or deleted, so switching back reuses them.
Switching to shared queues the database's deployment in the project's preview resource scope
when previews link to it (`scope_queued`); switching back queues each linked pull request
preview's own copy where none is live or under way (`previews_queued`). Redeploy the services in `redeploy` to apply. Audit
`service.preview_database` with `{mode, previous, rewritten, customized}` counts only.

| Method | Path | Body / notes |
|---|---|---|
| POST | `/orgs/{org}/services/{service}/backups` | `owner`/`admin`/`eng`, database or volume-backed services: `{environment_id?}` (default production; body optional) → 201 `{id, service_id, environment_id, backup_type, status: running, trigger, object_key, encrypted?, key_version?, at}`; runs in the background. 422 without a target or a running instance, 409 while one runs |
| GET | `/orgs/{org}/services/{service}/backups?limit=` | newest first: `{items: [{id, at, finished_at, backup_type, status: running\|succeeded\|failed\|expired, trigger: manual\|scheduled, object_key, size_bytes, encrypted, key_version?, error}]}` |
| GET | `/orgs/{org}/projects/{project}/backup-settings` | Project readers (`services:read`) receive only `{target_configured: boolean}`, including before the first database is created. No endpoint, bucket or credentials are returned. Projects outside the caller's scope return 404 |
| GET / PUT | `/orgs/{org}/services/{service}/backup-settings` | GET includes the saved schedule and `target_configured` for databases and volume services. Volume backup settings (`consistency_mode: "online"\|"quiesce"`, `exclude_globs: [...]`) for ordinary services with named volumes; PUT requires `owner`/`admin`/`eng`. A volume backup covers the service's own volumes (`volumes` lists them): a volume it mounts from another service (`from_service`) is backed up with that owner, and a service whose volumes are all shared has no volume backups (422). `quiesce` on an owner also stops the services that mount its volumes, and a restore of its volumes stops them and starts them again on the restored generation |
| POST | `/orgs/{org}/services/{service}/backups/{backup}/restore` | owner: one-click restore of a succeeded database backup (into a new database `{name?, version?}`) or volume backup (`{mode: "in_place"\|"clone", confirm?, new_service_name?, target_node_id?}`) → 202 restore record (`rst_*`) |
| GET | `/orgs/{org}/services/{service}/backups/{backup}/restores` | viewer: list restore history for a backup (`limit` 1–200, default 50); `GET .../restores/{restore}` shows one restore status |
| POST / GET | `/orgs/{org}/services/{service}/backups/{backup}/download` | owner (scope `secrets:reveal`, `no-store`): `POST` `{format: "raw"\|"decrypted", volume?}` issues a single-use short-lived download token; `GET .../download/{token}` streams the raw or decrypted archive (audited without secrets) |
| POST | `/orgs/{org}/backup-target/encryption` | owner (rate-limited 5/min): `{passphrase}` (≥ 16 chars) sets or rotates the organization's Argon2id + XChaCha20-Poly1305 (`BERTHBK1`) backup envelope encryption key; older key versions stay active for reading historical database, PITR, and volume backups |
| PUT | `/orgs/{org}/services/{service}/backup-schedule` | member: a schedule (below) → `{service_id, hour, schedule}`. The legacy body `{hour}` (no `frequency`, what `berth service backup-schedule --hour` sends) edits the stored schedule instead of replacing it: -1 pauses it, 0-23 turns it on at that hour in the schedule's timezone (a database without a schedule: daily at that UTC hour, as before); `timezone`, `retention`, weekdays, month day and minute are kept, and an `hourly` or `cron` schedule becomes daily at `hour`:00. Anything else is 422. An explicit schedule defaults `enabled` to true. Enabling requires a configured backup target (422 if missing). Disabling preserves the settings and is always allowed for authorized writers. See the defaults below |
| POST | `/orgs/{org}/backup-schedule/preview` | Organization-wide engineers and owners can preview a normalized schedule with `next_runs`. No storage is required and nothing is saved. Invalid schedules return 422 |
| PUT | `/orgs/{org}/backup-target` | owner: `{endpoint, region?, bucket, prefix?, access_key, secret_key, retention_days?}` → `{endpoint, region, bucket, prefix, access_key, secret_key_last4, retention_days, updated_at}`. `secret_key` is write-only (sealed with the org key); omit it to keep the stored one. `endpoint` must be https (http only with `--backup-allow-http`) and must not resolve to a loopback, private (RFC 1918, ULA), CGNAT/mesh (`100.64.0.0/10`), link-local/metadata or panel-host address (allowed only with `--backup-allow-private`, for development); otherwise 422 `storage_unreachable` "backup storage is not reachable" with `field: endpoint`, details in the panel log. `retention_days` default 14 |
| GET | `/orgs/{org}/backup-target` | Organization-wide members receive the same view, 404 when none. Project-scoped members use the project or service backup settings instead |
| DELETE | `/orgs/{org}/backup-target` | owner |
| GET | `/orgs/{org}/services/{service}/pitr?environment=` | viewer, PostgreSQL databases (other kinds 422 `pitr_unsupported`; production only): `{service_id, environment_id, enabled, window_days, status: disabled\|starting\|streaming\|retrying, status_detail?, lag_bytes, lag_seconds, recoverable_until \| null, ranges: [{from, to}], gaps: [{id, timeline, from_lsn, to_lsn, from, to, reason: slot_lost\|wal_removed, detected_at}], storage_bytes, reported_at \| null, bases: [{id, status: running\|succeeded\|failed\|expired, trigger: enable\|scheduled\|manual\|gap, object_key, size_bytes, start_lsn, end_lsn, timeline, server_version, started_at, finished_at, error?}], restores: [{id, source_service_id, new_service_id, target_time, status, replayed_until \| null, error?, created_at, finished_at \| null}]}`. `ranges` are the times a restore can target (merged; a gap splits them), `recoverable_until` the newest one. Never carries a credential |
| PUT | `/orgs/{org}/services/{service}/pitr` | owner: `{window_days?}` (1 to `--pitr-max-window-days`, default 7 and 30) → the view (`enabled: true`). Starts the WAL archiver on the primary's node, waits up to 20 s for it to stream, then queues the first base backup. Enabling again only changes the window. 422 `pitr_unavailable` (the database is not running, the agent is older, the primary runs without `max_slot_wal_keep_size`, or its login fails; the message says which), `pitr_window`, and the backup-target errors (`configure a backup target first`) |
| DELETE | `/orgs/{org}/services/{service}/pitr` | owner: stops the archiver and drops its replication slot (so the database stops holding WAL for it) → the view (`enabled: false`). The archive in the bucket is kept, nothing is deleted |
| POST | `/orgs/{org}/services/{service}/pitr/base-backups` | member: a base backup now → 201 `{id, status: running, trigger: manual, object_key, started_at}`; 409 while one runs |
| POST | `/orgs/{org}/services/{service}/pitr/restore` | owner: `{target_time (RFC 3339), name?, environment_id?}` → 202 `{id, source_service_id, new_service_id, target_time, status: preparing, ...}`. Creates a NEW database service (same version, size and role/database names, a new password, one member) and restores into it; the source is never touched. 422 `pitr_out_of_range` (the message lists the ranges), `pitr_not_enabled`, `pitr_unavailable`; 409 while a restore of this database runs or the name is taken |
| GET | `/orgs/{org}/services/{service}/pitr/restores/{restore}` | viewer: the restore with its progress; ids of other services or orgs are 404 |

### Database imports

Loading a dump into a PostgreSQL, MySQL or MongoDB service (the data page's **Import**;
ARCHITECTURE "Database import"). An import is staged on the panel's disk, inspected, then applied
on the node of the database's primary by the database container's own client, so the client
version always matches the server and the database is never exposed. Staging and running write
to the database, so they are for owners (like SQL writes); members read the history. One
unfinished import per database service (enforced by a unique index); a staged import nobody
starts is discarded after 24 h.

Staging shares the panel's disk with its database, so it is bounded: an organization's
unfinished imports may hold `--import-org-max-bytes` (default 100 GiB), all organizations together
`--import-total-max-bytes` (default 200 GiB), and staging never leaves less than
`--import-min-free-bytes` (default 10 GiB) free on the staging disk. An upload counts its
declared `size_bytes` from the create on; a download counts its announced length, or its bytes
so far (re-checked every 64 MiB). Refusals are 422 with `import_quota_exceeded` (the org's
quota), `import_staging_full` (the panel cap) or `insufficient_storage` (free space), at create,
on an upload chunk (the upload can resume once there is room) or as a failed download.

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/services/{service}/imports?limit=` | member; newest first, default 20: `{items: [import]}` |
| POST | `/orgs/{org}/services/{service}/imports` | owner: `{environment_id?, source: upload\|url, filename?, size_bytes?, url?, header_name?, header_value?}` → 201 import. `upload`: `size_bytes` 1..`--import-max-bytes` (default 50 GiB, else 422 `too_large`), status `uploading`. `url`: http(s) without user info, fetched by the panel in the background (status `downloading`); the panel's configured public IP counts as its own address; `header_value` (with `header_name`, default `Authorization`) is sent with the first request only, dropped on a redirect to another host, and never stored, logged, audited or returned. A URL whose host resolves to a loopback, private, CGNAT/mesh, link-local/metadata, reserved or panel-host address is 422 `url_not_allowed`, checked before staging and again on every connection and redirect (at most 5; https never redirects to http); `--import-allow-private` lifts this for development. 409 while another import of the service is unfinished; 422 `kind_unsupported` for Redis, libSQL and DuckDB; 422 staging limits above |
| GET | `/orgs/{org}/services/{service}/imports/{import}` | member, no-store: the import with live `progress` |
| PUT | `/orgs/{org}/services/{service}/imports/{import}/content?offset=` | owner; raw bytes (at most 16 MiB per request) appended at `offset`. A chunk at another offset is 409 `upload_offset` ("resume at byte N"): read the import and continue at `progress.received_bytes`, which survives a panel restart. More bytes than `size_bytes` is 422. The last chunk inspects the file and the import becomes `ready` (or `failed` for an unreadable archive) |
| POST | `/orgs/{org}/services/{service}/imports/{import}/start` | owner: `{format?, options: {clean?, no_owner?, no_privileges?, schema?, database?, disable_foreign_keys?, backup_first?}}` → 202 import (`running`). `format` overrides the detected one (`formats` lists what the database takes). `clean`, `no_owner`, `no_privileges`, `schema` (restore only that schema) apply to `pg_custom`/`pg_tar`; `clean` also to MongoDB (`--drop`); `disable_foreign_keys` to MySQL; `database` (default the service's own) to PostgreSQL and MySQL. Anything else is 422. `backup_first` runs a backup (trigger `import`) and applies the dump only after it succeeded; 422 without a backup target. 422 `not_running` without a running primary, 422 `agent_outdated` when the node's agent predates imports, 409 unless `ready` |
| POST | `/orgs/{org}/services/{service}/imports/{import}/cancel` | owner: discards a staged import (status `canceled`, the file is deleted) or stops a running one. A running import answers 200 still `running` with `progress.phase: canceling`: the node kills the database client, and the import becomes `canceled` only once the agent confirms the client is gone (until then the database stays locked to other imports). A stopped PostgreSQL import rolls back; MySQL and MongoDB keep what was applied, which `error` says. If the client finished before the stop reached it, the import is `succeeded` and `log` says so. 422 `node_unreachable` when the stop cannot reach the node (retry); 409 once it ended |

Import: `{id, service_id, environment_id, status: uploading|downloading|ready|running|succeeded|failed|canceled,
source, filename, source_url?, size_bytes, format?, preflight: {detected_format?, compression?,
inner_name?, source_version?, server_version?, flavor?, database?, notes?, warnings?}, options,
backup_id?, applied_bytes?, error?, log?, created_by, started_by?, created_at, started_at?,
finished_at?, formats, progress?: {phase: upload|download|backup|import|canceling, received_bytes,
delivered_bytes, total_bytes}}`. `source_url` keeps scheme, host and path only (no query, which
often carries a signature). `log` is the client's redacted output (last 64 KiB; live while
running). Formats: `pg_plain` (`pg_dump -Fp`, applied by `psql` in one transaction that commits
only after the whole stream arrived with a matching SHA-256), `pg_custom` / `pg_tar` (`-Fc` /
`-Ft`, `pg_restore --single-transaction --exit-on-error`), `mysql_sql` (`mysqldump` or
`mariadb-dump`, `mysql`), `mongo_archive` (`mongodump --archive`, `mongorestore --archive`).
Compression is detected from magic bytes: gzip and zstd travel compressed to the node and are
decompressed there; a zip must hold exactly one dump file, which the panel unpacks (a gzip or
zstd file inside it stays compressed for the node: `compression` reads `zip+gzip`; a zip inside a
zip is refused). A zip's central directory must be small (at most 1000 entries, 1 MiB) and at
its end. An import whose node disconnected after it received dump bytes is `failed` with "the
outcome of the import is unknown": RunImport is never replayed, so check the database first. Detection
reads the first 64 KiB (decompressed) and uses the file name only to break ties. Warnings:
`newer_major` (the dump's server version is a newer release line than the database's),
`unknown_format`, `other_engine`, `mariadb_dump`. Notes: `creates_database` (the dump switches
databases itself, so `database` may not apply), `has_transactions` (plain SQL with its own
BEGIN/COMMIT). Audit: `database.import.create` `{import_id, source, filename, url, size_bytes,
auth_header: bool}`, `database.import.start` `{import_id, filename, format, environment_id,
options, backup_id}`, `database.import.cancel`. Not yet supported: `pg_dump -Fd` directories,
Redis RDB/AOF, `mongodump --gzip` archives.

### Database versions, custom images and volume size

- **Versions.** Each kind has a curated catalog (internal/panel/databases/catalog.go): PostgreSQL
  15–18 (17 default), MySQL 8.4 LTS (default) and 8.0 (upstream end of life 2026-04), Redis 7.4
  (default) and 8.4, Valkey 8.1 and 9.0 (kind `redis`, ids `valkey-8`/`valkey-9`), MongoDB 8.0
  (default) and 7.0, libSQL 0.24. Patch releases move with Berth upgrades. A version is fixed for
  the database's life: PATCH to another `database_version` (a major upgrade, a downgrade, Redis to
  Valkey) is 422 `source.database_version`; create a new database and restore a backup into it. Versions past their upstream
  end of life (MySQL 8.0) are not offered for new databases (422 `source.database_version`); the
  databases that already run them keep them.
- **Custom images.** `database_custom_image: true` with `image` runs the user's image in place
  of the version's pinned one; `database_version` names the official image it is built on and
  still decides the data directory, the member script, probe, proxy and backups. The reference is
  validated like an image service's (`source.image` 422; panel-registry and `berth/` names are
  reserved). `registry_credential_id` reuses org registry credentials: owners only (403
  otherwise), the credential's server must be the image's registry host (422), another org's id
  is 404. The password stays sealed and goes to the pulling agent only in `RegistryAuth`; Berth's
  proxy images never get it. Without the flag, a sent `image` or credential is ignored.
  A registry host must be one Docker reads as a host (contains `.` or `:`, or is `localhost`):
  `acme/postgres:17` is Docker Hub's `acme` namespace, so a credential for a host `acme` never
  matches it (and `server: "acme"` is 422). A PostgreSQL database created with the catalog
  records its PGDATA in `source.database_data_dir` (server-owned; `/var/lib/postgresql/data` up
  to 17, `/var/lib/postgresql/18/docker` for 18) and its members always get it, whatever the
  image or a variable says. A database from before (`database_data_dir` empty) keeps a PGDATA
  variable under its data mount (for example `/var/lib/postgresql/data/pgdata`, where its data
  is); one outside the mount is replaced by the version's directory with a deployment event.
  Writing a `PGDATA` variable that applies to a PostgreSQL database (service-scoped or
  environment-wide) is 422 on `items[i].value` for a catalog database, or when it leaves the
  mount. Berth does not read the custom
  image's PG_MAJOR: an image of another major than `database_version` fails at start on an
  existing data directory ("incompatible database files") rather than losing writes.
- **Extensions of the stock PostgreSQL image.** Without a custom image a managed PostgreSQL is
  the official `postgres:<major>-alpine` image: contrib extensions only (59 on 17), notably
  `pg_trgm`, `pgcrypto`, `uuid-ossp`, `hstore`, `citext`, `ltree`, `btree_gin`, `btree_gist`,
  `unaccent`, `fuzzystrmatch`, `intarray`, `cube`, `earthdistance`, `tablefunc`, `postgres_fdw`,
  `dblink`, `pg_stat_statements` (listed, but `shared_preload_libraries` is empty so it is
  unusable), `plperl`, `plpython3u`, `pltcl`. The app role is a superuser of its own database,
  so `CREATE EXTENSION` works for every extension the image ships. There is no `vector`
  (pgvector), `postgis` or `timescaledb`: `CREATE EXTENSION` fails with "Could not open
  extension control file". An app that needs them uses a custom image built on the same major,
  for example `pgvector/pgvector:<version>` or `postgis/postgis:<version>`, pinned by digest
  (`database_custom_image` through the API, or `image:` on a template's `databases` entry).
- **Volume size.** Every database keeps its data in named Docker volumes on its node, one per
  member. Docker local volumes cannot enforce a size, so `volume_size_gb` (on create, on PATCH
  through `volumes[].size_gb`, or PUT `.../storage`) is a threshold: the storage view compares
  measured usage with it (`warning` from `warn_percent`, `over` at 100 %) and it can only grow.
  Other services' volumes reject `size_gb` (422 `volumes`).

### Database connection and external access

A dedicated route rather than `PATCH /services/{service}`: the setting belongs to the database's
production instance, not to the service config, and a change may recreate the database.

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/services/{service}/connection?environment=` | viewer; database services only (422 otherwise); default production. Below |
| POST | `/orgs/{org}/services/{service}/connection/reveal?environment=` | member (viewers 403; CSRF applies); database services only (422 otherwise); default production. The one place a variable value is returned (AGENTS.md rule 3). Below |
| PUT | `/orgs/{org}/services/{service}/external-access` | member: `{enabled, port?, allow_cidrs?, tls_issuer?}` (`tls` optional, only `true`) → 200 below; database services only (422). Enabling it (or moving its node) while the database runs outside the service's non-empty `deployment_regions` → 409 `data_migration_required` with an `external_access` conflict and nothing saved: deploy first so the database moves into its regions |
| GET | `/orgs/{org}/services/{service}/external-access/ca.pem` | member: public database TLS certificate as PEM, audited, no-store; 404 until issued (`self_signed`), or 404 `publicly_trusted` for `tls_issuer: "platform"` (its certificate chains to a public root; there is nothing to pin) |
| GET | `/orgs/{org}/services/{service}/external-access/ingress` | member: the optional multi-ingress mode (below) → `{enabled, port, nodes: [{node_id, name, region, host, state, reason, ready, checked_at, serving_since}], available: [{node_id, name, region, host}]}`. `nodes` are the selected ingress nodes in preference order (`state`: `serving`, `listening`, `withheld`, `closed`, `pending`, `unavailable` or `off` while the mode is off); `available` are the nodes a platform admin authorized, without the database's own node; a listed node the database has since moved onto stays in `nodes` with `state: "unavailable"`, `reason: "database_node"` |
| PUT | `/orgs/{org}/services/{service}/external-access/ingress` | member: `{enabled, nodes?}` → `{ingress, warnings}` (the GET view). Needs external access enabled with `tls_issuer: "platform"` (409 otherwise), PostgreSQL or Redis (422), 1-8 `nodes` when enabling, each authorized by a platform admin (`database_ingress`), existing, not the database's own node, and able to enforce a non-empty allowlist (422/409). The database's external port must be free on every selected node (409, naming nobody else). Never queues a deployment: no container, member or volume changes. Turning it off keeps the node list. Audited `database.external_ingress` |
| POST | `/orgs/{org}/services/{service}/external-access/dns-check` | member: no body → `{host, expected: [ip], actual: [ip], ok}`. `tls_issuer: "platform"` only (422 otherwise); resolves the platform hostname and the database's own node (not an ingress node) and reports whether they overlap; with multi-ingress on, also the ingress nodes that are confirmed serving |

`GET .../connection`:

```
{environment_id,
 internal: {ready, host: <stable service/environment hostname>, port, user, database, password_variable, url_template, url_variable,
           link_variables},
 external: {available, enabled, state, closing_ports, requested_port, port, allow_cidrs,
            open_to_all, host, host_source, node_id, url_template, allowlist_enforced,
            allowlist_error, allowlist_error_code, tls, tls_supported, tls_required,
            tls_expires_at, tls_hosts, legacy_plaintext_ports, tls_issuer}}
```

`internal.ready` is true only when this database's live deployment has a healthy instance in the selected
environment. Host and URL templates remain configuration metadata before deployment;
the panel hides connection/copy controls until ready and polls to reflect deployment changes.
Service overview and project/service cards expose visit links only for a live deployment.

`POST .../connection/reveal` (no body):

```
{environment_id, user, password, database, internal_url, external_url}
```

- Only for a service created as the database it is (`source.type` and `database_kind` cannot
  be changed by `PATCH`, so an app's own variables never become revealable): anything else is
  422.
- The current values of the database service's own credential variables (only the keys its
  engine generates, ARCHITECTURE §5; a value the user replaced is returned as it is now), the
  full internal URL (`<stable hostname>:<port>`) and, while external access is on and the host is known,
  the full external URL (`external_url`, else `""`; IPv6 hosts bracketed). `database` is `""`
  for MongoDB, `0` for Redis. libSQL: `password` is the auth token (`LIBSQL_AUTH_TOKEN`),
  `user` and `database` are `""`, and the URLs carry no credentials (`http://<host>:<port>`);
  the signing key is never revealed.
- `Cache-Control: no-store` (as every API response). Clients keep the values in memory only,
  for as long as they are shown (the web: component state, masked by default, dropped after
  5 minutes, on environment change and on leaving the page).
- Audit `database.credentials_revealed`, target `service:<id>`, meta `{environment_id,
  environment}`; never the values.
- Rate limit: 20 reveals per user per 5 minutes (sliding), then 429 `rate_limited` with
  `Retry-After`. 409 when the environment has no credentials yet (a preview where the database
  was never deployed). Another org's service is 404.

- No value is decrypted here (rule 3; values come only from `.../reveal`): `user` and
  `database` are the generated defaults (`app`/`app` for Postgres and MySQL, `default`/`0` for
  Redis, `root`/empty for MongoDB — its application database is stored in the encrypted
  `MONGO_INITDB_DATABASE` variable, so `internal.database` is empty and `url_template` carries
  `<MONGO_INITDB_DATABASE>` when present; `.../reveal` returns the real name — and empty for
  libSQL), `password_variable` names the database
  service's variable that holds the password (`POSTGRES_PASSWORD`, `MYSQL_PASSWORD`,
  `REDIS_PASSWORD`, `MONGO_INITDB_ROOT_PASSWORD`; for libSQL the auth token,
  `LIBSQL_AUTH_TOKEN`), and `url_template` is the connection URL with the literal placeholder
  `<password>` (e.g. `postgres://app:<password>@main-db:5432/app?sslmode=disable`; JSON escapes
  `<` and `>` as `\u003c`/`\u003e`). libSQL's URL has no credentials and no placeholder
  (`http://main-db:8080`; the token goes in the client's auth token option). `url_variable` is
  the URL variable linked services receive, `link_variables` all of them (`["LIBSQL_URL",
  "LIBSQL_AUTH_TOKEN"]` for libSQL, `[url_variable]` otherwise).
- `external.available` is false outside production (external access is production-only; the
  other fields are then empty). `requested_port` 0 means auto. `port` is the assigned host port
  while enabled, else 0. `host` is the node's admin-set `public_address` (`host_source:
  "admin"`), else the public IP its agent reported (`"node"`: `--public-ip`, interface or cloud
  metadata), else the panel's `--public-ip` unless loopback/unspecified (`"panel"`), else `""`
  (`host_source: ""`; the client explains how to set it) — all for `tls_issuer: "self_signed"`.
  For `tls_issuer: "platform"`, `host` is always `<org slug>-<service DNS label>.db.<base
  domain>` and `host_source` is `"platform"`, regardless of where the database is placed (it
  never depends on node placement, unlike the self-signed host). `url_template` is empty while
  disabled or while `host` is unknown. `allowlist_enforced` is `null`
  until the node has reported, `false` when its agent cannot enforce the allowlist. A nonempty
  allowlist requires enforcement before publication: on a node that reports it cannot enforce,
  the change is refused (409) and a running listener is left as it was (`enabled: false` closes
  it); a live rule write that fails stops the affected external container rather than claiming
  the list is active. `allowlist_error_code` says why (`not_root`,
  `docker_iptables_off`, `ipv6_failed`, `firewall_failed`) and `allowlist_error` is its fixed
  message; the node's raw error (iptables or Docker output) is only on the platform admins'
  `GET /nodes`. `open_to_all`: enabled with an empty list or `0.0.0.0/0` / `::/0`.
- `state`: `disabled`, `enabled`, or `closing` while a running container of the database still
  publishes a port the setting no longer has (access turned off, or moved to another port).
  `closing_ports` lists those ports: they are closed to every source right away (pushed to the
  node) and stay reserved on their node until a deployment without them has replaced the
  container, so no other database can be given them while the old container holds them (also
  when that redeploy fails). `legacy_plaintext_ports` are the closing ports a container from
  before TLS-only access still publishes in plaintext: they are not closed live (that container
  is the one internal clients use); the queued redeploy replaces it once the TLS proxy is live.
- `tls_hosts`: the hosts the certificate covers. Before the database is placed it covers the
  panel's host and every online worker's, so a certificate pinned before the first deployment
  stays valid wherever the database lands; the placement reissues only for a host it does not
  cover and says so in the deployment log.

`PUT .../external-access/ingress` (optional multi-ingress mode, ARCHITECTURE §14 "Multi-ingress"):

- Off by default; a database without it behaves exactly as before. With it on, the selected ingress
  nodes also listen on the database's external port (the same port, allowlist and platform
  certificate) and forward over the private network to the database, which keeps its own node's
  listener. The database's container, members and volumes are not touched.
- `tls_issuer` cannot be switched away from `"platform"` while it is on (409: turn multi-ingress
  off first). A database that is moved or whose port changes keeps its ingress nodes: the port is
  checked on all of them (409 `field: port`).
- DNS: the host keeps one A record. It points at the first selected node, in the order sent, that
  the node's agent reports as listening with its end-to-end check passing (TLS with the right
  certificate, the protocol's own negotiation, and a connection through to the database); with
  none, at the database's own node as before. This is a preference with failover, not load
  balancing: a client resolving the name before a change keeps the old node until its TTL (60 s)
  expires, which is why a deselected node keeps listening for 3 minutes.
- `ready` in the view is exactly that confirmation (a fresh report of the set last sent, `serving`
  for at least 20 s).

`PUT .../external-access` body and rules:

- `enabled` is required. `port`: 0 (auto, picked from 20000-29999; the current port is kept
  while it stays free) or 1024-65535, not reserved: 22, 80, 443, 3478, 7000, 7001, 8082, 8083,
  8085, 8090, 18080, 18081, 18082, 18083, 18090, 18091, 18443, 41641 (SSH, ingress, panel, Headscale
  and STUN, Traefik's API and metrics, the agent's edge proxy, development ports, the tailnet),
  the panel's `--http`/`--grpc` ports, the registry port, and 32768-60999 (Docker's ephemeral
  range, used for backend ports) → 422 `field: port`. A port already reserved on the database's
  node by another database (enabled there, or still published by a running container that is
  closing; any org) → 409 `field: port`, without saying whose. A database that has not been
  placed on a node reserves nothing: its port is checked when its first deployment places it
  (auto picks again, a custom port that is taken there fails the deployment with a clear
  message). The node's agent also refuses a port that one of its own listeners (edge proxy,
  Traefik) or any other host process already uses.
- `allow_cidrs`: at most 50 IPv4/IPv6 prefixes or single addresses (`/32`, `/128`), stored
  normalized (host bits cleared, sorted, duplicates removed, IPv4-mapped IPv6 unmapped); zones are
  refused; a bad entry is 422 `field: allow_cidrs[i]`. Absent keeps the saved list; an explicit
  empty list = every address (`open_to_all` and a warning); `0.0.0.0/0` is accepted only when sent. A list that includes
  Berth's internal ranges (the mesh `100.64.0.0/10`, `fd7a:115c:a1e0::/48`, or a node's backend
  address) is accepted with the warning `allowlist_internal_range`: those sources are the
  platform's nodes and their containers.
- External access is TLS-only. PostgreSQL, MySQL and Redis (any replica count) publish the
  port on a TLS-only listener of the database proxy (container port 6432, 3307, 6380), next to
  the plaintext listener internal clients keep (a replicated Redis whose nodes' agents forward it
  has no proxy: the agent dataplane of the external-port node serves the TLS port on the host); MongoDB and libSQL have none, so enabling them
  is 422 `field: enabled`. At panel startup, live legacy plaintext port holds are sent a close
  request and supported engines get a TLS redeploy; unsupported engines are disabled and
  redeployed without external publication. A failed or unreachable close remains unconfirmed
  until replacement; certificate metadata alone does not prove the running listener uses TLS. `tls`
  is optional and only `true` is accepted (`false` is 422); `tls`, `tls_supported` and
  `tls_required` are always equal. The certificate is issued while `enabled: false` once the
  public host is known (`tls_expires_at` null until then; placement may be required), so the
  allowlist and certificate can be prepared before exposure. Certificates are self-signed trust
  anchors limited by name constraints to the public host/IP, with the private key sealed at rest
  and delivered only over mTLS. Connection URL templates and revealed external URLs always select
  verified TLS. TLS terminates at PgBouncer, ProxySQL, HAProxy or, for a replicated Redis in forwarder mode, the
  node agent's dataplane; the hop to the database member
  stays plaintext inside the isolated environment network. Certificates are refreshed on
  config/redeploy when the host changes or expiry is within 30 days, without a periodic renewal
  scheduler; a public address change takes effect at the next deployment. Clients must download
  a changed certificate again. MySQL's `?tls=berth` is specific to a registered
  go-sql-driver/mysql TLS config with the downloaded CA and matching ServerName; MySQL CLI uses
  `--ssl-mode=VERIFY_IDENTITY --ssl-ca=ca.pem` with the shown public host.
- `tls_issuer`: `"self_signed"` (default; old rows with no value are this) or `"platform"`.
  Absent in the request keeps the saved value; switching it counts as a TLS change and queues a
  redeploy like turning TLS on or off does. Choosing `"platform"` is checked whether or not
  `enabled` is true yet (its host is prepared ahead of exposure, like the self-signed
  certificate is), and each missing requirement is its own `422 invalid`, field `tls_issuer`:
  no platform base domain configured, the organization's slug is the reserved `"db"` (a legacy
  organization must be renamed first), no platform default DNS provider set, or the database's
  engine has no external TLS listener at all (MongoDB, libSQL). A fifth requirement — the
  platform's own `*.db.<base domain>` wildcard certificate must already be issued — is
  `409 certificate_pending` instead, field `tls_issuer`; its message says whether the
  certificate is not enabled, still being issued or failed, and that nothing was saved. The
  connection view's `external.platform_certificate` (`{enabled, status, reason}`, same values
  as `db_certificate` below, without `error`) lets the client show that before saving. Once accepted,
  the connection URL gets the platform certificate's client parameters instead of the
  self-signed ones: PostgreSQL `sslmode=verify-full` with no `sslrootcert` (the platform
  certificate is publicly trusted), MySQL `?tls=true`, Redis `rediss://`. `tls_hosts` is the
  single platform hostname. Switching back to `"self_signed"` restores the self-signed
  certificate (reissued if needed) and `ca.pem` downloads again.
- Response `{connection, redeploy: {queued, deployment_id?}, allowlist_applied, warnings:
  [{code, message}]}`. Turning access on or off, or changing the port, while the database has an
  instance or a live deployment in production queues a deployment (`trigger: config`, recreate:
  the database is down briefly). An allowlist-only change is sent to the running node and
  applied without a restart (`allowlist_applied: true`); when the node cannot be reached a
  redeploy is queued instead. A port that is turned off or moved is closed on the running
  container at once (`state: closing`, above). Turning access back on while the old container
  still has a proven TLS listener reopens it there with the current list. For a port the agent
  dataplane serves (no container holds it) the change goes out with the node's east-west set:
  `allowlist_applied` reports whether it reached the node (on failure a redeploy is queued), and
  turning it off or moving it removes the listener at once, with no `closing` state. A legacy plaintext
  hold stays closing and queues replacement even if its host port matches the requested port;
  publications without hold metadata require replacement instead of a live reopen. Warning codes: `redeploy_queued`,
  `not_deployed` (the port opens on the first deployment), `open_to_all`,
  `allowlist_internal_range`, `allowlist_not_enforced`, `closing` (the old port is closed and
  stays reserved until replaced), `closing_not_applied` (the node could not be told; the port
  closes when the container is replaced), `redeploy_unavailable` (no orchestrator attached).
- Audit `database.external_access`, target `service:<id>`, meta `{enabled, port,
  requested_port, allow_cidrs, redeploy, allowlist_applied, closing_ports, tls_issuer}`
  (`closing_ports`: how many). Never credentials.
- Security: the published port accepts only TLS; an IP allowlist additionally limits who can
  connect. The cloud security group must also allow the port, and so must a host firewall such
  as firewalld on an ingress node that serves it from the agent (multi-ingress, below): Berth
  never edits one.

**Compose mapping.** Parsed with compose-go; no file is ever read (`env_file`, `include`,
`extends.file` and `secrets` are reported, not followed; `configs` take only inline `content:`) and `${VAR}` interpolation sees no
process environment (unset variables become empty and are reported).

- `image`, or `build` when `repo_url` is given (git service; `build.context` → `subdir`,
  `build.dockerfile` → `dockerfile_path`). Build-only services without `repo_url` are rejected.
  Image wins when both are set.
- `ports`: the first TCP container port becomes the service port and makes it public; host ports
  are never published and are reported. Every further distinct TCP container port, and every
  `expose` entry, becomes an `extra_ports` entry: an internal port reachable by the other
  services of the environment through the service name (forwarded across nodes), at most 4. `expose`
  alone gives an internal service port. UDP and SCTP entries (`53/udp`) in `ports` or `expose`
  are reported and dropped: between services only TCP is forwarded. A port that is a direct public
  port as well cannot also be an extra port (see "Public TCP/UDP port exposure").
- `x-berth-public-ports: ["2222/tcp", "53/udp"]` on a service names container ports (`tcp` is the
  default protocol, at most 8) to publish on the node as public TCP/UDP ports, in direct mode: the
  same rows `PUT .../public-ports` creates, with host ports allocated like that API allocates them
  (auto range, quota `max_public_ports` checked, 422 otherwise). The service needs one replica and
  must not be `x-berth-kind: grpc`; a TCP port listed here cannot also be in `expose` or a second
  `ports` entry (422), a UDP port may. The import and template install results carry
  `public_ports: [{service, container_port, protocol, host_port, mode}]` (a dry run lists the
  requested `container_port`/`protocol` under `planned[].public_ports`). The host port is kept at the
  first deploy unless another service holds it on the node chosen then; read the public-ports API for
  the live value. The node's cloud firewall must still allow it. Edit rules, allowlists or switch to
  forwarded mode afterwards with `PUT .../public-ports`.
- Any other `x-berth-*` key on a service is reported (naming it and the known ones: `x-berth-kind`,
  `x-berth-otel`, `x-berth-public-ports`) and ignored.
- `environment`: every value becomes an encrypted variable of that service in production.
  Lowercase keys are accepted (some images need them, e.g. Ghost's `database__client`).
- `command` and `entrypoint` are kept as argv lists (a string `entrypoint` is split by
  compose-go; there is no shell). `entrypoint` replaces the image's entrypoint and `command` is
  its arguments; the image's default command is not used then, as in Compose. An empty
  `entrypoint: []` (clearing the image's) is not supported and is reported.
- `x-berth-kind: grpc` on a service sets its `kind` to `grpc` (native gRPC through the ingress:
  HTTP/2 with TLS at the ingress, h2c to the container, `grpc.health.v1` checks); `http` is the
  default. Any other value is a 422. A compose `healthcheck` URL path is dropped for a grpc service
  (reported), since grpc services are not checked with a path. The service needs a port
  (`ports` or `expose`). Templates declare it in their `compose` document the same way.
- `configs` with inline `content:` become the service's config files (see "Config files"
  under Variables): the short form puts the file at `/<name>` and the long form takes `target`,
  `mode` (default `0444`), `uid` and `gid`. `${VAR}` in `content` is interpolated like the rest
  of the file; write a literal `$` as `$$`. `file:`, `external:` and `environment:` sources are
  refused (Berth reads no host files and no import-time environment): paste the content inline.
- `user` (`uid[:gid]` or `name[:group]`) becomes the service's `user`: the container runs as it
  instead of the image's `USER`. Any other form is rejected. Use it for an image that runs as
  root by default but whose data directory needs another owner, or `user: "0"` to run an image
  whose `USER` cannot write a new volume as root (root in the container holds no host
  privilege). A **new, empty** named volume whose root is owned by root is handed to the
  container's user (the image's `USER` or this one) before the first start; a volume that
  already existed, has content, or is owned by anyone else is never touched (ARCHITECTURE §17).
- `healthcheck`: a `curl`/`wget` of `http://localhost:<service port>/path` becomes the HTTP
  health path; anything else becomes the TCP check. `interval`, `timeout`, `start_period` map.
- `depends_on` only orders creation; Berth deploys services independently.
- Named volumes only; bind mounts and host paths reject the service, and so does a volume mounted
  at or under a system directory (same rule as `mount_path` under Services: the message names
  the directories). A named volume several services mount is **shared** (`volumes[].from_service`
  under Services): services linked by shared volumes form a group, and its owner is the first
  of them in creation order (a service another one `depends_on` comes first, then by name) that
  mounts every volume the group shares; the others mount the owner's volumes and get the
  `from_service` entries once the owner has an id. A `volumes` warning on the owner says so
  (`volume uploads is shared: web owns it and worker mounts it; they run on web's node, one
  replica each; on gVisor nodes each service keeps its own file locks, so only one service may
  open a SQLite or other embedded database on a shared volume`). A group in which no service
  mounts all of its shared volumes is a 422.
  Anonymous volumes stay per service. Templates get the same through their compose document.
  Services with volumes are stateful (recreate strategy, one replica); turn on `volume_overlap`
  afterwards for zero-downtime deploys when the app tolerates two copies on the same volumes.
- `deploy.replicas` / `scale`, `deploy.resources.limits` (`cpus`, `memory`), `cpus`,
  `mem_limit`, `stop_grace_period` (without it, 30 s for a service with a volume, else 10 s).
- `environment` names may contain dots and dashes (`discovery.type`); a dotted name cannot be
  referenced as `${KEY}` in compose interpolation. Other names that do not match
  `^[A-Za-z_][A-Za-z0-9_.-]*$` are dropped with a warning.
- Every other key is a warning naming the key and why: `privileged`, `cap_add`, `devices`,
  `network_mode`, `networks`, `pid`, `ipc`, `extra_hosts`, `secrets`, `restart`,
  `labels`, `sysctls`, `ulimits`, `security_opt`, ... Unknown keys that are not valid
  compose are a 422.
- Services retain compatibility aliases by service slug: a compose name that is not a valid slug
  (`my_db`) is renamed (`my-db`) with a warning.

**Database services.** Kinds and pinned images: `postgres` 17 (`postgres:17.11-alpine`),
`mysql` 8.4 (`mysql:8.4.13`), `redis` 7 (`redis:7.4.11-alpine`), `mongodb` 8 (`mongo:8.0.34`),
`libsql` 0.24 (`ghcr.io/tursodatabase/libsql-server:v0.24.33`, Turso's open-source `sqld`).
Always stateful, one replica, recreate, one named volume `data`, TCP health check (libSQL: HTTP
`GET /health` on port 8080, which needs no token), never public and never a domain
(create/patch force it, `POST .../domains` is 422). Credentials are random
per environment (previews get their own the first time they deploy the database) and stored as
variables of the database service (`POSTGRES_USER/PASSWORD/DB`, `MYSQL_ROOT_PASSWORD`,
`MYSQL_USER/PASSWORD/DATABASE`, `REDIS_PASSWORD`, `MONGO_INITDB_ROOT_USERNAME/PASSWORD`, plus `MONGO_INITDB_DATABASE` on a MongoDB created
with an application database).
A Redis or Valkey database created since v0.5.29 also has `REDIS_MAXMEMORY=auto`: its data may use
(memory limit − 76 MB) / 2 on a node with gVisor (90 MB of 256 MB), because an append-only-file
rewrite or a backup can need the data's memory twice there, and (memory limit − 40 MB) × 2/3 without
gVisor (144 MB of 256 MB). At the limit Redis answers writes with an `OOM` error and
keeps the data, instead of being killed. Set a number of MB, or `0` for no limit, and redeploy. Older
databases have no such variable and no limit; add it to get one, after checking that `used_memory`
(`INFO memory`) is below it.
A `MYSQL_ROOT_PASSWORD` you write yourself may have at most 32 characters (a replica logs in to its
primary with it, and MySQL refuses a longer replication password); a longer one is a 422 with a
field error on `value`.
Linked services get `POSTGRES_URL` / `MYSQL_URL` / `REDIS_URL` / `MONGODB_URL` with the database's
stable service/environment hostname as host (e.g. `postgres://app:…@svc-<id>.env-<id>.berth.internal:5432/app?sslmode=disable`).
A MongoDB created with an application database has `MONGODB_URL`
`mongodb://root:…@host:27017/app?authSource=admin&replicaSet=rs0`, and a template's
`${PREFIX_NAME}` is `app`. One created before that has no `MONGO_INITDB_DATABASE` variable and
keeps its URL exactly (`…:27017/?authSource=admin&replicaSet=rs0`, so a client without a
database name uses MongoDB's `test`); to give it a name, set `MONGO_INITDB_DATABASE` on the
database service yourself (only that service's own variable counts, never an environment-wide one of the same name; it changes the URL the next deployment hands out, so only do that
when the applications can use the new database; existing data stays in the database it was
written to). `GET .../connection` does not print the application database (the name is the encrypted variable): its `internal.database` is empty and `url_template` carries `<MONGO_INITDB_DATABASE>`; the reveal endpoint returns the real name. A restored MongoDB keeps the source's naming (a source without the variable restores without it). The user stays `root` (a restricted per-application user is not created). Changing a password
variable later does not change the password inside an initialised database.

**libSQL.** sqld authenticates clients with JWTs (EdDSA). Per environment Berth generates an
Ed25519 key pair and stores on the database service `SQLD_AUTH_JWT_KEY` (the public key,
base64url), `SQLD_NODE=standalone` (no gRPC replication listener) and `LIBSQL_AUTH_TOKEN` (a
full-access token, claims `{"a": "rw", "iat"}`, no expiry). The private key is never a
variable: it is sealed with the org key (`database_signing_keys`, purpose `database-key`) and
used by the panel to mint tokens, today the read-only token of each backup. A deployment puts a
deleted `SQLD_AUTH_JWT_KEY` or `SQLD_NODE` back from the stored key (without the public key sqld
would accept every client) and fails when there is nothing to restore from. Linked services get
`LIBSQL_URL=http://<stable hostname>:8080` and `LIBSQL_AUTH_TOKEN`; with `@libsql/client`:
`createClient({url: process.env.LIBSQL_URL, authToken: process.env.LIBSQL_AUTH_TOKEN})`. Use
`http://` (or `ws://`): the clients read `libsql://` as TLS, which this server does not have
(`libsql://host:port?tls=0` also works). Replacing `LIBSQL_AUTH_TOKEN` with a token signed by
another key locks the apps out; the server only trusts `SQLD_AUTH_JWT_KEY`.

**Backups.** The panel sends `RunBackup` to the node that runs the database instance; the agent
runs the dump in the container through the Docker exec API (argv only, credentials in the exec
environment, or a 0600 file for mongodump) and streams it gzip'ed to S3 as a multipart upload:
`pg_dump --clean --if-exists`, `mysqldump --single-transaction`, `redis-cli --rdb -`,
`mongodump --archive`. libSQL's image has no dump tool: the agent sends `GET /dump` (sqld's SQL
dump of the whole database in one transaction) to the container's backend port binding, which
it reads from the managed container itself (never an address from the panel), with a read-only
token the panel minted for that backup (`{"a": "ro"}`, expires after 7 h); a dump that does not
end with `COMMIT;` counts as failed. Object key
`[<prefix>/]<org>/<service>/<environment>/<RFC 3339 with nanoseconds>.<sql|rdb|archive>.gz`.
**Backup schedules.** New databases default to off (`backup_hour: -1`). An operator can
explicitly set `--backup-hour` (0–23 UTC) for new databases in organizations with a configured
backup target. The create body's `backup_schedule` overrides `backup_hour`, which overrides
the operator default. Enabling without a target fails validation before creation. A disabled
schedule can still store preferences. Adding storage does not enable disabled schedules.
Removing storage keeps existing schedules but prevents backups until storage is restored.
Schedule previews and next-run times describe the plan. Check backup history for successful runs.

`{enabled, frequency, every_hours?, hour, minute, weekdays?, month_day?,
cron?, timezone, retention: {keep_last?, keep_for?, unit?}}`; only the fields of the frequency
are kept (the rest are dropped):

| frequency | fields | runs |
|---|---|---|
| `hourly` | `every_hours` 1, 2, 3, 4, 6, 8 or 12; `minute` 0-59 | at that minute of hours 0, N, 2N, ... |
| `daily` | `hour` 0-23, `minute` | every day |
| `weekly` | `weekdays` [0 (Sunday) - 6], `hour`, `minute` | on those days |
| `monthly` | `month_day` 1-28 or -1 (the last day of the month), `hour`, `minute` | once a month |
| `cron` | `cron`: 5 fields or a macro (`@daily`, ...) | at most once an hour (more often is 422) |

`timezone` is an IANA zone (default `UTC`); times are wall-clock times there, so a schedule
keeps its local time across DST changes. A time skipped by a spring-forward change runs when
the gap ends; a repeated one (fall back) runs once, at the first of the two instants (the
earlier offset). Views carry `next_runs` (the next 5, RFC 3339
in the schedule's zone; empty when disabled) and `default_timezone` (the panel's `$TZ`, else
`UTC`), which new schedules preselect. The scheduler checks every minute and starts a backup
when the latest run time of the current day (in the schedule's zone) has passed and no scheduled
backup of the database started since; a run missed while the panel was down is caught up the
same day. Errors are 422 with `field: schedule.<field>`. Rows stored before schedules existed
are read as daily at their hour in UTC; a stored spec that no longer validates (say a zone
missing from the panel's tzdata) falls back the same way and logs a warning. `hour` in responses and `backup_hour` in views are the
legacy view: -1 when disabled, else the schedule's hour.

`retention` replaces the target's `retention_days` for that database: `keep_last` 1-1000 (the
newest N backups of each environment; failed and running ones do not count), or `keep_for` with `unit` `days` (1-3650), `weeks`
(1-520) or `months` (1-120; a month before March 31 is February 28). Neither: `retention_days`.

After each successful backup, objects of that service and environment beyond the retention
(by default older than `retention_days`) are deleted (only keys directly under that environment's prefix ending in
`.gz`; for production also keys written before the environment was part of the key,
`<org>/<service>/<time>.gz`) and their records become `expired`. The panel's own S3 client
(retention) re-checks the resolved address on every connection, uses no proxy and follows no
redirects. A backup whose upload failed to connect (DNS, TCP, TLS) records the error
`storage_unreachable: backup storage is not reachable`; the details stay in the panel log. S3
API errors (for example AccessDenied) are shown as is.
A failed backup sends a `backup.failed` notification. A scheduled run that fails is tried again, three
times in all, 10 minutes apart. To restore by hand:

| Kind | Restore |
|---|---|
| postgres | `gunzip -c backup.sql.gz \| docker exec -i -e PGPASSWORD <container> psql -U app -d app` |
| mysql | `gunzip -c backup.sql.gz \| docker exec -i -e MYSQL_PWD <container> mysql -u root` |
| redis | stop the service, put the gunzipped file into the `data` volume as `dump.rdb` (with `appendonly` off for that start), start it |
| mongodb | `gunzip backup.archive.gz`, `docker cp` it into the container, `mongorestore --archive=<file> --drop --nsExclude="admin.system.*" -u root --authenticationDatabase admin` |
| libsql | into an empty database (a new libSQL service, or after dropping the tables), as one Hrana `sequence`: `gunzip -c backup.sql.gz \| jq -Rs '{requests: [{type: "sequence", sql: .}, {type: "close"}]}' \| curl -fsS -H "Authorization: Bearer $LIBSQL_AUTH_TOKEN" --data-binary @- "$LIBSQL_URL/v2/pipeline"` (the URL and token of that database, from a linked service) |

**Point-in-time recovery (PostgreSQL).** Design: docs/proposals/database-pitr.md; the
mechanism: ARCHITECTURE "Database point-in-time recovery". The operator workflow:

1. `PUT /orgs/{org}/backup-target` (once per org: PITR stores its archive in the same bucket,
   under `<org>/<service>/<environment>/pitr/`).
2. `PUT /orgs/{org}/services/{service}/pitr` `{"window_days": 7}`. The view turns `streaming`;
   the first base backup is `bases[0]` (`running`, then `succeeded`). From the end of that
   backup on, `ranges` has a range that reaches up to `recoverable_until` (one to two minutes behind now: the archiver uploads the unfinished segment every 60 s and reports every 60 s; 90-150 s measured on real hosts).
3. Later, after a bad migration: `POST .../pitr/restore` `{"target_time": "2026-11-24T03:34:56Z",
   "name": "shop-db-before-bug"}`. Poll `GET .../pitr/restores/{id}`: `preparing` (the node builds
   the volume from the base backup and WAL in the bucket), `deploying`, `replaying` (with
   `replayed_until`), `finalizing`, then `succeeded`. The new database is an ordinary service of
   the project: read its connection from `GET .../services/{new_service_id}/connection`,
   check the data, then point the application at it (link it, or change the variables) and delete
   the old one yourself when you are sure. A failed restore keeps its new service (its logs are
   the evidence) and says why; delete it and try again.

Details. The archive is continuous WAL (16 MB segments, the unfinished one every 60 s) plus a
base backup per day (`pg_basebackup`, tar, in the database container; on a replica when there
is one). `window_days` is how far back a restore can reach: retention keeps the newest base
backup that started before the window opens and everything after it. A **gap** (the archiver
was down longer than the primary may keep WAL, `max_slot_wal_keep_size` 4 GB; a failover onto a
server that no longer has the WAL) makes the times inside it unrestorable; the next base
backup, taken at once, starts the next range, and the database owner is notified
(`database.pitr_lag`, as is an archive that lags 15 minutes or stops reporting; it resolves
when the archive is healthy again). The roles other than the service's own keep the source's
passwords in the restored database; it is a copy, reachable only through the new service.
Restore reads all WAL stored since the base backup it starts from, so a restore takes about
the time to download one day of WAL. Only production environments, and only PostgreSQL
15 to 18 on the platform image (the image needs `pg_basebackup`), are covered; MySQL and MongoDB
are not (see the proposal). Backups and the archive are not encrypted (a separate item).
Audit actions: `database.pitr.enable`, `.disable`, `.base_backup`, `.restore`.

**Control-plane recovery.** The operator CLI can create and restore encrypted archives of
the panel database, master key, CA and other allowed recovery material, with optional
scheduled S3 backups. This is separate from the tenant database dump APIs above; no HTTP
endpoint returns the panel's recovery keys. Restore validates the archive and key material
into a new data directory. Service volumes, project Valkey data, agent receipts and registry
image blobs need separate backups. See [Recovery](RECOVERY.md) for the full procedure and
coverage.

**Volumes.** A service volume's `name` is a label. The Docker volume is
`berth-<org id>-<service id>-<environment id>-<name>`, so services, environments (previews) and
orgs never share data. Volumes created before this naming (P0/P1 dev installs) are not migrated;
they stay on the node unused.

**Quotas**: org fields of 0 inherit the effective platform default. A positive org limit wins,
then a positive `DefaultQuotas` field. Otherwise service/preview defaults are 50/10 (the panel's
`--max-previews` overrides the preview default), and CPU/memory defaults are the sum of online,
eligible workers' reported capacities after reserving 10% of each resource on each node
(rounded up to a millicore/MiB). CPU placement enforces requests against this budget; memory
reservations are a planning budget. Neither is a measurement of operating-system consumption. With no eligible workers
with known capacity, the inherited CPU/memory limits are zero, not an arbitrary hardware
fallback. A positive explicit org/platform quota is never rewritten when nodes change.

`GET /orgs/{org}/quota` returns `limits` and `defaults` with the four `max_*` fields,
`usage: {services, memory_mb, memory_request_mb, cpu_milli, cpu_request_milli, previews}`, `cpu_accounting`, `memory_use` and `capacity`. The latter includes only
`at`, `hardware`, `reserved`, `allocatable`, `eligible_nodes`, `unknown_nodes`, `planning`, `planning_nodes`, `reserve_percent`,
and the eligible workers' measured `memory_used_mb` / `memory_free_mb` (platform admins only; null for
others and when a worker has not reported);
it exposes neither node identities nor other orgs' allocations. The UI uses this response,
not its own fallback constants. Quota resource usage is the configured footprint: all services'
`max(1, replicas)` × per-instance values, regardless of running state (CPU requests for inherited
physical budgets, CPU limits for explicit quotas; memory reservations); hidden platform-managed
services are excluded consistently in API and background checks. Previews include all
non-deleted previews, including sleeping and pending ones. These are not real-time metrics.
`memory_use: {used_mb, instances, reported}` is: what the org's live instances use according to
their nodes' last heartbeats (a partial sum while `reported` is below `instances`). It never
decides a quota check.

The admin node resource view estimates allocations from starting/healthy/draining instances
and immutable instance resource snapshots (legacy rows use current service configuration),
including all orgs and preview instances. CPU allocation counts requests; `cpu_limit_milli`
separately reports the sum of limits. During a rollout both old and new instances count. This differs deliberately from
the org's configured footprint; legacy fallback remains an estimate. Estimated
available capacity is `max(allocatable - allocated, 0)` per eligible node; it is not measured
free memory/CPU or a guarantee that a particular placement fits. No service names, IDs, or
secrets are included. The existing metrics endpoints remain the source of real-time samples.

Checks on service create/update, database create, compose/template import (all new services
at once), and deployment queueing use the same backend resolver as the quota endpoint.
Violations are 429 `quota_exceeded` with the numbers in `message`. Capacity lookup failures
are errors, never a silent return to fixed 32 GiB/32 CPU limits.

A memory budget inherited from worker capacity only advises: reservations are not use and
placement does not admit by memory, so going over it never fails a write or a deployment. The
request succeeds and, on mutating requests, the response carries `Berth-Warnings`: a JSON array
of English sentences with the configured total, the budget and, when every planning worker has
a heartbeat sample from the last 5 minutes, their measured free memory (total minus used); a
change adding more than that free memory says containers may be OOM-killed. A positive explicit
org or platform memory quota still refuses with 429 `quota_exceeded`, as do CPU, service and
preview limits.

## Notifications (P2)

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/notifications` | `{language: zh\|en, items: [{id, kind, target?, secret_last4?, events, project_ids?, format, created_at, updated_at}]}` |
| GET | `/orgs/{org}/notifications/telegram-preview?sample=&lang=&scheme=` | An example Telegram widget card as an HTML document for an `<iframe sandbox="allow-scripts">`: the built-in template with sample data. `sample`: `deploying`, `live`, `failed`, `firing`, `resolved`; `lang`: `zh` or `en`; `scheme`: `light` or `dark`. Its own CSP (`default-src 'none'`, inline script and style only, `sandbox allow-scripts`, `frame-ancestors 'self'`); it posts `{berthWidgetHeight}` to the parent. No tenant data |
| PUT | `/orgs/{org}/notifications` | owner: `{language?, items: [{id?, kind, target?, url?, signing_secret?, bot_token?, routing_key?, events: [...], project_ids?: [...], format?}]}` replaces the list. `kind`: `webhook`, `slack`, `telegram`, `email`, `discord`, `feishu`, `dingtalk`, `wecom`, `honk`, `pagerduty`. `project_ids` optionally scopes delivery to specific projects (empty = all projects). Secrets are write-only: on an existing channel (same `id`) an omitted secret keeps its value. `format` is `text` (default) or `widget` (telegram and honk); omitted on an existing channel it keeps the stored value. At most 20 channels |
| POST | `/orgs/{org}/notifications/{channel}/test` | owner: `{event, state?, format?}` sends one made-up event to a saved channel right away, to check that it works; see "Test sends" below. → `{ok, subscribed, delivered_as?, fallback?, detail?, error?}` |

| Kind | Fields |
|---|---|
| `webhook` | `url` (secret), `signing_secret` (≥ 16 chars, secret). `POST` JSON `{event, org_id, project, service, service_id, environment, deployment_id, node, hostname, title, message, at, test?}` with headers `X-Berth-Event`, `X-Berth-Timestamp` (unix seconds) and `X-Berth-Signature: sha256=<hex HMAC-SHA256(signing_secret, "<timestamp>.<body>")>` |
| `slack` | `url`: the incoming webhook URL (secret, https) |
| `telegram` | `bot_token` (secret), `target`: numeric chat id or `@channel`. `format: "widget"` sends private chats (a positive numeric `target`) a built-in [Telegram widget](https://core.telegram.org/bots/widgets) card through `sendWidget`; see below |
| `email` | `target`: one address; uses enabled platform mail settings (Resend or SMTP) first, otherwise the panel's legacy SMTP relay (`--smtp-host`, `--smtp-port`, `--smtp-user`, `--smtp-from`, password in `BERTH_SMTP_PASSWORD`); not available without it |
| `discord` | `url` (secret): the channel webhook URL, `https://discord.com/api/webhooks/{id}/{token}` (also `discordapp.com`, `canary.`/`ptb.discord.com`, `/api/v{n}/webhooks/...`, `?thread_id=`). Sent as one embed (title ≤ 256, description ≤ 4096 characters, colored by severity) with mentions disabled |
| `feishu` | `url` (secret): custom bot webhook `https://open.feishu.cn/open-apis/bot/v2/hook/{token}` or `https://open.larksuite.com/...`; optional `signing_secret` (secret): adds `timestamp` (unix seconds) and `sign = base64(HMAC-SHA256(key="<timestamp>\n<secret>", msg=""))`. Sent as an interactive card; a non-zero `code` in the answer is a failure |
| `dingtalk` | `url` (secret): robot webhook `https://oapi.dingtalk.com/robot/send?access_token={token}`; optional `signing_secret` (secret, `SEC...`): adds query `timestamp` (unix ms) and `sign = urlencode(base64(HMAC-SHA256(secret, "<timestamp>\n<secret>")))`. Sent as markdown; a non-zero `errcode` is a failure |
| `wecom` | `url` (secret): WeCom group bot webhook `https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key={key}`. Sent as markdown (≤ 4096 bytes); a non-zero `errcode` is a failure |
| `honk` | `bot_token` (secret): the Honk bot token `<id>:<secret>`; `target` optional: a gateway origin (https, no path) overriding the default `https://honk.evumi.dev`. Sent to `{gateway}/bot{token}/sendMessage`. `format: widget` adds a card (`html` + `data`) and uses the subject's id (`deployment:{id}`, `incident:{id}`) as the Honk message `id`, so a later state replaces the earlier message |
| `pagerduty` | `routing_key` (secret): PagerDuty Events API v2 integration routing key; maps alert firing/resolved transitions to `trigger` / `resolve` with stable `dedup_key` |

Test sends: `event` is any subscribable event kind (the channel need not subscribe to it;
`subscribed` says whether it does). `state` is `firing` (default), `reminder` or `resolved`, for
alert events only. `format` (`text` or `widget`, telegram only) overrides the channel's format for
this send, so both can be tried. The sample names example objects (`example-project /
example-service`, `production`, `dep_example`, `inc_example`), its title starts with `[Test]` /
`[测试]`, a widget card's sub line starts with `Test ·` / `测试 ·`, and notification templates
apply as they would to a real event. It is one attempt with a 20 s limit (template included) and
no retries; a Telegram card is sent fresh and never recorded or edited, without the panel link.
Webhooks get `"test": true` and an `X-Berth-Test: 1` header. A delivery failure is
`200 {ok: false, error}`. `error` keeps the target's own answer (HTTP status, a chat platform's
code and message, Telegram's description) with the channel's URL, tokens and signing secret
scrubbed; network failures become a fixed phrase (timeout, private address refused, host does not
resolve, connection refused, TLS failure, unreachable) so a test never shows the addresses the
panel resolves; email failures say only that the panel log has the reason (they describe the
operator's mail relay). For Telegram, `delivered_as` is `text` or `widget`, and `fallback` says
why a widget went out as text: `private_only` (a group, channel or `@name`) or `widget_refused`
(Telegram refused it; `detail` is its answer). A channel id of another org is 404. Invalid input
is 422 before any budget is spent; then six tests per minute per channel and per user, both
checked before either is charged (429 with `Retry-After`). Audited as `notifications.test` with
the event, state, format and outcome.

Chat platform URLs must be https on the platform's own host (no other host, port, credentials or
fragment), so a channel cannot point the panel at another address. Their `secret_last4` is the
end of the URL. An omitted `signing_secret` keeps the stored one; `""` removes it. Platform error
codes for rate limits (Feishu 11232, DingTalk 130101, WeCom 45009, and -1 "busy") are retried like
429; other non-zero codes are permanent.

Telegram widget cards: the panel sends one fixed, built-in HTML template (no tenant HTML or
script) with the event as JSON `public_data` (≤ 1024 bytes: tone, badge, headline, rows, a
percentage meter, the scrubbed reason, and an https panel link when the panel URL is https). The
caption is the same title and message a text channel gets (including notification template
output), cut to 1024 characters; it is what push notifications and apps without widget support
show. Groups, channels and `@name` targets get the text message silently, and so does a private
chat when Telegram refuses the widget with a non-retryable status. Retryable failures are
retried as a widget.

Cards are edited in place while their subject changes. A deployment's card is sent quietly
(`disable_notification`) when the run starts working ("Deploying"), then edited to live, failed,
cancelled or interrupted (failed by restart recovery); an alert incident's card is sent when it
fires, then edited for reminders, the resolution, or "closed" when the incident ends because its
rule was turned off or its target removed. The start card exists only for widget channels
subscribed to `deployment.live` or `deployment.failed` (or to every event), and is not retried
after a failed send (the finish posts a card instead). Start, cancelled, interrupted and closed
notices are not subscribable events and never reach other channels, webhooks or notification
templates. A card is settled even when the channel does not subscribe to the outcome (a
failures-only channel's card still turns live); such an outcome only edits the card. Notices
of a subject that already settled are dropped. Edits do not notify, so live and resolved only
update the card, while failed and reminders (when subscribed) also send a one-line reply to it. The card's message id is kept per channel and subject for 30 days (ids only); a card that
can no longer be edited (deleted, too old) is replaced by a new one, which later states edit.

Events (`events` empty = all 42): `deployment.failed`, `deployment.live`, `deployment.release_control`
(a production release met its release policy, see "Release controls"; the phase is one of
awaiting approval, approved, rejected, timed out, overridden by an owner, or a push not deployed
because of a freeze; webhook bodies carry it as `phase`: `awaiting`, `approved`, `rejected`,
`expired`, `override`, `frozen`), `release.approval_requested`, `release.approved`,
`release.rejected`, `certificate.expiring`
(14 days before expiry), `certificate.failed`, `git.token_expiring` (a GitLab or Gitea
connection's token is within 14 days or 3 days of expiry, or has expired; see "GitLab and Gitea
connections"), `node.offline` (to the platform admins' org and
every org with instances on the node), `backup.failed`, `database.pitr_lag`, and the alert rule events below
(`container.crash_loop`, `container.oom`, `service.health_failing`, `service.http_errors`,
`service.cpu_high`, `service.memory_high`, `service.autoscale_blocked`, `service.autoscale_at_max`,
`node.disk_high`, `node.unreachable`, `node.flapping`, `service.edge_no_backend`, `service.waf_ban`, `uptime.down`, `service.otel_error_rate`, `service.otel_p95_latency`,
`service.otel_dropped`, `service.error_new`, `service.error_spike`,
`storage.member_offline`, `storage.no_quorum`, `storage.no_leader`,
`storage.repair_unrecoverable`, `storage.disk_low`, `storage.amplification`,
`mesh.control_down`, `mesh.version_conflict`, `mesh.cert_expiring`, `mesh.api_key_expiring`,
`mesh.upgrade_failed`). An alert event
is sent when its incident starts, when it resolves and, with `repeat_seconds`, as a reminder
while it keeps firing; webhook bodies then also carry `state` (`firing`, `resolved`,
`reminder`), `incident_id`, `rule_id`, `value` and `threshold`. The `mesh.*` events name the nodes
concerned in `node` (comma-separated); `mesh.cert_expiring` and `mesh.api_key_expiring` carry `days`
(whole days left) and, once past, `phase` `expired`, and the certificate's name is `hostname`. An acknowledged incident sends no
reminder; when new events reopen it, `firing` is sent again with the same `incident_id`
(PagerDuty gets a new alert, `dedup_key` `<incident_id>:<n>`, because it pages nobody for a repeated
trigger; the recovery resolves all of them).
Messages are plain sentences in the org's language (`zh` default) built from names and ids; they
never contain variable values (failure reasons are the already redacted deployment or backup
errors). Delivery retries 3 times with backoff on network errors, 429 and 5xx; redirects are not
followed, and targets that resolve to loopback, private, link-local or CGNAT addresses are
refused unless the panel runs with `--notify-allow-private`.

## Alerts and uptime monitors

Alert rules watch services, nodes and uptime monitors and notify the channels above. Every org
has one built-in rule per kind (`builtin: true`: editable, can be disabled, cannot be deleted),
created on first use for new and existing orgs. Overrides narrow a kind to a project, a service,
or a service in one environment; for a target the most specific rule decides (service and
environment, service, project, org), including a disabled one. Org and project rules watch
production environments only; a preview environment is watched only by a rule that names it.
Viewers read; owners change rules; members and owners manage monitors.

| kind | event | threshold | `window_seconds` | default |
|---|---|---|---|---|
| `crash_loop` | `container.crash_loop` | exits (not stops) of the service's instances, 1–100 (3) | 60–3600 (300) | on |
| `oom` | `container.oom` | – (any out-of-memory kill) | 60–86400 (600): quiet time before it resolves | on |
| `health_check` | `service.health_failing` | – | 60–7200 (180): an instance failing runtime health checks this long | on |
| `edge_no_backend` | `service.edge_no_backend` | – (an ingress node has no usable backend for the service while the panel sees healthy instances; `value` is the seconds it lasted) | 15–3600 (30), multiples of 15 | on |
| `uptime` | `uptime.down` | – (the monitor's `failures_before_alert` consecutive failures) | – | on |
| `http_5xx` | `service.http_errors` | percent of 5xx responses at the ingress, 0.1–100 (5); needs `min_requests` (1–1000000, 100) in the window | 60–3600 (300) | off |
| `waf_ban` | `service.waf_ban` | addresses under an automatic ban for the service in one environment, 1–1000 (1); the notice carries the number, never an address; bans expire by themselves | – | on |
| `cpu` / `memory` | `service.cpu_high` / `service.memory_high` | percent of the instance's limit, 1–100 (90), every minute of the window | 120–7200 (600) | off |
| `autoscale_blocked` | `service.autoscale_blocked` | – (autoscaling blocked by org quota or cluster capacity) | 60–3600 (300) | on |
| `autoscale_at_max` | `service.autoscale_at_max` | – (autoscaled service pinned at `max` replicas) | 60–7200 (900) | on |
| `otel_error_rate` | `service.otel_error_rate` | percent of OTel error spans, 0.1–100 (5); needs `min_requests` (1–1000000, 20) in the window | 60–3600 (300) | off |
| `otel_p95_latency` | `service.otel_p95_latency` | OTel P95 latency in milliseconds, 50–60000 (1000); needs `min_requests` (1–1000000, 20) in the window | 60–3600 (300) | off |
| `otel_dropped` | `service.otel_dropped` | dropped/rate-limited OTel batches or requests, 1–1000000 (10) | 60–3600 (300) | off |
| `error_new` | `service.error_new` | – (new or regressed OTel error issue observed) | 60–86400 (300) | off |
| `error_spike` | `service.error_spike` | OTel error events in window, 1–1000000 (50) | 60–3600 (300) | off |
| `node_disk` | `node.disk_high` | percent of the node's data disk used, 1–99 (90); platform admins' org only, never scoped | – | off |
| `node_offline` | `node.unreachable` | – (a node's control connection to the panel is down; `value` is the seconds away); platform admins' org only, never scoped | 15–3600 (30), multiples of 15 | on |
| `node_flapping` | `node.flapping` | unclean disconnects of a node within the window, 2–100 (3); platform admins' org only, never scoped | 600–604800 (86400) | on |
| `mesh_control_down` | `mesh.control_down` | – (Headscale is unavailable; `value` is the seconds it has been); platform admins' org only, never scoped | 60–3600 (120) | on |
| `mesh_version_conflict` | `mesh.version_conflict` | – (the Headscale version cannot connect the nodes' newer and older Tailscale versions with each other); platform admins' org only, never scoped | – | on |
| `mesh_cert_expiring` | `mesh.cert_expiring` | days left on the certificate Headscale is serving, 1–60 (14); below it fires; `value` is the days left, negative once expired; one target per host; platform admins' org only, never scoped | – | on |
| `mesh_api_key_expiring` | `mesh.api_key_expiring` | days left on the API key the panel uses for Headscale, 1–60 (14); `value` as above; platform admins' org only, never scoped | – | on |
| `mesh_upgrade_failed` | `mesh.upgrade_failed` | – (a Headscale upgrade failed or was rolled back); platform admins' org only, never scoped | – | on |
| `storage_member_offline` | `storage.member_offline` | – (a storage cluster member whose node is offline, or that does not answer or is not a voter) | 60–3600 (300): grace | on |
| `storage_no_quorum` | `storage.no_quorum` | – (live members fewer than a majority; the incident's `value` is the live count, `threshold` the majority) | 60–3600 (60): grace | on |
| `storage_no_leader` | `storage.no_leader` | – (a majority is live but no leader; not reported without a majority) | 60–3600 (120): grace | on |
| `storage_repair` | `storage.repair_unrecoverable` | – (the repair scans found `unrecoverable > 0`; `value` is the count) | 60–86400 (600): grace | on |
| `storage_disk` | `storage.disk_low` | percent of the member's filesystem that is free, 1–50 (10); below it fires | 60–3600 (300): grace | on |
| `storage_amplification` | `storage.amplification` | percent by which stored bytes over object bytes may exceed the replica count, 10–1000 (50); needs 1 GiB of objects and every member's footprint measured; `value` is the ratio | 300–86400 (1800) | off |

The six `storage_*` kinds are org-wide only (never scoped), one target per cluster (per member
for `storage_member_offline` and `storage_disk`; `target_name` is `project / node`, `project_id`
and for members `node_id` are set). The window is a grace period: the condition must hold that
long before the incident opens; each resolves by itself when the condition clears. They watch the
org's own storage clusters only (`View.cluster`).

`node_offline`, `node_flapping` and `edge_no_backend` read connectivity rather than the
service itself. `node_offline` is the short counterpart of the `node.offline` notification,
which is sent only when the offline grace (two minutes by default) has passed and the node's
services are being moved: it opens for a drop of `window_seconds` or more, also one that began
and ended between two evaluations. `node_flapping` counts the drops stored in the node's
connectivity history (`GET /nodes`, `connectivity`); orderly closes (an agent restart or
update, the panel stopping) do not count, and nodes taken out of service, ephemeral nodes and
nodes that never connected are not watched. `node_offline` counts every absence, an orderly one
too: a node that is away is away, whatever the reason. A return shorter than a minute that ends in
another drop does not end the absence: on a lossy link a stream can register and be aborted
about ten seconds later without ever reaching the agent, and the two drops are one absence
(`value` spans both). `edge_no_backend` reads what the ingress nodes'
edge reports (`ingress_outages` on the service's environment status): it is the case the
`health_check` rule cannot see, because that check runs on the container's own node. Only the part
of an outage during which the panel saw the service healthy counts: the rest is the service's
own (a crash and its restart, a deployment swapping containers). While the service is down, or
an ingress node the open incident was firing on is not connected, the incident is neither
opened nor resolved. Its `value`, hostname and 503 count come from the outages since its first
one: an ingress keeps reporting an ended outage for ten minutes, and an earlier incident's
outage is not part of this one. Incidents of `node_offline` and `edge_no_backend`
stay open for two minutes after the condition ended, so a link that comes and goes sends one
notice pair rather than one per blip, and their resolved notice carries how long it lasted.

The `mesh_*` kinds watch the Headscale the nodes join through; a panel without a mesh has nothing
to report for them. `target_name` is `Headscale`, or the certificate's host for
`mesh_cert_expiring`. While nothing can be said (the panel has not checked yet, an operation runs on
Headscale, a version cannot be read) an open incident is neither resolved nor repeated.
`mesh_control_down` stays open for two minutes after Headscale is back, like `node_offline`. On-call
channels get `mesh_control_down`, `mesh_version_conflict` and `mesh_upgrade_failed` as critical, a
certificate as a warning and as critical with less than 3 days left, and an API key as a warning
and as critical once it has expired. That is the severity of the notice being sent: an incident that
is already open sends another one only as a reminder (`repeat_seconds`).

`window_seconds` is whole minutes, except for the kinds whose bounds say otherwise:
`GET .../alerts/kinds` gives `window.step` (seconds) for those, and a value that is not a
multiple of it is 422. `repeat_seconds` is 0 (no reminder, default) or 300–604800. A parameter
a kind does not have is 0 in responses and 422 when sent.

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/alerts/kinds` | `{items: [{kind, event, threshold: {min, max, default, integer, unit: count\|percent\|ms\|days} \| null, window: {min, max, default} \| null, min_requests: {min, max, default} \| null, default_enabled, scopable}]}` |
| GET | `/orgs/{org}/alerts/rules` | `{items: [{id, kind, event, project_id, service_id, environment_id, enabled, builtin, threshold, window_seconds, min_requests, repeat_seconds, created_at, updated_at}]}` |
| POST | `/orgs/{org}/alerts/rules` | owner: `{kind, project_id?, service_id?, environment_id?, enabled?, threshold?, window_seconds?, min_requests?, repeat_seconds?}` → 201 rule. An override needs `project_id` or `service_id`; `environment_id` needs `service_id`; unset parameters copy the org rule; the same kind and scope twice is 422 `service_id`. Scope ids of another org are 404 |
| PATCH | `/orgs/{org}/alerts/rules/{rule}` | owner: `{enabled?, threshold?, window_seconds?, min_requests?, repeat_seconds?}`; kind and scope never change |
| DELETE | `/orgs/{org}/alerts/rules/{rule}` | owner; a built-in rule is 409 |
| GET | `/orgs/{org}/alerts/incidents?state=firing\|acknowledged\|resolved&limit=50&before=` | newest first: `{items: [{id, rule_id, kind, event, state, silenced?, target_name, project_id?, service_id?, environment_id?, node_id?, monitor_id?, started_at, resolved_at, value, threshold, detail?, evidence_at?, acknowledgement?}], next}`; `firing` is open and not acknowledged, `acknowledged` open and acknowledged (see below), no `state` all of them; `acknowledgement` is `{user_id, user_name, at, reopened_at?}`, the last one, also on incidents reopened or resolved since; `evidence_at` (`node_flapping`) is the newest drop the incident counts; `limit` 1–200; `before` is the previous page's `next`. `detail` is present on `edge_no_backend` incidents opened since it was added: `{ingress_nodes: [{id, name, responses}], host, reason, responses}`, the ingress nodes whose outage the incident was open for (every one over its life, by the name it had then; not a node whose outage was the service's own downtime or had ended before), the hostname, why their backends were out (`connect`, `timeout`, `status`) and the 503 pages they answered, per node and in total |
| POST | `/orgs/{org}/alerts/incidents/{incident}/acknowledge` | non-viewer (whoever may silence the same alert): `{evidence_at?}` (the incident's `evidence_at` the caller was shown; newer events stay unacknowledged) → 200 incident. Already acknowledged: 200, unchanged, also when it has resolved since (`state` says so). Resolved without an acknowledgement: 409. An `evidence_at` that cannot be one is 422. Not visible to the caller or another org's: 404 |
| GET / POST / PATCH / DELETE | `/orgs/{org}/alert-silences`, `/orgs/{org}/alert-silences/{silence}` | Alert silence windows (`{kind?, project_id?, service_id?, environment_id?, starts_at, ends_at, reason}`); suppresses outbound notifications while continuing to record incidents (`silenced: true`). Read by any member; write by non-viewer (`owner`/`eng`/`qa`) |

Each (kind, target) moves ok → firing (one notice) → resolved (one notice). Incidents are stored,
so a panel restart neither repeats a notice nor resolves an incident it has not watched for a
whole window (exit, OOM and health evidence lives in the panel process). An incident whose rule
was disabled or whose target is gone (service stopped or deleted, monitor disabled) is closed
without a notice. Resolved incidents are kept 30 days. `value` is the last observation: exits,
OOM kills, seconds failing, consecutive probe failures or a percentage.

**Acknowledging** says that someone knows about one open incident. It is not a recovery and not a
silence: the incident stays open and keeps updating `value`, sends no notice about being
acknowledged and no reminders, and leaves the `firing` list and counts. When its condition clears it resolves
as usual, with the resolved notice, and keeps `acknowledgement`. The rule, other incidents and
the next incident of the same target are not affected. For `node_flapping` the acknowledgement
covers the drops up to `evidence_at`: a later unclean drop, while the count is still at or over the
threshold, reopens the incident (`state` `firing`, `acknowledgement.reopened_at`) and sends a
firing notice again (after the silence, if one is active), also when old drops left the window and
the count did not change. Orderly closes never do. The other kinds have no separate stored
events: their acknowledgement holds until the incident ends.

### Uptime monitors

Monitors are HTTP(S) probes the panel runs. A monitor:
`{id, name, url, method, interval_seconds, timeout_seconds, status_min, status_max, keyword,
failures_before_alert, enabled, service_id, environment_id, status, consecutive_failures,
last_checked_at, last_status_code, last_latency_ms, last_error, uptime_24h, uptime_7d,
avg_latency_ms_24h, series: [{at, total, ok, avg_latency_ms}], created_at, updated_at}`.
`status` is `pending`, `up`, `degraded` (failing, not yet `failures_before_alert` times in a
row), `down` or `paused`. `series` covers 24 hours in 30-minute buckets (empty ones omitted);
uptime percentages are null without checks and rounded down to two decimals. Checks are kept
7 days. `last_error` and a check's `error_class` are `timeout`, `dns`, `connect`, `tls`,
`blocked`, `redirect`, `status`, `keyword` or `error`; addresses and response bodies are never
stored.

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/uptime/monitors` | `{items: [monitor]}` by name |
| POST | `/orgs/{org}/uptime/monitors` | member: `{url, name?, method? (GET\|HEAD), interval_seconds? (30\|60\|300, default 60), timeout_seconds? (1–30, below the interval, default 10), status_min?, status_max? (100–599, default 200–399), keyword? (≤ 256 bytes, GET only), failures_before_alert? (1–10, default 3), enabled?, service_id?, environment_id?}` → 201. At most 50 per org; the same URL twice is 422 `url` |
| GET | `/orgs/{org}/uptime/monitors/{monitor}` | the monitor plus `checks: [{at, ok, status_code, latency_ms, error_class}]`, newest 50 first |
| PATCH | `/orgs/{org}/uptime/monitors/{monitor}` | member: any input field |
| DELETE | `/orgs/{org}/uptime/monitors/{monitor}` | member; its checks go too |
| GET | `/orgs/{org}/services/{service}/uptime?environment=` | monitors linked to the service, or whose URL host is one of its domains (in that environment) |
| POST | `/orgs/{org}/services/{service}/uptime` | member: `{domain_id}` of one of the service's production domains → 201 monitor of `https://<hostname>/` linked to the service. Berth never creates monitors on its own |

The URL must be absolute `http`/`https` without credentials (≤ 2048 characters). The panel
probes only public addresses: loopback, private, link-local and metadata, CGNAT/node mesh
(`100.64.0.0/10`), ULA, documentation, benchmarking, multicast, reserved and IPv6 transition
ranges are refused, and the panel host's own addresses only on ports 80 and 443 (its ingress).
A URL whose host resolves to such an address is 422 when saved; every connection, including
each redirect hop, is checked again after DNS (`error_class` `blocked`). Up to 5 redirects to
`http`/`https` URLs are followed; the keyword is searched in the first 64 KiB of the body;
connections are never reused and no environment proxy is used. `--uptime-allow-private` lifts
the address rules for development.

Audit actions: `alerts.rule_create`, `alerts.rule_update`, `alerts.rule_delete`,
`alerts.incident_acknowledge` (once per acknowledgement, not for repeats),
`uptime.monitor_create`, `uptime.monitor_update`, `uptime.monitor_delete` (monitor entries name
the URL host only, never its path or query).

## Config (project configuration)

One JSON document per (project, environment), read by the apps of that environment over the
node-local network (ARCHITECTURE "Config"). **Not for secrets**: every org member (viewer and
up) can read it; use variables for secrets.

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/projects/{project}/environments/{env}/config` | `{environment_id, version, digest, document, size, updated_at, updated_by, updated_by_email, warnings}`. Before the first write: `version` 0, `document` `{}`, `digest` of `{}`, `size` 2 |
| PUT | `/orgs/{org}/projects/{project}/environments/{env}/config` | member: `{document, base_version}` → the same shape (the new version). `base_version` must be the stored version (0 before the first write), else 409 `conflict` (field `base_version`; someone saved in between). 422 `invalid` with `field` for: `document` not an object, too large (more than 524,288 bytes canonical), a top-level key not matching `^[A-Za-z0-9_.-]{1,256}$` (`field` = `document.<key>` with the key cut to 64 characters). 422 `quota_exceeded` (field `document`) when the org's current documents would exceed 5,242,880 bytes in total. A write equal to the stored document creates no version and returns it unchanged. `warnings` never block |
| GET | `.../environments/{env}/config/versions?before=&limit=` | newest first, `limit` 1–50 (default 20), `before` a version number (versions strictly older). Items `{version, digest, size, action, source_version, created_at, created_by, created_by_email}` without the document; `action` is `update`, `rollback` or `snapshot` (copied from production when the preview was created), `source_version` the version a rollback restored (0 otherwise). `next` is the last item's version when a full page came back. Only the newest 50 versions are kept |
| GET | `.../environments/{env}/config/versions/{n}` | `{version, digest, size, action, source_version, created_at, created_by, created_by_email, document}`; 404 for a pruned or unknown version |
| POST | `.../environments/{env}/config/rollback` | member: `{version, base_version}` → a new version whose document equals version `version` (same shape as GET, `warnings` included). 409 like PUT, 404 for an unknown version |
| GET | `/orgs/{org}/projects/{project}/config/tokens` | items `{environment_id, environment_name, created_at, previous_valid_until}` per environment of the project that has a token (one is created on the first deployment). Never a token value |
| POST | `/orgs/{org}/projects/{project}/config/rotate-token` | member: optional `{environment_id}` (absent: every environment of the project) → `{items}` like GET tokens. The old token keeps working for 10 minutes (`previous_valid_until`); a new deployment injects the new one, so redeploy the services within that time |

Rules:

- **Canonical form.** Documents are stored and served canonical: keys sorted at every level,
  no insignificant whitespace, numbers as written, `<`, `>` and `&` not escaped. `digest` is the
  first 16 bytes of the SHA-256 of those bytes, in hex (32 characters); `size` their length.
  Key order and formatting of the input are not kept.
- **Warnings** (`[{path, code}]`, also on PUT and rollback): `path` names the value (`a.b[2].c`,
  dots between object keys), never the value itself; `code` is `secret_pattern` (a string that
  looks like a credential: `sk_live_`, `rk_live_`, `AKIA` + 16, `ghp_`/`gho_`/`ghs_`/`github_pat_`,
  `xoxb-`/`xoxp-`, `-----BEGIN`) or `secret_key_name` (a key named like `*secret*`,
  `*token*`, `*password*`, `*passwd*`, `*key*` holding a string of 16 or more characters without
  spaces and at least 3 bits of entropy per character). At most 20 warnings.
- **Audit**: `config.update`, `config.rollback` with meta `{environment_id, version,
  base_version, added, removed, changed}` (top-level key names only, at most 50 each, never
  values); `config.rotate_token` with `{environments}`.
- **Previews**: a preview environment starts with a copy of production's current document
  (`action: snapshot`, version 1) when it is created (fork previews: when approved), then the two
  change independently. Closing a preview deletes its document, versions and token; deleting a
  project or environment deletes them too.
- The production document of a project and each preview document count toward the org's 5 MB;
  versions do not.

### Reading config from an app (`/v1/config`)

Every service container gets two platform variables (write-only, never shown by the API;
`BERTH_CONFIG_TOKEN` is redacted from logs):

- `BERTH_CONFIG_URL`: `http://<gateway IP of the environment's network on this node>:7300`
  (IPv6 in brackets), served by the node's agent from memory; when the node does not serve
  config (agent `--config-port off`, older agents), the panel's public URL.
- `BERTH_CONFIG_TOKEN`: `bcfg_` + 43 base64url characters (32 random bytes), one per (org,
  project, environment); the panel stores its SHA-256 (and a copy sealed with the org key for
  injection).

| Method | Path | Notes |
|---|---|---|
| GET | `$BERTH_CONFIG_URL/v1/config` | 200 `application/json`, the whole document. Headers `ETag: "<digest>"`, `Berth-Config-Version: <n>`, `Cache-Control: no-store`. No document yet: 200 `{}`, version 0 |
| GET | `$BERTH_CONFIG_URL/v1/config/{key}` | 200 the value of top-level `key` as JSON (any JSON type), same headers; 404 `not_found` when absent |

- `Authorization: Bearer <token>` is required: 401 `unauthorized` without it or with a token
  that is not this environment's (on the agent the environment is the network the request came
  in on; a token of another environment is refused there). On the panel the token alone selects
  the environment.
- `If-None-Match: "<digest>"` → 304 while the document is unchanged. With `?wait=<seconds>`
  (1–60) and `If-None-Match` the request is held: 200 as soon as the document changes, 304 when
  the wait ends. A `wait` outside 1–60 or not a number is 400 `bad_request`.
- Errors: `{"error": {"code", "message"}}` with codes `unauthorized` 401, `not_found` 404,
  `bad_request` 400, `rate_limited` 429 (with `Retry-After: 1`), `unavailable` 503 (the agent
  has not received this environment's config from the panel yet).
- Limits: 200 requests per second per environment (burst 200) on each agent and on the panel.
- `BERTH_CONFIG_URL` is a base URL without a path; clients append `/v1/config`. The read
  protocol is also described in `docs/openapi/config.yaml`; the SDKs are in `sdk/` (`docs/sdk-config.md`).
  Methods other than GET and HEAD are 405 `bad_request`; a `{key}` is percent-encoded and names
  a top-level key only (a path with more segments is 404).

## Feature flags (Project)

Per-(project, environment) structured feature flags and gradual rollouts built on the same
distribution channel as Config (`internal/flags`, `docs/ARCHITECTURE.md` §18.1). Like Config,
feature flags are **not** for secrets.

| Method | Path | Role / Scope | Body / notes |
|---|---|---|---|
| GET | `/orgs/{org}/projects/{project}/environments/{env}/flags` | viewer (`variables:read`) | `{environment_id, version, digest, flags, size, updated_at, updated_by, updated_by_email, warnings}`; empty env returns `version: 0, flags: []` |
| PUT | `/orgs/{org}/projects/{project}/environments/{env}/flags` | member (`variables:write`) | `{flags, base_version}` (optimistic CAS; 409 `conflict` on stale `base_version`, 422 `quota_exceeded` beyond 2 MiB org total or 256 KiB env limit). Audited `flags.update` (keys only) |
| POST / PUT | `/orgs/{org}/projects/{project}/environments/{env}/flags` / `/{key}` | member (`variables:write`) | Upsert one flag (`{flag, base_version?}` or flat flag fields). Validates key, 0.01% percentage (`0–100`), multi-arm `variants`, `payloads`, `overrides`, `rules`, `holdout_required` transition guardrails, and `client_exposed`. Auto-generates `salt` when omitted |
| DELETE | `/orgs/{org}/projects/{project}/environments/{env}/flags/{key}` | member (`variables:write`) | Optional `?base_version=`. Audited `flags.delete` |
| POST | `/orgs/{org}/projects/{project}/environments/{env}/flags/{key}/rotate-salt` | member (`variables:write`) | Optional `{base_version}`. Re-randomizes bucketing salt (refused while `holdout_required` flag is `running`). Audited `flags.rotate_salt` |
| POST | `/orgs/{org}/projects/{project}/environments/{env}/flags/evaluate` | viewer (`variables:read`) | `{subject, subjects?, internal?, attributes?, keys?}` → `{version, digest, flags: Record<key, {key, enabled, variant, value?, reason, rule_id?}>}` |
| GET | `/orgs/{org}/projects/{project}/environments/{env}/flags/versions` | viewer (`variables:read`) | Paginated (`?before=&limit=`) list of newest 50 versions `{items, next}` |
| GET | `/orgs/{org}/projects/{project}/environments/{env}/flags/versions/{version}` | viewer (`variables:read`) | Version metadata plus `flags` snapshot |
| POST | `/orgs/{org}/projects/{project}/environments/{env}/flags/rollback` | member (`variables:write`) | `{version, base_version}` → writes the historical snapshot as a new version. Audited `flags.rollback` |

### Reading & evaluating project flags from apps (`/v1/flags`) and browsers (`/_berth/flags`)

Apps use the same `BERTH_CONFIG_URL` and `Authorization: Bearer $BERTH_CONFIG_TOKEN` as Config
(served from local agent memory with panel fallback):

| Method | Path | Notes |
|---|---|---|
| GET | `$BERTH_CONFIG_URL/v1/flags` | Full flag document `{flags: [...]}` with `ETag: "<digest>"`, `Berth-Flags-Version: <n>`, `Cache-Control: no-store`. Supports `If-None-Match` (304) and `?wait=1..60` long polling |
| GET | `$BERTH_CONFIG_URL/v1/flags/{key}` | Single flag definition (404 when absent) |
| POST | `$BERTH_CONFIG_URL/v1/flags/evaluate` | Server-side evaluation `{subject, subjects?, internal?, attributes?, keys?}` → `{version, digest, flags}` |
| GET / POST | `https://<app-host>/_berth/flags` | Served directly by Berth Edge for `client_exposed: true` flags only (returns `404` when a host has no exposed flags or is waking). Enforces Attack Mode PoW, preview/access gates, per-IP (60/10s) and per-host (600/10s) rate limits, and same-origin checks on `POST`; mints an HMAC-signed host-bound `HttpOnly` anonymous cookie (`__Host-berth_ff_id` / `berth_ff_id`, stripped before upstream); responds with `{digest, flags}` where `digest` covers only exposed flags. Never exposes `salt`, `overrides`, `rules`, non-exposed flags, or `internal` elevation |

## Project capabilities and KV

Opt-in platform capabilities per project (ARCHITECTURE "Project capabilities and Valkey"), all
off by default: `cron`, `kv`, `queues`, `alarms`, `storage`, `d2`, `analytics` (see "Service
analytics (Evumi)"), and `otel` (see "Optional Service OpenTelemetry"). `kv`, `queues` and
`alarms` share one platform-managed Valkey per project, created when the first of them is turned
on and deleted (with its data) when the last is turned off. Turning `cron` off keeps the job
definitions and stops scheduling them.

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/projects/{project}/capabilities` | viewer: `{cron, kv, queues, alarms, storage, d2, analytics, otel, valkey}`, each capability `{enabled}`; `valkey` is `{status, error, memory_limit_mb, used_bytes, node_id, updated_at, mode, home_region, cells}` with `status` `none` (no Valkey; `updated_at` null, `memory_limit_mb` the default for a new one), `provisioning`, `ready`, `failed` (`error` says why) or `deleting`. `used_bytes` is Valkey's `used_memory` at the last check (every 30 s); `node_id` the node it runs on ("" when not running). `mode` is `single` (the default: one Valkey) or `regional`; `home_region` the region the home cell runs in ("" when it has none to show); `cells` the Valkey cells, the home cell first, each `{region, home, status, error, memory_limit_mb, used_bytes, node_id, node_ids, members, member_status, updated_at}`: one entry while `single`, and the fields above describe the home cell |
| PUT | `/orgs/{org}/projects/{project}/capabilities/{name}` | member: `{enabled: true}` or `{enabled: false, confirm}` → the same shape as GET. Turning on the first of kv/queues/alarms starts provisioning (`status` `provisioning`, then `ready` or `failed`, asynchronously); turning one on while the Valkey is `failed` retries it; while it is `deleting` is 409 `conflict`. Turning off the last of them needs `confirm` equal to the project's name, else 422 `confirm_required`; it then deletes the Valkey, its volume and every key (`status` `deleting`, then `none`). Turning `analytics` off while the project still tracks a service is 409 `analytics_in_use`. Turning `otel` on while the platform `berth-otel` plugin is disabled returns 409 `plugin_disabled`. Unknown `{name}`: 404. Idempotent. Audited `project.capability` with `{name, enabled, valkey?}` (`valkey`: `provisioning` or `deleting` when this started it) |
| PUT | `/orgs/{org}/projects/{project}/capabilities/valkey/members` | owner: `{members: 1\|3\|5, region?}` → the same shape as GET. Other counts: 422 `invalid`. No Valkey, a Valkey `deleting`, or going from several members back to one: 409 `conflict`. Unchanged count: no-op. A change queues the Valkey's deployment; with more than one member it runs as a replicated database (one primary, the rest replicas, promoted automatically when the primary's node stays offline). GET's `valkey` adds `members` and `member_status: [{ordinal, role: primary\|replica\|syncing, node_id, running}]`. Audited `capability.valkey_members` with `{members, previous}`. `region` (regional mode) names the cell to change ("" or the home region: the home cell); a region without a cell is 404 `not_found`. Audited with `region` when set |
| PUT | `/orgs/{org}/projects/{project}/capabilities/valkey/mode` | owner: `{mode: "single"\|"regional", regions?, members_per_cell?, confirm?}` → the same shape as GET. `regional` keeps one independent Valkey ("cell") per region in `regions` (2 to 4, at most `--kv-max-regions`; the order is the fallback order of a node whose region has no cell). The project's current Valkey becomes the **home cell**: it keeps its data and the alarms, and must run in a listed region (else 409 `conflict`: data does not move; its node needs a region label too). Each other region gets a new, empty hidden Valkey pinned to that region (`members_per_cell` 1, 3 or 5, default 1, for the cells this call creates); cells provision asynchronously (`cells[].status` `provisioning`, then `ready` or `failed`) and do not replicate. The home cell must be `ready`; a region without an online worker is 409 `conflict`. Calling it again with the same regions creates nothing and retries failed cells; a longer list adds cells; a shorter one deletes the dropped cells with their data and needs `confirm` equal to the project's name (422 `confirm_required`). `single` deletes every other cell the same way (and needs `confirm` when there are any). Environments keep their user and password in every cell; previews use the home cell only. Nothing else changes for apps: `BERTH_KV_URL` and the queue interface stay as they are, but each node is now sent the cell of its own region (the first ready region in `regions` when its region has no cell, home when it has no region label), within a minute of a change. Agents that predate regional cells keep reaching the home cell. 422 `invalid` for `mode`, `regions` (`field` names it) or `members_per_cell`; no KV store or one that is `deleting`: 409. Audited `capability.valkey_mode` with `{mode, previous, home_region, regions, added, removed}` |

### Production and shared preview

Capability environment parameters accept a production ID (or `production`) and `preview`.
Existing deployment-preview IDs resolve to the project's shared preview scope. Other projects'
IDs return 404. Capability pages use two tabs: production and preview. Runtime environments and
cloud-function deployment targets remain actual environment IDs, never resource-host IDs.

`POST /orgs/{org}/projects/{project}/capabilities/{name}/reset-preview` is owner-only,
session/CSRF protected, with `{confirm: "<exact project name>", scope: "preview"}`.
Supported names: `kv`, `queues`, `alarms`, `storage`, `d2`; no environment override is accepted.
Success: 204. Responses are `no-store`, with `X-Should-Retry: false`. Requested/completed audit
records contain scope and capability only. There is no automatic reset or timer.

- KV deletes preview user keys, preserving queue/alarm internals and daily quota counters.
- Queues clear messages, DLQs and delivery logs while retaining definitions/bindings.
- Alarms clear tasks and deliveries while retaining their consumer target.
- Storage empties all preview source buckets, preserving bucket configuration/bindings and
  replica destinations' existing copies. An active replica sync returns conflict.
- D2 drops user tables, views, triggers and data transactionally. Credentials/bindings remain;
  run application migrations again afterward. A running D2 instance and upgraded agent are required.

Stop preview writers before resetting; concurrent writers may recreate data. Multi-resource
cleanup can partially succeed. An unconfirmed D2 response returns `write_outcome_unknown`;
inspect before retrying. Automatic retry is disabled. Existing quotas and TTLs still apply.

### KV browser

Through the panel, as the admin user, always inside the environment's key prefix
(`e:<environment id>:`, which the paths and the responses leave out). 404
`capability_disabled` when kv is off for the project; 503 `unavailable` while the Valkey is not
`ready` or not running. KV is **not** for secrets (like Config, apps and every member with access
can read it).

KV writes through the panel browser, `/v1/kv` or a Redis client use Valkey's AOF
`appendfsync everysec` policy; their success replies do not wait for an individual fsync.
Queue and alarm mutations use the stronger local acknowledgment described below. Neither
provides replication or guarantees recovery after losing the Valkey node or volume.

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/projects/{project}/environments/{env}/kv?prefix=&cursor=&limit=&region=` | viewer: `{items: [{key, key_base64?, type, size, ttl_seconds}], next}`; no values. `type` is Valkey's (`string`, `hash`, `list`, `set`, `zset`, `stream`), `size` bytes (`MEMORY USAGE`, -1 unknown), `ttl_seconds` -1 for no expiry. `limit` 1–1000 (default 100; a page may hold fewer, even none, with `next` set: SCAN semantics), `cursor` the previous page's `next` (`""` at the end). A key that is not UTF-8 also has `key_base64` |
| GET | `.../kv/{key}` | member: `{key, type, value, encoding, size, ttl_seconds}`; `encoding` `utf8` or `base64` (binary values). 404 `not_found`; 409 `conflict` when the key is not a string (the list shows its `type`; other types are read-only in the browser); 422 `too_large` above 1 MiB |
| PUT | `.../kv/{key}` | member: `{value, encoding: "utf8"\|"base64", ttl_seconds}` (`ttl_seconds` 0 = no expiry, which also clears an earlier one; at most 10 years) → the stored value as GET. Values up to 1 MiB. 409 `conflict` when the key holds another type than string (never overwritten here). 507 `kv_full` when the project's memory limit is reached (Valkey runs with `noeviction`) |
| DELETE | `.../kv/{key}` | member: 204; 404 `not_found` |

`{key}` is one path segment: percent-encode it (`user%2F1` for `user/1`); 1–512 bytes.

All four routes take `?region=` to browse one cell of a regional KV store ("" or the home region:
the home cell). Each cell is its own dataset: a key written in one region is not in another.
A region without a cell is 404 `not_found`, a malformed one 422 `invalid`, a cell that is not
`ready` 503 `unavailable`, and a preview environment with any region but the home one 422
`invalid` (previews use the home cell only).

### KV from an app

Use these variables only in application server code. A browser calls the application's own
authenticated API, which reads KV and returns selected business data without connection
variables or credentials. `BERTH_CONFIG_TOKEN` is shared with Config/Queues/Alarms; it is not
a public or read-only KV token. Do not expose it, `BERTH_KV_URL`, or platform signing/Cron
secrets through public-prefixed variables, bundler substitutions, HTML, props or JSON.

When kv is on for the project, every service container also gets (write-only, never shown by
the API; `BERTH_KV_URL` holds the password and is redacted from logs, `BERTH_KV_PREFIX` is not):

- `BERTH_KV_URL`: `redis://env-<environment id>:<password>@<gateway IP of the environment's
  network on this node>:7301/0`. The agent's KV proxy on that address forwards the connection to
  the project's Valkey, on whatever node it runs. Any Redis client works. The user and password
  belong to production or the shared preview scope (all project previews use the same identity). An agent
  without the proxy (older agents, `--kv-port off`) leaves the host `kv.berth.invalid:6379`,
  which does not resolve.
- `BERTH_KV_PREFIX`: `e:<environment id>:`. **Every key (and pub/sub channel) the app uses must
  start with it**; anything else is `NOPERM`.
- `BERTH_KV_READ_URL` (only on nodes whose agent serves it; absent otherwise, fall back to
  `BERTH_KV_URL`): the same user, password and prefix at `<gateway>:7302` (`--kv-read-port`),
  which the agent forwards to a **nearby member** of the node's Valkey cell (a member on the node,
  then the node's region, then the project's region order), without following the primary. It is
  for reads: the data **may lag** the primary by a replication interval, so a value that must be
  read right after it is written is read through `BERTH_KV_URL`. A replica refuses writes
  (`READONLY`); the primary does not, so do not write through it. A cell with one member serves
  its reads from that member.
  In a regional project `BERTH_KV_URL` itself reaches the cell of the node's region (each cell is a
  separate dataset: a key written in one region is not in another).

Commands the environment user may not run (NOPERM): everything in Valkey's `@admin` and
`@dangerous` categories (`FLUSHALL`, `FLUSHDB`, `KEYS`, `CONFIG`, `DEBUG`, `SHUTDOWN`, `ACL`,
`MODULE`, `MONITOR`, `INFO`, `SORT`, `CLIENT LIST|KILL`, ...) and the commands that would show
other environments' key or channel names: `SCAN`, `RANDOMKEY`, `DBSIZE`, `PUBSUB`, plus
`FUNCTION`, `SCRIPT FLUSH|KILL`, `MEMORY STATS|DOCTOR`. `EVAL` works, with the same key
restrictions inside the script. One database (`SELECT 0` only). Writes past the project's
memory limit fail with `OOM` (nothing is evicted).

The same keys over HTTP, on the config listener with the config token (no Redis client needed):

| Method | Path | Notes |
|---|---|---|
| GET | `$BERTH_CONFIG_URL/v1/kv/{key}` | 200 `application/octet-stream`, the raw value; 404 `not_found` |
| PUT | `$BERTH_CONFIG_URL/v1/kv/{key}?ttl=<seconds>` | body: the raw value (at most 1 MiB) → 204. 507 `kv_full` at the memory limit |
| DELETE | `$BERTH_CONFIG_URL/v1/kv/{key}` | 204 |

`{key}` is relative to the prefix (the agent adds it). `Authorization: Bearer
$BERTH_CONFIG_TOKEN`; errors as `/v1/config` plus 404 `capability_disabled` (kv off), 503
`unavailable` (Valkey not running yet), 409 `wrong_type`, 502 when Valkey does not answer. Same
200 requests/s per environment limit as `/v1/config` (one bucket for both). Only on the agent: the
panel has no `/v1/kv` fallback.

## Cron

Scheduled jobs of a project (docs/PLATFORM-SERVICES.md §2, ARCHITECTURE "Cron"). Need the
project's `cron` capability: while it is off the jobs stay listed (definitions are kept) but
nothing is scheduled, and every write below answers 404 `capability_disabled`. A job belongs to
one service and one production/shared-preview scope. Preview schedules choose the newest live
preview deployment, with one execution per slot across all previews. Schedules are 5-field cron expressions in **UTC** (`*/15 * * * *`, ranges,
lists, steps, `JAN`-`DEC`, `SUN`-`SAT`) or `@hourly`, `@daily`, `@weekly`, `@monthly`,
`@yearly`; the smallest interval is one minute.

Targets:

- `command`: a one-off container from the service's **current live image** in that
  environment, with the service's variables, resources, runtime and network, no port and no
  domain. `command` is an argv array (never a shell string). Timeout 1 s-24 h (default 1 h);
  the exit code is recorded, 0 is success; the output is stored redacted like deployment logs.
  A stateful service with volumes cannot run command jobs (two processes would write the same
  volume): 422 `invalid` (field `target.kind`), use an HTTP target instead.
- `http`: `POST` (or `GET`) of `path` on a healthy instance of the service, sent by the node
  agent to the instance's backend address (the service needs a port; it needs no domain).
  Timeout 1 s-15 min (default 30 s); 2xx is success and a known non-2xx response fails. A lost
  response or timeout without an HTTP status is `result_unknown`: the handler may have run.
  Cron runs are not automatically retried. A `POST` carries a JSON body
  in the shape of a Cloudflare Cron Trigger, `{"cron": "<schedule>", "scheduledTime": <unix
  ms of the slot>, "name": "<job name>"}` with `Content-Type: application/json`, so the SDK's
  `createHandler({ scheduled(controller, env) {...} })` gets `controller.cron` and
  `controller.scheduledTime`; a `GET` has no body. Headers: `Berth-Signature:
  t=<unix>,v1=<hex HMAC-SHA256(BERTH_SIGNING_SECRET, "<t>.<body>")>` (receivers reject a `t`
  more than 5 minutes off), `Berth-Source: cron`, `Berth-Cron: <job name>`, `Berth-Message-Id:
  <run id>`, `Berth-Attempt: 1`, `Berth-Scheduled-Time: <unix ms>`. Jobs from `vercel.json` keep
  Vercel's semantics: `GET` without a body and `Authorization: Bearer <CRON_SECRET>`.

Semantics: a run that is due while the previous run of the same job in the same capability scope is
still queued, running or recovering is recorded as `skipped`. Slots missed while the panel was
down run at most once (`trigger: catchup`) when it is back. At most 3 runs per project run at once; more
wait as `queued`. A job runs only where the service has a live deployment (`paused_reason`
says why one does not run). Recovering runs count toward the project concurrency limit.

After a panel restart or an unconfirmed command reply, a command run enters `recovering` and
queries its original node until it can finish from the retained result. Being offline or a
temporary query failure does not mean the command failed. An unknown result or an older node
without recovery support ends as `result_unknown`; the run is never dispatched again or moved
to a newer deployment. The node keeps the original timeout while the panel is down. If the
agent process itself is stopped, an overdue container can only be stopped when that agent
restarts. Output missed during disconnection or agent restart is not replayed.

An HTTP run whose response was lost, including across panel restart, also ends as
`result_unknown` and is never replayed. This is a terminal record of uncertainty, not proof
that no effects occurred. Check the application's state before starting a separate manual run.

Jobs come from two places:

- **`berth.json`** at the root of the build directory (the service's root directory, else the
  repository root) of git services, read at every build and applied when the deployment goes
  live (a rollback applies the jobs of the version it restores). Such jobs are read-only here
  (`source: "berth.json"`, writes are 409 `read_only`). Without a `berth.json`, the `crons` of a
  **`vercel.json`** are used (`source: "vercel.json"`, `GET` with `Authorization: Bearer
  $CRON_SECRET`). An invalid file fails the build with its parse error.
  ```json
  {"crons": [{"name": "cleanup", "schedule": "0 3 * * *", "command": ["node", "scripts/cleanup.js"], "timeout": "1h"},
             {"name": "digest", "schedule": "*/15 * * * *", "path": "/api/cron/digest", "previews": true}],
   "predeploy": ["npm", "run", "migrate"]}
  ```
  `predeploy` (argv) runs as a one-off job with the **new** image before any new instance
  starts; a non-zero exit or a timeout (30 min) fails the deployment, the old version keeps
  serving, and the command's output is in the deployment log. Stateful services with volumes
  cannot have one (the deployment fails).
- **The UI / this API** (`source: "ui"`), for any service.

Platform variables, while cron is on (write-only, redacted from logs, set on containers
started after it was turned on): `BERTH_SIGNING_SECRET` (per project environment) and
`CRON_SECRET` (per project environment; a `CRON_SECRET` variable you set yourself wins and is
the one sent).

A **job** is `{id, project_id, service_id, service_name, name, schedule, target, timeout_seconds,
previews, enabled, source, environment_id, next_run_at, paused_reason, last_run, created_at,
updated_at}`: `target` is `{kind: "command", command: [...]}` or `{kind: "http", method, path}`;
`environment_id` is the production or canonical shared-preview resource scope for UI and file jobs; `next_run_at` is the
next scheduled time in the listed environment (absent when it does not run there);
`paused_reason` is `""` (scheduled) or `capability_disabled`, `disabled` (`enabled: false`),
`no_deployment` (no live deployment of the service in that environment), `stateful_volumes`,
`no_port` (HTTP target, service without a port), `service_paused` (the service is paused); `last_run` is the newest run there or null.

A **run** is `{id, job_id, job_name, service_id, environment_id, trigger, status, scheduled_at,
started_at, finished_at, duration_ms, exit_code, http_status, error, node_id, triggered_by,
logs_pruned, execution_kind, deployment_id, timeout_seconds, cancel_requested}`:
`trigger` `schedule`, `catchup` or `manual`; `status` `queued`, `running`, `recovering`,
`succeeded`, `failed`, `timed_out`, `cancelled`, `skipped` or `result_unknown`;
`exit_code` (command) and `http_status` (http) are null until known; `error` is a human readable
reason (no secrets);
`triggered_by` the user id of a manual run. `execution_kind`, `node_id`, `deployment_id` and
`timeout_seconds` record the execution selected before dispatch and cannot change once set
(empty/zero until selected, or for old records). `cancel_requested` records a pending request
to stop; it does not confirm that the node stopped the container. Only `queued`, `running` and
`recovering` are unfinished.

| Method | Path | Body / notes |
|---|---|---|
| GET | `/orgs/{org}/projects/{project}/cron/jobs?environment=` | viewer: `{items: [job], next: ""}`, the jobs that apply to the environment (default production): in production every UI job and production's file jobs; in a preview the UI jobs with `previews` and the preview's own file jobs with `previews`. Sorted by service name, then name |
| POST | `/orgs/{org}/projects/{project}/cron/jobs` | member: `{service_id, name, schedule, target, timeout_seconds?, previews?, enabled?}` → 201 job. Names are unique per service among UI jobs (409 `conflict`); 1-63 of `A-Za-z0-9_.-`. 422 `invalid` with `field` for a bad schedule, argv or path. At most 20 jobs per project (UI jobs plus production's file jobs): 429 `quota_exceeded`. Audited `cron.job_create` |
| PATCH | `/orgs/{org}/projects/{project}/cron/jobs/{job}` | member: any of `{name, schedule, target, timeout_seconds, previews, enabled}` → job. File jobs: 409 `read_only`. Audited `cron.job_update` (changed field names) |
| DELETE | `/orgs/{org}/projects/{project}/cron/jobs/{job}` | member: 204, with its runs and logs (a running run is cancelled). File jobs: 409 `read_only`. Audited `cron.job_delete` |
| POST | `/orgs/{org}/projects/{project}/cron/jobs/{job}/run` | member: `{environment_id?}` (default: production, or the file job's environment) → 202 run (`trigger: manual`, `queued`). 409 `conflict` while a run of the job is queued, running or recovering there; 409 `conflict` with the reason when the job cannot run there (`paused_reason` other than `disabled`). Audited `cron.run` |
| GET | `/orgs/{org}/projects/{project}/cron/jobs/{job}/runs?environment=&limit=` | viewer: `{items: [run], next: ""}`, newest first, `limit` 1-50 (default 20). Keeps the newest 50 runs per job/environment plus all queued/running/recovering and terminal `result_unknown` records; older retained records can be fetched by run ID |
| GET | `/orgs/{org}/projects/{project}/cron/runs/{run}` | viewer: run |
| GET | `/orgs/{org}/projects/{project}/cron/runs/{run}/log` | viewer: text/plain, the run's output (last 256 KB, redacted), empty once pruned (`logs_pruned`: logs are kept for the newest 20 runs per job and environment within 7 days). Clients poll while `queued`, `running` or `recovering`; recovery does not backfill missed output |
| POST | `/orgs/{org}/projects/{project}/cron/runs/{run}/cancel` | member: → run. A queued run becomes `cancelled` at once. A running/recovering command records `cancel_requested` and asks its original node to stop (SIGTERM, then SIGKILL after 10 s); an offline node leaves cancellation pending until reconciliation. A confirmed result may win the race. Cancelling an HTTP wait cannot undo an accepted request, so a lost response remains `result_unknown`. 409 when already finished. Audited `cron.run_cancel` |
| GET | `/orgs/{org}/projects/{project}/cron/schedule?expr=&count=` | viewer: `{expr, next: [time]}`: the next `count` (1-10, default 5) times of a schedule, or 422 `invalid` (field `expr`) with the parse error |

Unknown run metadata remains until its job/environment is deleted, even beyond the history
page; its logs still follow the normal retention limit. Repeated unknown outcomes can grow
database metadata. Preview archive/delete explicitly cleans retained job containers, including
old unknown runs, using their original tenant and node. An unconfirmed removal keeps archive
pending; successful cleanup leaves the recorded execution outcome `result_unknown`.

## Queues and alarms

Per project, production and shared preview have separate definitions, messages and alarms.
Enable `queues` and/or `alarms` in project capabilities. Every PR/manual/Compose preview in a
project uses the same preview scope and namespace; definitions start empty and survive runtime
expiry and PR closure. Payload encryption and signing use the resource scope identity.
Queues support `binding_service_ids` (multiple same-project application IDs) independently of
`consumer_service_id` (one push consumer). Bindings inject `BERTH_QUEUE_BINDINGS`, not ACLs;
pull consumers compete for messages rather than broadcasting them.


Semantics: at-least-once, no ordering guarantee. A queue delivers **batches** to its consumer
(push) or lets apps pull them; a message is retried until it is acknowledged: a non-2xx answer
(4xx included), a timeout or a reset retries the whole batch, and a 2xx answer may retry single
messages (below). After `max_attempts` attempts a message goes to the queue's dead-letter list
(DLQ). Retries back off 10 s, 20 s, 40 s, ... capped at 1 h, unless the consumer asks for a
delay. A consumer that cannot be reached at all (no running instance, a sleeping preview, a
refused connection) uses up no attempts: the messages wait. Bodies are at most 256 KiB,
encrypted at rest; messages are kept for the queue's retention (at most 7 days); a `dedup_id`
suppresses duplicates for 24 h.

Successful queue/alarm mutations wait for `WAITAOF 1 0 5000` on the same connection as the
write: the local AOF must confirm fsync before success is returned. This includes publishing,
claiming, acknowledging/retrying messages, and setting/deleting alarms. It confirms local
disk persistence under the storage's fsync guarantees, with no required replicas; it does not
make handler effects exactly once or protect against node/volume loss.

If this acknowledgment is missing, insufficient, or cannot be obtained, the operation can
already have applied: HTTP 503 `durability_unknown`, with `x-should-retry: false`. Clients
must not automatically treat it as an unapplied operation. Retry a send only with the same
`dedup_id` for that logical message (each message needs its own stable id in a batch); within
the 24-hour window it returns the original message id without extending the original dedup
expiry. A batch is validated before writes, but a failed execution may have partially applied.
Consumers still need idempotent effects. For alarms, read the key to reconcile pending state;
setting/deleting it cannot undo a delivery already accepted by the handler. The Cloudflare
compatibility API uses code `15000` for this error and sends the same no-retry header.

Alarms are named, per environment (like a Durable Object's alarm, one per key): setting a key
again moves it, deleting it cancels it. When it is due the platform POSTs it to the
environment's **alarm target** (a service and a path). A failed alarm (non-2xx, timeout) is
retried up to 6 times, 2 s, 4 s, ... 64 s apart, then kept in the failed alarms list.

### Queue management

Under `/orgs/{org}/projects/{project}/environments/{env}`. Queue routes answer 404
`capability_disabled` while `queues` is off for the project, alarm routes while `alarms` is
off. Routes that read or write messages or alarms answer 503 `unavailable` while the project's
Valkey is not `ready`; definitions can be listed and changed regardless.

Queue object: `{name, mode, consumer_service_id, consumer_service_name, path, max_batch_size,
max_batch_timeout, concurrency, max_attempts, timeout_seconds, retention_seconds,
route_to_consumers, created_at, updated_at, stats}`.

- `name`: `^[a-z0-9][a-z0-9_-]{0,62}$`, unique per environment; it is what apps use.
- `mode`: `push` (the platform POSTs batches to `consumer_service_id` at `path`) or `pull`
  (apps fetch with `/v1/queues/{q}/messages/pull`; `consumer_service_id` and `path` are empty).
- `consumer_service_id`: a service of the project (not a database); its instances in the same
  environment receive the batches. `path`: starts with `/`, at most 512 bytes, may carry a query.
- `max_batch_size` 1–100 (default 10) messages per batch; `max_batch_timeout` 0–60 seconds
  (default 5): how long a partial batch waits for more messages.
- `concurrency` 1–100 (default 10): batches in flight at once for the queue, across all nodes.
- `max_attempts` 1–20 (default 5), `timeout_seconds` 1–900 (default 30) for one delivery,
  `retention_seconds` 3600–604800 (default 604800).
- `route_to_consumers` (default `false`): regional projects only (see "Regional queues" below; a
  project that is not regional stores it and nothing changes). A send without `region` whose node's
  own cell has no consumer of this queue goes to the nearest cell that has one. **Off by default
  because it moves messages across regions.**
- `stats` (null when the Valkey is not ready): `{ready, in_flight, delayed, dead, delivered_1h,
  failed_1h}`: messages waiting for delivery, delivered or pulled and not yet settled, waiting
  for their delay or retry, in the DLQ; messages delivered and failed in the last 60 minutes.

| Method | Path | Body / notes |
|---|---|---|
| GET | `.../queues` | viewer: `{items: [queue], next: ""}`, sorted by name |
| POST | `.../queues` | member: `{name, mode, consumer_service_id?, path?, max_batch_size?, max_batch_timeout?, concurrency?, max_attempts?, timeout_seconds?, retention_seconds?, route_to_consumers?}` → 201 queue. 409 `conflict` (field `name`) for a taken name; 429 `quota_exceeded` past 20 queues in the environment; 422 `invalid` with `field`. Audited `queue.create` |
| GET | `.../queues/{name}` | viewer: queue plus `series`: 60 items `{minute, published, delivered, failed}` (oldest first; `minute` RFC 3339) |
| PATCH | `.../queues/{name}` | member: any of the settable fields except `name` → queue. Audited `queue.update` with the changed field names |
| DELETE | `.../queues/{name}` | member: 204. Deletes the definition and every message and DLQ entry of the queue in this environment. Audited `queue.delete` |
| POST | `.../queues/{name}/messages` | member: send a message as an app would: `{body, content_type?, delay_seconds?, dedup_id?}` (below) → 201 `{id, deduplicated}`, plus `region` (the cell it went to) while the project is regional. `?region=` picks the cell (below). Audited `queue.send` (`{queue, id, region?}`, never the body) |
| GET | `.../queues/{name}/messages/{id}` | member: `{id, attempts, published_at, state, body, content_type, last_status, last_error, reason, dead_at}`; `state` `ready`, `in_flight`, `delayed` or `dead`. 404 when the message is gone (delivered, purged or expired) |
| GET | `.../queues/{name}/deliveries?limit=` | viewer: the newest delivery records, at most 200 kept per queue, one per message and attempt: items `{message_id, attempt, source, result, status, duration_ms, error, at, node_id}`; `result` is `ok` (acknowledged by a 2xx answer), `failed` (a non-2xx answer, a timeout, a reset: `error` says which), `retry` (the consumer asked for a retry), `dead` (that failure used the last attempt), `ack` (pull), `expired` (not answered or acknowledged in time); `status` the HTTP status (0 when there was none). `limit` 1–200 (default 50) |
| GET | `.../queues/{name}/dlq?limit=&cursor=` | viewer: newest first, items `{id, attempts, reason, last_status, last_error, published_at, dead_at, size}`; no body (members read it with GET `messages/{id}`). `reason` `max_attempts` or `expired`. `limit` 1–200 (default 50); `next` is an opaque cursor |
| POST | `.../queues/{name}/dlq/replay` | member: `{ids: [...]}` or `{all: true}` → `{replayed}`: the messages go back to the queue with their attempts reset. Audited `queue.dlq_replay` (`{queue, count}`) |
| POST | `.../queues/{name}/dlq/purge` | member: `{ids: [...]}` or `{all: true}` → `{purged}`. Audited `queue.dlq_purge` |

**Regional projects** (`capabilities.valkey.mode` `regional`): every queue route above takes `?region=`
to work on one Valkey cell ("" or the home region: the home cell): the list and `GET {name}` read
that cell's `stats` (and `series`), `messages/{id}`, `deliveries`, `dlq`, `dlq/replay`, `dlq/purge`
and a test message `messages` act on that cell only (message ids, dedup ids, the daily limit and
the memory limit are the cell's own). A region the project has no cell in is 404 `not_found`, a
malformed one 422 `invalid`, a cell that is not `ready` 503 `unavailable` on the data routes (the
list and `GET {name}` answer 200 with `stats` null instead), a preview with a non-home region
422 `invalid`. The alarm routes below take no region: alarms live in the home
cell. The queue view adds, only for a regional project, `region` (the cell `stats` are of),
`cells`: `[{region, home, status, stats, has_consumer}]` (every cell with its own stats; for a push
queue `has_consumer` is whether a healthy instance of the consumer runs on a node that uses that
cell, `null` for a pull queue) and `warnings`: one sentence per ready cell a push queue has no
consumer in (messages sent there wait). Deleting a queue deletes its messages in every cell.

Alarms of the environment:

| Method | Path | Body / notes |
|---|---|---|
| GET | `.../alarms?limit=&cursor=` | viewer: `{target, stats, items, next}`. `target` is `{consumer_service_id, consumer_service_name, path, timeout_seconds, updated_at}` or null (no target: due alarms wait). `stats` like a queue's (`delayed` = pending alarms, `dead` = failed alarms; null when the Valkey is not ready). `items`: pending alarms by due time `{key, scheduled_time, id}` (`scheduled_time` RFC 3339). `limit` 1–200 (default 50) |
| PUT | `.../alarms/target` | member: `{consumer_service_id, path, timeout_seconds?}` → the GET shape. Audited `alarm.target` |
| DELETE | `.../alarms/target` | member: 204; due alarms wait until a target is set again. Audited `alarm.target` |
| DELETE | `.../alarms/{key}` | member: cancel → 204; 404 `not_found`. Audited `alarm.cancel` (`{key}`) |
| GET | `.../alarms/deliveries?limit=` | viewer: like a queue's deliveries; `source` `alarm` |
| GET | `.../alarms/dead?limit=&cursor=` | viewer: failed alarms like a queue's DLQ, plus `key` |
| GET | `.../alarms/messages/{id}` | member: a failed or pending alarm with its `data` as `body` |
| POST | `.../alarms/dead/replay` | member: `{ids}` or `{all: true}` → `{replayed}` (fired again at once, retries reset). Audited `alarm.dead_replay` |
| POST | `.../alarms/dead/purge` | member: `{ids}` or `{all: true}` → `{purged}`. Audited `alarm.dead_purge` |

Message bodies and alarm data are readable by members (like KV values): do not put secrets in
them.

### Queues and alarms from an app

When `queues` or `alarms` is on, every service container also gets `BERTH_SIGNING_SECRET`
(write-only, redacted from logs): 64 hex characters, one per (project, environment), the same
secret Cron signs with. The app API is on the config listener: `$BERTH_CONFIG_URL` with
`Authorization: Bearer $BERTH_CONFIG_TOKEN`, like `/v1/kv` (only on the agent; the panel has
no fallback). `{q}` is the queue name; the environment is the one the request comes from, so a
preview sends to and consumes its own queues and alarms, never production's. The request and
response fields follow Cloudflare's Queues REST API (`content_type`, `delay_seconds`,
`batch_size`, `visibility_timeout_ms`, `lease_id`); the SDKs (`@evumi/berth`,
`github.com/evumi/berth/sdk/go/berth`) wrap them the way Workers bindings look. The same
listener also serves Cloudflare's own REST paths and envelope at `$BERTH_CONFIG_URL/client/v4`
("Cloudflare Queues compatibility", below), for code that already uses a Cloudflare client.

| Method | Path | Body → answer |
|---|---|---|
| POST | `/v1/queues/{q}/messages` | `{body, content_type?, delay_seconds?, dedup_id?, region?, spill?}` → 201 `{id, deduplicated}` (regional projects add `region` and, after a spill, `spilled_from`) |
| POST | `/v1/queues/{q}/messages/batch` | `{messages: [{body, content_type?, delay_seconds?, dedup_id?}, ...at most 100], delay_seconds?, region?, spill?}` (the outer delay applies to messages without their own; `region` and `spill` apply to the whole batch) → 201 `{items: [{id, deduplicated}]}`. Validation is all or nothing |
| POST | `/v1/queues/{q}/messages/pull` | `{batch_size?: 1–100 (10), visibility_timeout_ms?: 1000–43200000 (30000), region?}` → 200 `{messages: [{id, lease_id, body, content_type, attempts, timestamp_ms}]}` (maybe empty). Only `pull` queues (409 `conflict` otherwise). A message not acknowledged within the visibility timeout is delivered again with a new `lease_id` |
| POST | `/v1/queues/{q}/messages/ack` | `{acks: [{lease_id}], retries: [{lease_id, delay_seconds?}]}` (at most 100 each; a bare string is taken as a `lease_id`) → 200 `{acked, retried, dead}`. A lease that expired (the message was handed out again) or is unknown is ignored. Retries without `delay_seconds` use the backoff; a message out of attempts goes to the DLQ |
| PUT | `/v1/alarms/{key}` | `{scheduled_time, data?}`: `scheduled_time` a Unix time in milliseconds (or an RFC 3339 string), at most 365 days ahead (a past time fires at once); `data` any JSON value (at most 256 KiB) → 200 `{key, scheduled_time, replaced}`. One alarm per key: setting it again replaces the pending one |
| GET | `/v1/alarms/{key}` | → 200 `{key, scheduled_time, data}`; 404 `not_found` when none is pending (it fired or was deleted) |
| DELETE | `/v1/alarms/{key}` | → 204 (also when there was none) |

- `content_type` `json` (default: `body` is any JSON value), `text` (`body` is a string) or
  `bytes` (`body` is a base64 string). At most 256 KiB after decoding. Cloudflare's `v8` is not
  supported (400).
- `delay_seconds` 0–604800 (7 days). `dedup_id` 1–200 characters: the same `dedup_id` on the same
  queue within 24 h returns the first message's id with `deduplicated: true`, creates no new
  message, and keeps the original dedup expiry. Keep it stable when retrying an uncertain send.
- `region`, `spill` (regional projects; see "Regional queues" below). An agent that predates
  regional cells ignores both fields, so a send meant for another region would go to the home
  cell: upgrade the agents before relying on them.
- Alarm `{key}`: `^[A-Za-z0-9._:@-]{1,200}$`.
- Errors as `/v1/kv`: 401 `unauthorized`, 404 `capability_disabled` (queues off for the queue
  routes, alarms off for the alarm routes), 404 `not_found` (no such queue in this
  environment), 400 `bad_request`, 413 `too_large`, 429 `rate_limited` (the 200/s bucket shared
  with config and KV), 429 `quota_exceeded` (the environment's messages and alarms per day,
  default 100,000), 503 `unavailable` (Valkey not running yet), 503 `durability_unknown`
  (`x-should-retry: false`; the mutation may have applied), 507 `queue_full` (the project's
  Valkey memory limit is reached; nothing is evicted), 502 when a read cannot reach Valkey.

### Regional queues

When the project's KV store is `regional` (one Valkey cell per region; `PUT .../valkey/mode`),
the agent on each node uses the cell of **its own region** (the panel picks it per node: the cell
in the node's region, else the first ready region in the project's order, else home), so a send
is stored in, and a push consumer receives from, the cell of the node it runs on. Apps change
nothing. What they can add:

- `region` on a send, a batch or a pull: the cell of that region instead of the node's own. Only
  the regions the panel listed for the project (its ready cells) are accepted: anything else is
  400 `invalid_region` (the message names the valid ones). A project that is not regional has no
  regions: 400 `invalid_region`. The message waits in that cell for the consumers that run in that
  region.
- `lease_id` of a pull from another cell is `<region>@<lease>`; pass it to `ack` as it is.
- `spill: true` on a send or a batch without `region`: when the node's own cell cannot take the
  messages (`durability_unknown`, the Valkey does not answer; not `quota_exceeded`, not
  `queue_full`), they are stored in the next cell of the project's region order and the answer
  carries `region` (where) and `spilled_from`. **This lets the message leave its region**, so it
  is off by default; a spilled message may be delivered twice. A send that names a `region` never
  spills.
- **Routing to consumers** (`route_to_consumers: true` on the queue definition, default off): a
  send (or batch) **without `region`** from a node whose own cell has no consumer of the queue
  goes to the nearest ready cell that has one, in the project's region order (the same order the
  fallback of a node without a cell uses), and the answer carries `region` like an explicit
  `region`. A cell **has a consumer** when a push queue's consumer service has a healthy instance
  on a node that uses that cell (the cell is chosen by the node's region as above, so an instance
  on a node of a region without a cell counts for the cell that node falls back to), or, for a
  pull queue, when some client pulled from that cell within the last 5 minutes (every pull leaves
  a marker in the cell it pulled from). When the node's own cell has a consumer, or no cell has
  one, or the queue is not set, the send stays in the node's own cell as before. A send that
  names a `region` is never re-routed; `spill` still applies to the cell the send was routed to
  (`spilled_from` names it). It **lets messages leave their region**, which is why it is a
  per-queue opt-in. The panel recomputes the cells that have consumers with each configuration
  push (at the latest the one-minute reconcile; a queue change and a node changing region push at
  once), so right after a consumer appears or goes away a send
  may still use the previous answer. Agents without regional cells ignore the setting.
- Everything the cell holds is its own: `dedup_id` (24 h) deduplicates within a cell only, the
  daily message limit (`--queue-messages-per-day`) is per environment *and cell*, the memory limit
  is the cell's, delayed messages come due in the cell they were sent to.
- **Alarms** (`/v1/alarms`) are **always in the home cell**, from any node: one alarm per key
  needs one store. A node outside the home region reads and writes them across regions, and a
  consumer in any region receives due alarms from the home cell. The home region being
  unreachable makes alarms unavailable.

### Push delivery

The agent on a node that runs an instance of the consumer (in the same environment) POSTs to
that instance directly (no public domain needed). Every platform request carries
`Berth-Signature: t=<unix seconds>,v1=<hex>` where `v1` is the lowercase hex HMAC-SHA256 with
the key `BERTH_SIGNING_SECRET` (its bytes as they are) over `<t>.<raw body>`, and
`Berth-Source` (`queue`, `alarm`, or `cron` for Cron HTTP targets). Verify on the raw body,
compare in constant time, reject a `t` more than 5 minutes away. Redirects are not followed.

A queue batch (`Berth-Source: queue`, `Berth-Queue: <name>`, `Content-Type: application/json`):

```json
{"queue": "emails", "messages": [
  {"id": "msg_…", "timestamp": 1761470000000, "body": {"to": "a@example.com"}, "attempts": 1, "contentType": "json"}
]}
```

`body` is the JSON value (`json`), the string (`text`) or base64 (`bytes`); `timestamp` the
send time in Unix milliseconds; `attempts` starts at 1. The answer settles the batch:

- 2xx with an empty body (or not JSON): every message is acknowledged.
- 2xx with `{"acks": [id], "retries": [{"id", "delaySeconds"?}], "ackAll": true, "retryAll":
  {"delaySeconds"?}, "failed": true}` (all optional): `retryAll` retries every message not in
  `acks`; otherwise the `retries` are retried and every other message is acknowledged (implicit
  ack). `failed` counts the retried messages as failures.
- Anything else (non-2xx, a timeout, a reset): every message is retried with the backoff. The SDK
  handlers answer 500 when the queue handler fails, unless it acknowledged messages before: then
  they log the error and answer 200 with those `acks`, `retryAll` and `failed`, so only the
  others come back.

An alarm (`Berth-Source: alarm`, `Berth-Alarm-Key: <key>`): `{"key", "scheduledTime" (Unix ms),
"data", "retryCount", "isRetry"}`; 2xx acknowledges it.

### API tokens

Project API tokens let code outside Berth (or outside the panel's session) reach one
environment's queues through the Cloudflare-compatible API below. A token belongs to a project,
is scoped to **one environment** and to a set of **permissions**, may expire, is shown **once**,
is stored as its SHA-256 only, and can be revoked. The secret is `bat_` followed by 43 base64url
characters (256 random bits); the API shows its first 12 characters as `prefix`.

Permissions: `queues:send` (push and bulk push) and `queues:consume` (pull and ack; Cloudflare's
pull consumers need read and write for the same reason: acknowledging mutates the queue).

Under `/orgs/{org}/projects/{project}`:

| Method | Path | Body / notes |
|---|---|---|
| GET | `.../api-tokens` | viewer: `{items: [token], next: ""}`, newest first. Revoked tokens are not listed; expired ones are (with `expires_at` in the past) |
| POST | `.../api-tokens` | member: `{name, environment_id, permissions, expires_in_days?}` → 201 `{token, secret}` with `Cache-Control: no-store`. `name` 1–64 characters on one line; `environment_id` an environment of this project (422 `invalid` otherwise); `permissions` a non-empty subset of `queues:send`, `queues:consume`; `expires_in_days` 1–3650, or null / absent for no expiry. 429 `quota_exceeded` past 50 tokens per project that are not revoked. Audited `api_token.create` (`{id, name, environment_id, permissions, expires_at}`, never the secret) |
| DELETE | `.../api-tokens/{token}` | member: revoke → 204 (also when it was revoked already). Takes effect on the next request. Audited `api_token.revoke` |

Token object: `{id, name, environment_id, environment_name, permissions, prefix, created_by,
created_by_email, created_at, expires_at (null: never), last_used_at (null: never; updated at
most once a minute)}`. Deleting the environment or the project deletes its tokens.

### Cloudflare Queues compatibility

The message endpoints of Cloudflare's Queues REST API, so code that talks to Cloudflare Queues
over HTTP from outside a Worker (curl, `fetch`, the official `cloudflare` SDKs) works against
Berth by changing **only the base URL and the token**. Verified against the Cloudflare API
reference ([Push Message](https://developers.cloudflare.com/api/resources/queues/subresources/messages/methods/push/),
[Push Message Batch](https://developers.cloudflare.com/api/resources/queues/subresources/messages/methods/bulk_push/),
[Pull Queue Messages](https://developers.cloudflare.com/api/resources/queues/subresources/messages/methods/pull/),
[Acknowledge + Retry Queue Messages](https://developers.cloudflare.com/api/resources/queues/subresources/messages/methods/ack/)),
the [pull consumers guide](https://developers.cloudflare.com/queues/configuration/pull-consumers/),
the [error codes](https://developers.cloudflare.com/queues/reference/error-codes/) and
[limits](https://developers.cloudflare.com/queues/platform/limits/), and the official npm SDK
`cloudflare` 7.3.0 (`client.queues.messages.push / bulkPush / pull / ack`), which
`sdk/cf-compat-test` runs against the handler (`TestOfficialCloudflareSDK`).

Two places serve it, with the same handler (`internal/queues/cfcompat`):

| | Base URL | Token | Environment |
|---|---|---|---|
| Apps inside Berth | `$BERTH_CONFIG_URL/client/v4` (the agent, next to `/v1/queues`) | `Bearer $BERTH_CONFIG_TOKEN` (both permissions) | the one the request comes from, as for `/v1/queues` |
| Anything else | `<panel URL>/client/v4` | `Bearer <API token>` | the token's |

With the SDK: `new Cloudflare({ apiToken, baseURL: '<panel URL>/client/v4' })`.

- `{account_id}`: any value is accepted. Put the **project id** there (the Queues page shows
  it): a Berth project id (`prj_` + 20 characters) that is not the token's project answers 404
  (`7003`), like an account the token cannot reach.
- `{queue_id}`: the queue **name** (Berth queues have no separate id). `_alarms` is not a queue.
- The panel runs the operations through the project Valkey's agent as the admin user (the
  management path), always inside the environment's prefix; Valkey is never exposed.

| Cloudflare | Berth |
|---|---|
| `POST .../messages` `{body, content_type?, delay_seconds?}` | push. Answer `{"success": true, "errors": [], "messages": [], "result": {}}` |
| `POST .../messages/batch` `{messages: [{body, content_type?, delay_seconds?}], delay_seconds?}` | bulk push; the outer `delay_seconds` applies to messages without their own; validation is all or nothing. `result: {}` |
| `POST .../messages/pull` `{batch_size?, visibility_timeout_ms?}` | lease up to `batch_size` (default **5**, 1–100) messages for `visibility_timeout_ms` (default 30 000, 1 000–43 200 000). `result: {messages: [{id, lease_id, body, attempts, timestamp_ms, metadata}], message_backlog_count}` |
| `POST .../messages/ack` `{acks: [{lease_id}], retries: [{lease_id, delay_seconds?}]}` | settle leases. `result: {ackCount, retryCount, warnings}` |
| `body` with `content_type` `json` (default) | any JSON value |
| `content_type` `text` | a string, kept as UTF-8 |
| `content_type` `bytes` | a base64 string (standard alphabet), stored as bytes |
| `content_type` `v8` | 400 `10203` "v8 serialization is only available between Workers" |
| pulled `body` | `text`: the string; `json` and `bytes`: base64 of the JSON text / the bytes (as Cloudflare's pull consumers receive them; decode, then `JSON.parse` for json) |
| pulled `metadata` | `{"CF-Content-Type": "json" \| "text" \| "bytes", "CF-sourceMessageSource": "api"}` |
| `id` | the Berth message id (`msg_…`) |
| `lease_id` | the Berth lease `<message id>.<attempt>` (opaque to clients) |
| `attempts` | deliveries so far, starting at 1 |
| `timestamp_ms` | when the message was sent, Unix ms |
| `message_backlog_count` | ready + in flight + delayed (dead letters excluded) |
| `retries[].delay_seconds` | delay before the message is visible again; absent: the queue's backoff (10 s doubling). A message out of attempts goes to the DLQ and still counts in `retryCount` |
| `warnings` | `{lease_id: reason}` for each lease that settled nothing (expired and handed out again, already settled, unknown, malformed) |
| Pull from a queue with a Worker consumer | pull from a `push` queue: 409 `10207` "queue … has a push consumer …; switch it to pull". Pushing to a push queue works (it is delivered by POST as usual) |

Errors use Cloudflare's envelope, `{"success": false, "errors": [{"code", "message"}],
"messages": [], "result": null}` (the SDKs raise `BadRequestError`, `NotFoundError`, ... with
`errors[0].code`):

| HTTP | Code | When |
|---|---|---|
| 400 | 10107 | the queue id is not a queue name |
| 400 | 10203 | `content_type` not `json` / `text` / `bytes` (`v8` included), `delay_seconds` out of range |
| 400 | 10206 | a batch of 0 or more than 100 messages; more than 100 acks or retries |
| 400 | 10207 | the body does not match the schema (a missing `body`, a text body that is not a string, bad base64, `batch_size` or `visibility_timeout_ms` out of range) |
| 400 | 10208 | the body is not JSON |
| 401 | 10000 | no `Authorization: Bearer` header |
| 403 | 10000 | the token is unknown, expired, revoked, or (node-local) not this environment's |
| 403 | 10106 | the token lacks the permission (`queues:send` / `queues:consume`) |
| 404 | 7003 | another project's id as `account_id`; an unknown path |
| 404 | 10104 | no such queue in the environment, or `queues` is off for the project |
| 405 | 7001 | not POST |
| 409 | 10207 | pull from a push queue |
| 413 | 10204 | a message body above 256 KiB |
| 413 | 10205 | a request body above 1 MiB (push) or 4 MiB (batch) |
| 429 | 10250 | rate limited (`Retry-After`): panel 50 requests/s per token (burst 100), failed authentications 5/s per client address; node-local the 200/s bucket shared with config and KV |
| 429 | 10251 | the project's Valkey memory limit is reached |
| 429 | 10253 | the environment's daily message limit is reached |
| 501 | 7003 | `messages/peek` and `messages/purge` (not supported; use the queue's page) |
| 503 | 15000 | `durability_unknown`: a mutation may have applied but local AOF persistence was not confirmed; `x-should-retry: false`, no automatic SDK retry |
| 502 / 503 / 504 | 15000 | the project's Valkey is not running yet (503, `Retry-After: 5`), did not answer (502) or timed out (504) |

Differences from Cloudflare:

- Limits are Berth's: a message body up to **256 KiB** (Cloudflare: 128 KB), `delay_seconds` up
  to **7 days** on send and retry (Cloudflare: 24 h), a batch request up to 4 MiB (Cloudflare:
  256 KB), messages per environment and day (default 100,000).
- An ack after the visibility timeout settles nothing once the message was handed out again (or
  put back by the 5-second tick); it is reported in `warnings`. Cloudflare accepts late acks.
- Push and batch answer `result: {}`; Cloudflare's optional best-effort `metadata.metrics` is not
  returned. `message_backlog_count` is returned by pull.
- `dedup_id` (Berth's 24 h deduplication) is accepted on push and batch messages as an extension.
- Queue management (create, list, consumers, purge), `peek` and `purge` are not part of this
  layer: use the panel API or UI. API tokens are Berth's own (create them in the project
  settings), not Cloudflare tokens.

## CPU reservation contract

`Service.resources` adds `cpu_request_milli` (millicores). Omitted or `0` inherits
`min(100, cpu_milli)`; positive values must not exceed the hard CPU limit. `cpu_milli`
continues to set Docker's hard cap. CPU reservation controls placement and relative CPU weight,
not measured utilization or a dedicated core.

`GET /orgs/{org}/quota` returns `cpu_accounting: "requests" | "limits"` and both
`usage.cpu_request_milli` and `usage.cpu_milli`. Only CPU quotas inherited from worker capacity
use requests. Explicit organization/platform CPU quotas continue to cap the sum of limits.
Configured services, including stopped ones, remain part of this organizational footprint;
node allocation counts only starting/healthy/draining instances across all organizations.

`/nodes/resources` adds nullable `cpu_limit_milli` to each node and its summary, alongside
`allocated.cpu_milli` / `available.cpu_milli`, which use CPU reservations. New instances persist
an immutable `resources` snapshot; legacy instances fall back to their service configuration.
CPU placement keeps 10% of each worker's reported CPU for platform processes and atomically
reserves the remainder before starting replicas. Rolling/bluegreen need space for overlap;
recreate may reuse only the capacity of the instances it will actually stop.

## Memory reservation and priority contract

`Service.resources` also takes `memory_request_mb` (MiB) and `memory_priority`. Both take part in
PATCH like the other resource fields.

- `memory_request_mb`: omitted or `0` reserves the whole `memory_mb`. Otherwise it must be between
  a quarter of `memory_mb` (rounded up) and `memory_mb` (422 `resources.memory_request_mb`), also
  when only the limit changes. Memory quotas, explicit or inherited, count replicas × reservation;
  `memory_mb` stays the container's hard limit.
- `memory_priority`: `low`, `normal`, `high`, or `""` (automatic: high for databases and platform
  services, normal for the rest). When a whole node is out of memory the kernel stops `low`
  containers first and `high` ones last. Previews always count as `low`. It applies to containers
  created after the change, on agents that know it.

`GET /orgs/{org}/quota` returns `usage.memory_request_mb` (what the quota counts) next to
`usage.memory_mb` (the sum of limits). `/nodes/resources` counts reservations in
`allocated.memory_mb` / `available.memory_mb`, and adds `memory_used_mb` / `memory_free_mb` to
each node and the summary: the whole node's measured memory from its last heartbeat, null when
not reported.

## Organization HTTPS certificates

See [DNS-PROVIDERS-AND-DB-TLS.md](DNS-PROVIDERS-AND-DB-TLS.md) for the scope model, zone
matching, provider sharing and the database external-access certificate; see
[PROJECT-HTTPS.md](PROJECT-HTTPS.md) for the underlying setup, wildcard depth and operational
limits (still accurate; only the scope moved from project to organization).

DNS providers and certificate requests are organization-scoped, not project-scoped: one
provider is shared by every project in the organization.

| Method | Path under `/orgs/{org}/https` | Contract |
|---|---|---|
| GET | `/` | member (`projects:read`): the organization's view. Below. |
| PUT | `/providers` | owner (`org:admin`): `{id?,name,kind,token?,key_id?,key_secret?,ttl?,propagation_timeout?}`. `kind`: cloudflare/alidns/tencentcloud/baiducloud/route53/digitalocean/hetzner. Token for Cloudflare/DigitalOcean/Hetzner (Hetzner Cloud API token); paired key fields for AliDNS/DNSPod/Baidu/Route 53 (`key_id` = access key ID, `key_secret` = secret access key). `ttl` (challenge TXT only, 300-86400 s, default 300) and `propagation_timeout` (30-300 s, default 120; the whole order has a 10-minute budget) are Baidu-only, sealed with the keys, and require the key pair (alone they are 400). On a key rotation, an omitted setting keeps its stored value. Omit credentials when editing to preserve them; kind cannot change. |
| POST | `/providers/{provider}/test` | owner; bounded read-only token/zone-list check, no TXT creation. Does not prove DNS write permission. A platform provider shared into this organization is visible but not testable here (404; only the platform itself tests it). |
| POST | `/certificates` | owner: `{provider_id?,names:[],project_id?}`, max 20 unique names, max 200 requests/organization. `provider_id` is optional: omitted, the organization's own providers and any providers the platform has shared into it are matched by DNS zone, longest suffix wins; no match is `422 no_provider_for_zone` (names the zone); more than one match is `422 ambiguous_provider` with `candidates: [provider_id]`, for the client to offer a choice. Using a shared platform provider additionally requires the name to be (or be covered by a wildcard of) a domain already added to one of the organization's services; otherwise `422 shared_name_not_owned` (a platform token proves the platform's control of the zone, not this tenant's right to any name in it). `project_id` only tags the request for display (which project page requested it); it does not affect matching or permissions. Existing same-provider names are skipped; a pending/failed request may be rebound by resubmitting with another provider, an in-progress/issued one is 409 (move it with PUT `/certificates/{certificate}/provider`). |
| POST | `/certificates/{certificate}/retry` | owner; failed request only, clears its local backoff while retaining global order limits. |
| PUT | `/certificates/{certificate}/provider` | owner: `{provider_id}` → the view. Changes which provider renews this certificate, for a zone that moved to another DNS host. An `issued`/`deploying` certificate keeps its status and keeps serving, no new order is placed, and its next renewal uses the new provider; a `failed`/`pending` request is queued again at once (`pending`, backoff cleared). The provider follows the same rules as a new request: the organization's own, or a platform provider shared into it for a name the organization owns (else 404, or `422 shared_name_not_owned`). 409 `conflict` while the certificate is `issuing` (the order in flight keeps its credentials). The same provider is a no-op. Audited `certificate.provider_changed`. |
| DELETE | `/providers/{provider}` | owner: optional query `replace_with=<provider_id>` → the view. Deletes one of the organization's own providers and its sealed credentials; a platform provider shared into the organization is 404 here. While certificate requests still use it: `409 provider_in_use` without `replace_with`; with it, those requests move to the replacement in the same write (same rules as the PUT above, 409 `conflict` if one is `issuing`) and then the provider is deleted. `422 invalid`, `field: replace_with`, when the replacement is the provider itself or not available here. Audited `dns_provider.deleted` with `{certificates, replaced_by?}`. |

`GET /` response:

```
{providers: [{id, name, kind, configured, updated_at, zones, zones_at,
              source?: "platform", shared?: true, shared_org_ids?: [org_id]}],
 certificates: [{id, provider_id, name, status, error, attempts, retry_at, updated_at,
                 project_id, not_after?, renew_after?}],
 scope: "org", base_domain, default_provider_id, deprecated?: true}
```

`providers` lists the organization's own providers first, then every platform provider shared
into it (`source: "platform", shared: true`), read-only: it has no credentials to show
(`configured` is always true for one of these) and cannot be edited or tested from this route.
`zones` is the provider's last known DNS zone list (from the last successful save or test;
`zones_at` its timestamp), used for the automatic provider match above; it is informational on
a shared provider. `shared_org_ids` is only present on the platform's own view of its providers
(`GET /platform/https/`, below), not here. `certificates` lists every request regardless of
which project (if any) created it; `project_id` is `""` for one created directly at the
organization level.

Writes require CSRF and generate value-free audit entries. At most 10 providers/organization.
Provider secrets use the organization DEK with organization-bound AAD (providers migrated from
the old per-project scope keep decrypting with their original project-bound AAD until next
edited, transparently). `pending → issuing → deploying → issued`, or `failed` with safe error
and retry time. Clients poll every 3 s while in progress, 30 s otherwise.

### Deprecated: per-project alias

`/orgs/{org}/projects/{project}/https...` (GET, PUT `/providers`, POST
`/providers/{provider}/test`, POST `/certificates`, POST `/certificates/{certificate}/retry`)
keeps working, reading and writing the same organization-scoped configuration as above. The
differences: GET's `certificates` is filtered to `project_id == ""` or `project_id ==
{project}` (never another project's), the response has `"deprecated": true`, and POST
`/certificates` records the URL's `{project}` as the request's `project_id` (the body's
`project_id`, if any, is ignored on this route). New clients use `/orgs/{org}/https` instead.

## Database workbench

### Existing data browser

`POST /orgs/{org}/services/{service}/data?environment={env}` (member, CSRF, no-store):
`{collection?,schema?,offset?,cursor?,database?}` → `{columns,rows,objects,more,cursor?}`.
Environment defaults to production when omitted. Browsing is limited to 120 requests per user per minute, independently of SQL execution and secret reveals; 429 includes `Retry-After` seconds.
Only a managed database and its own project environment are allowed; archived/archiving environments are rejected. The agent verifies all four org/service/environment/instance labels on the running container. The endpoint never accepts SQL, a host, port, credential or command from the caller.

Postgres/MySQL use fixed reads and read-only sessions/transactions; MongoDB streams batches and replaces documents over 4 KiB with an explicit message; Redis scans keys and displays bounded value samples; libSQL uses a 1-minute read-only token, never its admin token. SQL/Mongo pages contain at most 50 rows, offsets at most 10,000. Results cap at 512 KiB; larger SQL/Redis results fail without returning partial content (a Redis reply is also bounded by its number of elements, so a stream of tiny fields is refused as too large). One browser per container, 10 s including agent queue time, panel 15 s, and a container `timeout` watchdog kills CLI clients after 8 s (the image must contain it). Redis/libSQL reads use cancelable connections. Metadata pagination is best effort while data changes; this is a browser, not an export or interactive SQL console.

Audit stores only actor/service/environment and a chosen `database`, not rows, keys, query text or credentials. The database workspace automatically loads the table list and first table on entry, and reloads read-only browsing when the table/environment changes or refresh is requested. SQL execution remains explicit. Data clears when hidden/unmounted and never enters React Query or browser storage.


### Choosing a database

`GET /orgs/{org}/services/{service}/data/databases?environment={env}` (member, no-store; counts
toward the browsing limit) → `{databases: string[], default, supported, more}`: the databases of
the running instance the caller may open, at most 500 (`more`). Postgres, MySQL, MongoDB and Redis
only; libSQL has one database (422). Template and system databases are left out, and MongoDB's
`admin`, `config` and `local` are refused by name too (422). MongoDB's default is its
`MONGO_INITDB_DATABASE`, else `app`. MySQL connects as
the application user, so it lists what that user was granted. Redis lists index 0 and every index
that holds keys.

`database` in the `/data` and `/query` bodies opens one of them; without it both use `default`.
The web client keeps the choice in the page URL (`?db=`).
An unknown or unusable name fails like any other engine rejection.

An instance can serve other projects of the organization (org-shared databases). The database or
Redis index created for another project's application is listed and opened only by a caller who may
query production databases in that project; for anyone else it is 404 `not_found`, as is a
`t_shared_…` database whose link no longer exists. A Redis index keeps that owner after the
application is unlinked or deleted, because its keys stay, until the index is given to another
application, which happens only when no clean index is left. A Redis restored from a backup as a
new service keeps the same owners. Indexes released before this was recorded are not known and count as the instance's
own. The panel checks this on every request.

`supported: false` (with an empty list) means the node's agent is offline or does not advertise
`Hello.db_select`. Such an agent would ignore the name and use the default database, so a request
that names one is refused with 503 before anything is sent.

### SQL execution

`POST /orgs/{org}/services/{service}/query?environment={env}` accepts
`{sql, mode?: "read" | "write", confirm_write?: boolean, database?: string}`. Environment defaults to production.
Session and CSRF are required; viewers are forbidden. Members and owners can use `read`
(default); `write` requires an owner and `confirm_write: true`, including in previews.
The UI additionally confirms production writes. Only PostgreSQL, MySQL and libSQL are supported.
Unknown fields (including host, credentials and commands) are rejected. The existing `/data`
contract is unchanged.

200 returns `{columns: string[], rows: (string | null)[][], affected_rows: number,
truncated: boolean, duration_ms: number, mode: "read" | "write"}`. SQL NULL is JSON null;
non-null values are display strings (PostgreSQL uses its native text representation, including
arrays and bytea; MySQL binary columns use `0x`-prefixed hex while text columns remain text;
libSQL blobs are base64). The top-level columns and rows arrays are never null.
At most 200 rows and 512 KiB JSON; `truncated` indicates omitted rows (past the row limit or the
byte budget), not a rollback.
`affected_rows` is the number of changed rows; reads report zero.
SQL is at most 32 KiB. Workbench limits are independent of secret reveals: 60 SQL
requests and 120 browsing requests per user per minute, across organizations and services.
A rejected request returns 429 `rate_limited` with `Retry-After` in seconds. One query/browser per
container. Agent budget is 10 s including queue time, connections 8 s, panel 15 s.
Postgres also has an 8 s statement timeout and 1 s lock timeout. Results are no-store and
must remain ephemeral UI state, never browser storage/query caches. Cancellation closes the
connection/request; it cannot undo a write already committed. No automatic retries.

Only one SELECT, read-only WITH, INSERT, UPDATE or DELETE is supported. DML requires write
mode; mutations inside WITH, DDL, transaction control, administrative/client commands,
comments, dollar quoting and backslash escapes are rejected with 422 `invalid`, field `sql`.
Read-mode function calls are limited to common pure aggregate, string, numeric, date/time,
JSON and window functions (for example COUNT/SUM/AVG/MIN/MAX, COALESCE/NULLIF/CAST,
LOWER/UPPER/LENGTH, now(), date_trunc(), jsonb_build_object(), row_number()), plus reserved
keywords that can precede a group or subquery (AND/OR/NOT, CASE/WHEN, FROM/JOIN/ON,
ARRAY/ROW, …); quoted and schema-qualified calls are refused. This intentionally conservative
subset may reject otherwise valid SQL. PostgreSQL/MySQL
use native protocol prepared single statements inside real read-only transactions; libSQL
uses a one-minute `ro` token (`rw` only for confirmed owner writes). The SQL filter is an
additional restriction, not the read-only enforcement. Existing database views, operators,
triggers and extensions remain trusted database code; this is not a sandbox for malicious
database administrators or externally side-effecting installed functions.

Read SQL failures are sanitized 422; a read whose first row alone exceeds 512 KiB is 422 (a read
that exceeds 200 rows/512 KiB after that returns the rows that fit with `truncated: true`) and a
read timeout is 504 `query_timeout`. Unavailable/old agents are 503. Engine rejections that
cannot have committed a single statement (syntax error, missing table/column/function,
insufficient database privilege) return 422 `invalid` or 403 `database_permission`. Agent
responses that explicitly reject before execution return 422 `invalid`, 409 `database_busy`,
or 503 `unavailable`; these requests did not execute. Other write failures after dispatch
(including a result too large, cancellation, disconnect, or lost commit acknowledgment) return 503 `write_outcome_unknown` with `X-Should-Retry: false`: changes may have
committed; inspect before retrying. This deliberately includes failures that may actually
have rolled back. Successful writes return only after commit acknowledgment (libSQL executes
one autocommit statement). Audit `database.query_requested` records actor, service,
environment ID, mode and a chosen `database` before dispatch; no SQL, row values, credentials or engine errors.


### Platform preview HTTPS

Platform-admin-only `/platform/https` exposes the same GET, PUT `/providers`, POST
`/providers/{provider}/test`, POST `/certificates`, POST
`/certificates/{certificate}/retry`, PUT `/certificates/{certificate}/provider` and DELETE
`/providers/{provider}` actions as organization HTTPS above. It additionally
exposes PUT `/default-provider` with `{provider_id, rebind_certificates?}` (an empty
`provider_id` disables automatic new requests) and PUT `/db-certificate` (below). Changing
the default provider alone only affects new requests; with `rebind_certificates: true` the
requests on the previous default provider move to the new one in the same write, as PUT
`/certificates/{certificate}/provider` does for one (409 `conflict` if one is `issuing`).
Deleting the default provider needs `replace_with` (else `409 provider_in_use`), and the
replacement becomes the default. A provider that organizations' certificates still renew
through, by sharing, cannot be deleted even with a replacement: `409
provider_shared_in_use` until those organizations move their certificates. The GET response includes `scope: "platform"`,
`base_domain`, `default_provider_id` and `db_certificate` (below); its `providers` are the
platform's own only (nothing is "shared into" the platform) but each one's `shared_org_ids`
is included, unlike an organization's view of its own providers. Organization/project
responses have `scope: "org"` and never list platform credentials or requests. All writes
require CSRF and platform-scoped audit records. Other org owners receive 403.

`PUT /platform/https/providers` additionally accepts `shared_org_ids: [org_id]` (whole-list
replace; the field absent keeps the saved list, `[]` revokes every share): which organizations
may use this provider for their own certificate requests without adding their own credentials
(see "Organization HTTPS certificates" above for the zone-matching and name-ownership rules
that apply when they do). Every id must be an existing organization, or the write is `422
invalid`, field `shared_org_ids`, and nothing is saved or shared. Revoking a share does not
affect a certificate that organization already has issued through it (it keeps renewing); only
new requests are refused.

`GET /platform/orgs` (platform-admin-only) lists every organization — `{items: [{id, name,
slug, created_at}], truncated?}`, sorted by name — so the admin UI can build `shared_org_ids`
above as a checklist instead of a free-text org id field. It is not paginated: past 500
organizations it truncates and adds `truncated: true` rather than growing unbounded.

`PUT /platform/https/db-certificate` `{enabled}` → `{enabled, status, reason?, error?}` turns
the automatic `*.db.<base domain>` wildcard certificate on or off — the certificate database
external access's `tls_issuer: "platform"` depends on (see "Database connection and external
access" above). `status` is derived, never stored: `"issued"` while a valid certificate exists
(disabling stops nothing already issued), `"pending"` or `"failed"` from the matching request's
state, otherwise `"off"`. `reason` is a fixed code: `not_enabled`, `no_default_provider`
(enabled, but nothing can issue it), `no_base_domain`, `issuing` or `failed`; `error` is the
request's last error (platform admins only).
Audited `platform.db_certificate.set`.

`GET /platform/https/records` is the platform-admin-only unified certificate inventory. It
returns `{items, next: ""}` with one row per stored certificate/request, including pending
domains without a certificate. Rows expose names, platform/project ownership, organization and project names,
usage (`platform`, `preview`, `service`, `storage`), issuance status, issuer, validity/renewal
times, safe failure/retry information and associated hostnames. A wildcard remains one row
even when multiple domains use it. A failed renewal retains the still-valid certificate's
expiry information. Responses use `Cache-Control: no-store` and never include PEM, private
keys, encrypted payloads or DNS credentials. This read-only aggregation does not change
provider ownership, certificate selection or project authorization; project APIs remain
compatible. The UI keeps the complete record list under Platform → Certificates while
domain pages retain their current TLS status and details.

Platform settings are persisted separately from tenant projects and encrypted with the
platform master key using provider-bound AAD. The automatic provider creates one wildcard
request for each observed generated-domain parent, including new organizations. There is a
500-request platform limit. Only names under the configured preview base domain are accepted.
Project requests reject the platform namespace and wildcard names covering reserved hosts.
Generated-domain certificate selection ignores tenant certificates and switches from a valid
legacy HTTP-01 leaf only after the managed platform certificate is valid. Domain certificate
metadata includes `scope: "platform" | "project"`; no provider metadata or secrets are exposed
through a tenant domain response. Disabling/changing the default leaves existing certificates
and their renewal provider intact. The panel login hostname retains its panel-domain workflow.

## Object storage

Object storage is an opt-in project capability (`storage`). Reading the capability or its
page does not create a service. Enabling it creates one managed VaultS3 source, or verifies
and attaches a VaultS3 service already in the same project. `GET .../capabilities` includes
`storage: {enabled}`. `PUT .../capabilities/storage` delegates to storage provisioning rather
than setting a flag alone. The dedicated enable form also accepts attachment credentials.

All paths below start at `/orgs/{org}/projects/{project}/storage`. Optional
`?environment=<environment_id>` selects a bucket/binding environment; omitted means production.
Bucket parameters are Berth bucket **IDs**, not bucket names. The public S3 endpoint is shared
by project environments; buckets and application identities are scoped to one environment.
Viewer role can list metadata; file contents, mutations and signing URLs require member role.
Mutating requests require CSRF protection; content GETs require the current authenticated session.

| Method | Path | Body / result |
|---|---|---|
| GET | `` | Safe storage view: enabled, status/error, mode, service/source environment, node (`node_id`, `node_name`), standbys (with their read role, below) and last failover, `cluster` (when the storage is a cluster: `{state: forming\|ready\|degraded\|no_quorum, replicas, allow_stretch, voters, live, quorum, leader?, members: [{service_id, node_id, node_name?, region?, status: provisioning\|joining\|ready\|degraded\|offline\|leaving\|failed, error?, head?, leader?, joined_at?}], operation?: {kind: form\|add\|remove\|replace\|reconfigure\|repair\|migrate, step, target?, started_at, error?}, last_error?, repair?: {scanned, repaired, undecidable, unrecoverable, bytes_copied, last_run?, running}, migration?: {step: forming\|copying\|diffing\|final, pass, objects_copied, bytes_copied, pass_objects_copied, pass_bytes_copied, objects_scanned, bytes_scanned, last_pass_objects, last_pass_bytes, apps, failed, error?, started_at}}`; `no_quorum` means writes are refused and only objects a live member holds can be read; observed every 30 s or so and kept in memory only: members also carry `voter?`, `used_bytes?` (what its data directories occupy), `disk_total_bytes?`, `disk_free_bytes?` and `gateway?: {picks, dial_failures, probe_ms, down?}` (the application gateways' work since they started, summed over the project's environments), the cluster `object_bytes?`, `stored_bytes?`, `amplification?` (stored over object bytes; absent while a reachable member has not measured), `observed_at?` and `gateway?: {connections, nodes}`; `migration` is present while a [migration](#migrating-single-node-storage-into-a-cluster) fills the cluster beside the serving single-node storage, and then `cluster` describes the new members, which hold no domain yet), `archive?: {kind: single\|cluster, status: finishing\|ready\|rolling_back, since, expires_at, nodes, members, standbys, rollback?, error?}` (the storage the last switch retired), `migration_nodes` (single-node storage only: online workers a migration may use, the current storage's node included, `[{id, name, region}]`, `region` is `""` for an unlabeled node), `edge_hosts` (the public bucket domains with what the ingress edge reports, totalled over the nodes: `[{host, bucket, hits, misses, hit_ratio \| null, bytes, entries, nodes}]`; `nodes: 0` means no ingress node reports it yet), default domain, effective primary domain/endpoint, region, buckets, bindings, replicas and attach candidates. No credentials or ciphertext. |
| PUT | `` | `{enabled, mode?: "managed"\|"attached", service_id?, node_id?, access_key?, secret_key?}`. Attachment requires administrator credentials; encrypted at rest and never echoed. Repeated enable reuses the existing source. Disable revokes application keys, makes tracked public buckets private and pauses copying; source/replica data and volumes are retained. |
| POST | `/buckets` | `{name, existing?: bool}`. Private by default. New buckets allow the panel origins for browser transfers. Adopting an existing backend bucket requires the source environment and preserves settings. |
| PATCH | `/buckets/{bucket}` | `{public?, cors?}`. CORS rules use `AllowedOrigins`, `AllowedMethods`, `AllowedHeaders`, `ExposeHeaders`, `MaxAgeSeconds`. Public means anonymous GetObject, not bucket listing or writes. |
| GET | `/buckets/{bucket}/objects` | `?prefix=&cursor=&limit=100`; `{items, prefixes, next}`. |
| PUT | `/buckets/{bucket}/objects/content` | Raw file body, `?key=<encoded-key>&overwrite=false`. Requires known Content-Length, at most 256 MiB. Content-Type defaults to application/octet-stream. Returns 204; duplicate preflight returns 409 unless overwrite=true. |
| GET | `/buckets/{bucket}/objects/content` | `?key=<encoded-key>&preview=false`. Authenticated same-origin streamed download. `preview=true` permits inline PNG/JPEG/GIF/WebP/AVIF only; all other MIME types remain attachments. |
| POST | `/buckets/{bucket}/presign` | `{key, method: "GET"\|"PUT", content_type?, expires_seconds?}` → `{url, method, headers, expires_at}`. Default 900 seconds; maximum 3600. Browser sends returned headers and omits panel cookies. Already issued URLs remain usable until expiry. |
| POST | `/buckets/{bucket}/objects/delete` | `{keys: [...]}` → 204. |
| POST | `/bindings` | `{service_id, bucket, permission: "read"\|"write"}` → binding. Redeploy the application to receive its reserved runtime variables. One active binding per application/environment. |
| DELETE | `/bindings/{binding}` | Revokes its independent key; 204. |
| POST | `/replicas` | `{mode: "node"\|"s3", source_bucket, node_id?, endpoint?, region?, bucket?, prefix?, access_key?, secret_key?, interval_seconds?}`. Node mode selects another online worker; S3 mode requires a public HTTPS endpoint and existing destination bucket. Prefix selects source keys without rewriting them. |
| POST | `/replicas/{replica}/sync` | Queues an asynchronous scan; 204. |
| DELETE | `/replicas/{replica}` | Stops synchronization and preserves destination objects and any managed replica service/volumes; 204. |
| PUT | `/standbys` | Owner only; no `?environment`. `{nodes: [node_id, ...]}` (required, may be empty) chooses at most two standby nodes for a managed source: online workers, distinct, not the primary's node, else 422 `invalid`; attached storage is 409. Optional `read_nodes: [node_id, ...]` (each one of `nodes`, else 422 `invalid` on `read_nodes`) names the standbys that serve reads; absent, every standby keeps its role, `[]` clears them, and a standby the call creates starts without the role. Returns the storage view, whose `standbys: [{node_id, node_name?, status, error?, last_sync_at?, read, read_status?, read_error?}]` (`provisioning`, `seeding`, `ready`, `failed`, `offline`, `recovering`) and `last_failover?: {at, from_node, to_node}` describe high availability. `read` is the owner's choice; `read_status` (`pending`, `ready`, `failed`; absent when `read` is false) says whether the gateways send reads to it yet: `ready` means the standby is `ready` and every active binding's read-only key on it was verified by use (a read succeeded and a write was refused), `failed` carries a fixed `read_error` text, never a key. Adding standbys restarts the primary so it starts pushing; a removed standby is deleted with its volumes, and changing only roles restarts nothing. Audited `storage.standbys` with node IDs only (`read_nodes` too when sent). |
| PUT | `/cluster` | Member; no `?environment`. `{nodes: [node_id, ...], replicas?: 2..members, allow_stretch?: bool}`: storage as a Raft **cluster** of VaultS3 members, one hidden storage service pinned to each node. Without storage it creates a cluster of 3 or 5 members (online workers that take new work, distinct, one region unless `allow_stretch`, their agent able to forward the Raft port; else 422 `invalid` with the `field`), copies default to `min(members, 3)`, and returns at once with `cluster.state: "forming"`. On a cluster it adds the nodes not yet members (a superset of the current ones, 3 or 5 in all; 409 `quorum` unless every member is healthy and the last repair left nothing unplaced) and applies a new `replicas` with a rolling restart. **Single-node storage is not converted in place** (409 `conflict`): use `/cluster/migrate`, which keeps it serving while the cluster is filled. One change at a time (409 `cluster_busy`). Quota counts every member. Audited `storage.cluster` with node IDs, never a key. |
| POST | `/cluster/members/{member}/remove` | Member. `{member}` is a member's service ID from `cluster.members[].service_id` (404 for anything else, including another organization's service). Takes the member out: drain, leave, repair the rest, then delete its service and volumes. 409 `quorum` when it would leave fewer than 3 members, fewer members than copies, or a majority that is not live (the panel enforces this; upstream refuses nothing). Audited `storage.cluster.remove`. |
| POST | `/cluster/members/{member}/replace` | Member. Optional `{node_id}` (default: the member's own node). For a member that is gone for good: a fresh member starts, the old one leaves the Raft configuration, the new one joins, repair restores the copies, the old service is deleted. 409 `quorum` unless a majority of the current members is live without it. Nothing replaces a member by itself. Audited `storage.cluster.replace`. |
| POST | `/cluster/migrate` | Owner; no `?environment`. `{nodes, replicas?, allow_stretch?}` (the rules of `PUT /cluster`): builds a cluster beside the project's Berth-managed single-node storage and moves everything into it without losing data. Returns the view at once with `cluster.migration.step: "forming"`. 409 `conflict` for storage that is attached, owned by a service, already a cluster, or while an archive is kept; 409 `not_ready` when the current storage does not answer. On a migration that **failed** (`cluster.migration.failed`) the same call (body ignored, may be empty) retries it. Audited `storage.migrate` (node IDs; `storage.migrate.retry` for a retry). See [Migrating single-node storage into a cluster](#migrating-single-node-storage-into-a-cluster). |
| POST | `/cluster/migrate/cancel` | Owner. Stops a migration that has not switched over yet and deletes the members it created; the current storage was never touched. 409 `conflict` when no migration runs. Audited `storage.migrate.cancel`. |
| POST | `/archive/rollback` | Owner. `{confirm}` must be the project's name (422 `confirm_required`). Switches the storage back to the archive: what was written to the cluster since the switch is copied back (diff passes in reverse), then the document, domains and binding keys move back, the bound applications restart once and the cluster becomes the archive. 404 without an archive; 409 `still_finishing` until the switch has revoked its keys and restarted the applications; 409 `not_ready` when the archive does not answer; on a rollback that failed the same call retries it. Audited `storage.archive.rollback`. |
| DELETE | `/archive` | Owner. `{confirm}` (body, or `?confirm=`) must be the project's name (422 `confirm_required`). Deletes the archive's services and volumes for good; a rollback in progress is stopped. 404 without an archive. Audited `storage.archive.delete`. |
| POST | `/cluster/repair` | Member. Runs a replica repair scan on every member, round after round until one finds nothing to do; the view's `cluster.repair` and `cluster.operation` show progress. Audited `storage.cluster.repair`. |
| GET | `/buckets/{bucket}/cache` | The bucket's CDN cache setting: `{settings: {mode, ttl_seconds, swr_seconds, max_object_mb}, default, public}`. `mode` is `ttl` (default), `revalidate` or `off`; a new bucket has `ttl`, 60 s fresh, 300 s stale-while-revalidate, objects up to 8 MiB (`default: true` until one is saved). Any role of the org may read; `Cache-Control: no-store`. |
| PUT | `/buckets/{bucket}/cache` | Member. `{mode?, ttl_seconds?, swr_seconds?, max_object_mb?}`: given fields replace the current setting's, the rest stay (`ttl_seconds` and `swr_seconds` 0 to one year, `max_object_mb` 1 to 256, else 422 `invalid`). The setting only fills in what an object leaves unsaid: an object's own `Cache-Control` wins. Saving it changes the download domains' cache generation, so every ingress node drops what it cached for the bucket. Pushes routes; audited `storage.bucket.cache` with the settings. Returns the same view as GET. |
| POST | `/buckets/{bucket}/cache/purge` | Member. Optional `{prefix}` (an absolute path as visitors request it, at most 512 characters, else 422); without one the whole bucket. Records a purge for each of the bucket's own public download domains (never a hostname from the request) that every ingress node runs once; 202 `{accepted: true, hosts}`, 503 when the edge cache is not available. Audited `storage.bucket.cache.purge`. Overwrites and deletes are not purged by themselves: the longest an object stays stale is its TTL plus stale-while-revalidate (see [EDGE-CACHE.md](EDGE-CACHE.md) "Storage hosts"). |
| GET | `/domains` | `{items, next}` of S3 API endpoints and selected environment's public bucket domains. `storage_endpoint` identifies authenticated S3 routes, `storage_custom` identifies user-owned API domains, and `is_default` / `is_primary` distinguish the platform default from the effective address. Includes safe certificate metadata. |
| POST | `/domains` | `{hostname, kind: "endpoint"}` adds a custom authenticated S3 API alias. The existing `{hostname, bucket}` creates a public download domain and requires a public bucket. On ingress nodes whose agent advertises `edge_storage` the download domain is an edge storage host (cached, no hop through the panel); on others it keeps the panel's anonymous proxy. Both reject platform-reserved hostnames and follow existing project TLS issuance/reuse. |
| PUT | `/endpoint` | `{domain_id}` selects an API alias belonging to this project's source environment. Requires an issued, deployed, valid covering certificate; returns the updated storage view. Redeploy bound applications to update `BERTH_S3_ENDPOINT`. |
| POST | `/domains/{domain}/dns-check` | Member-only DNS check after project/environment authorization. Returns `{domain, status, resolved, expected, message}`; rate-limited and CSRF protected. |
| DELETE | `/domains/{domain}` | Removes a custom bucket domain or inactive custom API alias. The default and effective primary endpoint cannot be deleted. |

### Migrating single-node storage into a cluster

`POST /cluster/migrate` (owners) moves a project's Berth-managed single-node storage, with its
standbys, into a cluster of 3 or 5 members. The old storage **keeps serving, untouched,** until the
switch; a failure before the switch leaves it exactly as it was.

1. **forming.** The panel creates the member services (one hidden service per node, new volumes,
   so a node may be one that already runs the old storage) and forms the Raft cluster. They count
   toward the organization's quota while both exist. `cluster.migration.step` is `forming`.
2. **copying** (pass 1). Every bucket, its settings (public policy, CORS; cache settings live in the
   panel) and every object are copied with the same stream copy standbys use. The view's
   `objects_scanned` / `bytes_scanned` are what the pass has listed so far and `pass_objects_copied`
   / `pass_bytes_copied` what it has written; the totals over all passes are `objects_copied` /
   `bytes_copied`.
3. **diffing** (passes 2 to n). Each pass copies what is new or differs, including buckets created
   meanwhile. When a pass copies at most 25 objects and 64 MiB the next one is the final pass; if
   writes keep outrunning the copy for 30 passes the migration stops as failed.
4. **final.** One more diff pass right before the switch. If it still finds more than that, the
   migration goes back to diffing.
5. **The switch**, in one transaction: the document's service, administrator key, endpoint and the
   domain rows move to the cluster's head; every active binding gets a new key on the cluster
   (issued before the transaction, so a failure there changes nothing) and its old key is queued
   for revocation; the old source and standbys become the **archive**. Right after it the panel
   revokes the old keys, queues a `config` redeploy that keeps the live image for every bound
   application that is running, and copies what the old storage accepted after the final pass.
   Applications that are not running pick their new key up when they next deploy.

Consequences the console states before it starts: a bound application gets 403 from the revocation
of its old key until its restart finishes (the same window as a standby failover), and
**pre-signed URLs issued before the switch stop working** because the signing keys are revoked.

A step that fails is retried; after three failures in a row the migration is `failed`
(`cluster.migration.failed`, with `error`), waits for the owner and leaves the old storage serving.
Retry it with `POST /cluster/migrate` or cancel it. Cancelling deletes the new members and their
volumes. While a migration runs, `PUT /standbys`, disabling storage and a second migration are
refused with 409.

**The archive** (`archive`) holds the old source and its standbys read-only for 7 days: its binding
keys are revoked and nothing routes to it, so only the panel touches it. `status` is `finishing`
while keys are revoked and applications restarted, `ready` after, `rolling_back` during a rollback.
Within the 7 days the owner can `POST /archive/rollback`, or delete it early with `DELETE /archive`;
after them the panel deletes it. A rollback runs the switch backwards with the same diff passes,
and then the cluster is the archive, so it can be switched back to the same way. Objects deleted on
one storage are not deleted on the other by a copy, in either direction, so an object deleted
during a migration (or after the switch, before a rollback) can reappear.

The dashboard file manager uses the same-origin content endpoints, so its uploads, previews and
downloads do not need bucket CORS or a relaxed panel CSP. CORS settings apply to applications
that upload directly to S3. The existing presign API remains available for those integrations.
Content responses use no-store, nosniff and a sandbox CSP; HTML and SVG are always downloaded
as application/octet-stream attachments and never rendered as panel-origin documents.

Creating a folder uploads an empty object with a trailing slash. Listing a folder omits its
own marker; recursive replica scans retain markers. Directory upload preserves the selected
folder name and relative paths, with up to 1,000 files per selection and sequential transfers.
Browsers omit empty subdirectories; create those with New folder. Partial failures remain
visible and manual retry skips successful files. There is no automatic retry of uncertain writes.
The duplicate check serializes panel writes but is not an atomic condition against independent
S3 clients. Transfers have a ten-minute limit and share the panel's three-slot replica budget.
Use an application S3 SDK for larger objects or multipart/resumable workflows.

Application variables are injected only at deployment dispatch:
`BERTH_S3_ENDPOINT`, `BERTH_S3_REGION`, `BERTH_S3_BUCKET`, `BERTH_S3_ACCESS_KEY_ID`,
`BERTH_S3_SECRET_ACCESS_KEY`, `BERTH_S3_FORCE_PATH_STYLE=true`, and, on nodes whose agent runs the
node-local S3 gateway, `BERTH_S3_INTERNAL_ENDPOINT=http://s3.berth.invalid:7305`. Once a standby
serves reads (`read: true` and a verified read key) and the application is deployed, it also gets
`BERTH_S3_READ_ENDPOINT`, `BERTH_S3_READ_ACCESS_KEY_ID` and `BERTH_S3_READ_SECRET_ACCESS_KEY`: a
read-only credential (GetObject and ListBucket on the binding's bucket, on every member) and where
to send reads. On a node whose agent runs the gateway with the read port the endpoint is
`http://s3.berth.invalid:7306`, answered by the nearest read standby (this node's region, else any
read standby, else the source) and refusing anything but GET and HEAD with 403 `AccessDenied`;
elsewhere it is the public `BERTH_S3_ENDPOINT` address, which reaches the source. A standby is up
to about a second behind: read a key you just wrote from `BERTH_S3_ENDPOINT` or retry a 404 there.
The read variables are never returned by any API and are redacted from logs like the others.
Applications deployed before a standby first served reads need one redeploy to get them.
**Keys and failover.** The internal gateway checks the signature of each request (with the secret
the panel holds for the key id the application signed with) and signs the same request again with
the key of the member it forwards to, so after a failover an application that still holds the
former primary's key keeps working without a redeploy: no 403 on `BERTH_S3_INTERNAL_ENDPOINT` or
`BERTH_S3_READ_ENDPOINT`. What it cannot translate: `aws-chunked` streaming uploads (the chunks
are signed with the key), presigned URLs and anything sent to the public `BERTH_S3_ENDPOINT`.
Those need the new key, which a redeploy brings; the failover queues that redeploy for bound
applications as before. A gateway whose agent predates the read port is sent no read standby and
no keys, and behaves as it did. Use a normal S3 SDK
with path style addressing. `BERTH_S3_ENDPOINT` is the public HTTPS address and is always set; server-side
clients should use `BERTH_S3_INTERNAL_ENDPOINT` when it is present (it reaches the storage through the
agent on the application's own node, picks the nearest healthy member and retries past a member that
is down) and fall back to `BERTH_S3_ENDPOINT` when it is not. Sign requests for the endpoint you send
them to: the gateway forwards the request as it came (only the `Authorization` header can change, see
above), so the signed `Host` is `s3.berth.invalid:7305` (`:7306` for reads), taken from the endpoint
by any S3 SDK; do not override it. Presigned URLs are for browsers and must be
generated against `BERTH_S3_ENDPOINT`, whose host the browser will use. The internal endpoint is plain
HTTP on the container's own bridge and exists only inside the environment; it needs the application
redeployed after its node's agent is upgraded. Node.js, native Bun S3, Python and Go examples are available in the storage connection
page. These are server credentials; browser code receives short-lived signed URLs instead.
Write bindings grant data operations, not IAM, bucket policy, CORS or other administration.

The preferred default hostname is `s3.<org>.<base-domain>`. If another source owns it, a
deterministic project/environment-qualified hostname is allocated instead; endpoints are never
shared between independent storage sources. Hosts without a base domain retain the `sslip.io`
fallback. Background reconciliation creates a short alias for existing long default addresses,
preserves the old route, and switches the effective endpoint only after the new certificate is
issued and deployed. Explicit custom primary choices are preserved. `default_domain` and
`primary_domain` may therefore differ while issuance is pending.
A public bucket domain maps `https://assets.example.com/key` to that one bucket. It allows
anonymous GET/HEAD/OPTIONS of objects only; listing, authenticated S3 operations and control
subresources are refused. Use an authenticated S3 API endpoint for signed SDK requests.

Replicas are asynchronous copies of current objects, including content metadata. They backfill
existing keys and retry on later scans. Source deletions are deliberately not mirrored, and
history, IAM, automatic failover, bidirectional writes and CDN caching are not provided.
`last_sync_at`, `last_success_at`, copied counts and safe errors expose progress. Disabling the
capability does not delete retained files or stop their allocated compute resources. Preview
archiving retains shared preview buckets, bindings and replicas. Owners can explicitly reset
preview source data using the capability reset endpoint. Replica copies are not erased.
Previously issued URLs retain their original expiry.

## D2 (project libSQL)

D2 is an opt-in project capability (`d2`): one production and one shared preview libSQL
database, visible in the service list. `GET .../capabilities` includes `d2: {enabled}`. Worker
creation with D2 binds atomically. Worker bindings cannot be removed, including bindings to
existing databases. Deleting consuming services retains D2 and other bindings. Ordinary
database pages remain available.

All paths below start at `/orgs/{org}/projects/{project}/d2`. Optional
`?environment=<environment_id>` selects the environment; omitted means production. Viewers can
read the view; everything else requires member role. Writes in `/query` follow the database
workbench rules (owner role and `confirm_write`).

| Method | Path | Body / result |
|---|---|---|
| GET | `` | `{enabled, status, environment, environments, bindings, env_keys}`. `status` is the selected environment's: `disabled`, `provisioning`, `ready`, `failed` or `deleting`. `environments` lists `{environment_id, name, kind, status}`; `bindings` lists `{service_id, service_name, locked}`; `env_keys` names the injected variables (`LIBSQL_URL`, `LIBSQL_AUTH_TOKEN`). Never contains credentials. |
| PUT | `` | `{enabled}` → view. Enabling is idempotent: it creates the database and deploys it to production and the shared preview scope. Disabling is blocked while a Worker is bound; otherwise it deletes both databases. |
| POST | `/bindings` | `{service_id}` → view. Binding twice is a no-op. Database services and platform services are rejected. The service receives the variables in every environment on its next deployment. |
| DELETE | `/bindings/{service}` | 409 for a Worker’s fixed binding; otherwise 204. Removes the variables D2 injected unless another linked database supplies the same key. |
| POST | `/data` | Database workbench browse body and result, against the selected environment's D2. |
| POST | `/query` | Database workbench query body and result (`Cache-Control: no-store`), against the selected environment's D2. |

## Project Workers

Paths start at `/orgs/{org}/projects/{project}/worker`. Viewer can read; member + CSRF is
required to create, save, deploy and invoke. No operation executes tenant JavaScript on the
panel. `database` is `none` (default, no database initialization) or `libsql` (existing linked
`LIBSQL_URL` / `LIBSQL_AUTH_TOKEN`, or explicit environment variables); any other value,
including the removed `sqlite`, returns 422. A Worker saved with `sqlite` before may switch to
`none` or `libsql` once; its old `/data` file is not migrated.

| Method | Suffix | Request / result |
| --- | --- | --- |
| GET | `` | WorkerDocument; 404 if not initialized. |
| POST | `` | `{database?,d2?:boolean,source?:{repo_url?,branch?,subdir?,github_repo_id?}}` creates one fixed Worker service and manual `preview` environment. Omit `source` for editor starter files; supply it for a Git Worker (repo URL or authorized GitHub repository ID required). Returns 201 WorkerDocument; existing Worker returns 409. |
| PUT | `` | `{revision,files:[{path,content}],dependencies:{package:version},database}` compares the current revision, validates and saves an immutable source version. Stale revision → 409. Database mode cannot change. Returns WorkerDocument. |
| GET | `/versions` | `{items:[...]}` newest 5 revision metadata; file contents and lock omitted. |
| GET | `/versions/{revision}` | Retained immutable WorkerDocument source for inspection or loading into the editor; lock omitted. Pruned revisions return 404. |
| POST | `/deploy` | `{environment_id,revision?,source_deployment_id?}` queues selected immutable source (current draft if revision omitted). `source_deployment_id` promotes the selected ready/live preview image to production; it must belong to this service and revision. Returns 201 Deployment. |
| POST | `/invoke` | `{environment_id,method,path,headers?,body?}` invokes a live instance in the selected environment; relative absolute path only, no arbitrary URL or `/__berth` endpoint. Returns `{status,duration_ms,body,error,headers,truncated}`. |

Only the latest five saved revisions are listed. Older source/lockfile blobs are pruned, except
the current revision and versions referenced by live/in-progress deployments. Released references
are eligible for pruning. Deployment metadata/images have independent retention. Source comparisons
require retained snapshots; the editor never silently substitutes the current draft.
Worker preview expiry and explicit resume follow the project's ordinary preview idle policy.

App Workers (`mode: "app"`, created from a Git template) keep a whole application in the
document: `files` holds every source file at its repository path (text only; at most 1000
files, 1 MiB each, 8 MiB total; no `.berth`, `.git` or `node_modules` segments) and
`dependencies` is always empty: dependencies come from `package.json`, and a save with
dependencies is 422. They are built like Git Workers from `berth.json` (`bun install` plus its
`build` argv). `POST /deploy` without `source_deployment_id` is 422 unless the draft has
`package.json` and a `berth.json` with a `worker` section. The first build of a revision installs
without `--frozen-lockfile` and records the resulting `bun.lock`; later builds of that revision
install frozen from it, and a save that changes neither `package.json` nor `bun.lock` keeps it.
Deployments' `commit_sha` is the source revision, as for editor Workers. `PUT` bodies may
be up to 12 MiB.

Git Workers return `mode: "git"`, empty `files`/`dependencies`, and repository fields on
`service.source`. Their document `revision` identifies fixed settings, **not a Git commit**.
`PUT /worker` is 409 for Git source. `/deploy` accepts `ref` (a full 40 lowercase hex commit SHA) instead of
`revision`; omit it to build the configured branch head. A Git preview promotion uses
`source_deployment_id` and preserves the image's commit; an optional `ref` must match it.
Git deployments' `commit_sha` is the resolved Git commit, so editor `/versions` endpoints
must not be used to compare Git source. Automatic restarts require a live commit.
Git mode and repository are immutable; branch/subdir remain editable. Git Workers have no
volumes; PATCH cannot add one.
Git creation defaults to 500m CPU / 512 MiB. GitHub ID-only requests resolve the clone URL
and default branch using the same org installation authorization as ordinary Git services.

WorkerDocument contains `org_id`, `project_id`, `service_id`, `revision` (64 hex SHA256),
`files`, `dependencies`, `database`, `created_at`, and `service` with ordinary environment
summaries. Dependency lock is server-managed and never accepted in a save. Source limits:
128 files, 256 KiB/file, 1 MiB total, 64 registry dependencies. Allowed modules and route rules:
[WORKERS.md](WORKERS.md). Validation returns 422; two files mapping to the same path are refused.

For published-source comparisons, a Worker's deployment `commit_sha` is its immutable source
revision. Fetch both sides with `/versions/{revision}`; this lookup is not restricted to the
latest 30 summary entries. The workbench finds earlier successful deployments with the existing
service deployment pagination, scoped to the selected environment and `live,superseded` statuses.
Comparisons include source files and dependency/database declarations; they exclude lockfiles,
environment values and built-in runtime/image contents.

Invocations accept GET/POST/PUT/PATCH/DELETE/HEAD/OPTIONS, body at most 1 MiB, 30-second timeout,
first 4 KiB of response, no redirect following; `truncated` is conservatively true at the snippet
limit. Headers/body/errors are redacted by the agent; response is `Cache-Control: no-store`.
This API requires an active agent and live instance (503 otherwise). Secrets never appear in
source API responses unless a user explicitly put them into source; use encrypted variables.

Generic deployment endpoints also pin a Worker's current draft. Generic service PATCH cannot
change a Worker into another source type, replace its command/volume, enable volume overlap,
change port or scale beyond one replica. Environment variables, resource budgets, domains and
logs use existing APIs. Publishing is recreate and may briefly interrupt service. Production
promotion keeps the same image but uses production variables and its independent named volume.

## Node cleanup (platform admins)

All paths below are relative to `/api/v1`. They require a platform administrator and the usual
authentication/CSRF checks for writes. Maintenance never automatically deletes volumes.

| Method | Path | Description |
|---|---|---|
| GET | `/platform/node-cleanup` | Settings, timezone, running flag, latest per-node results, and the last early image cleanup per node |
| PUT | `/platform/node-cleanup` | Replace and validate cleanup settings |
| POST | `/platform/node-cleanup/run` | Start a background run; 202 accepted, 409 if already running |
| DELETE | `/platform/node-cleanup/nodes/{node}/volumes/{name}` | Delete one last-reported orphan; body `{"confirm":"<exact volume name>"}` |

The GET response (also returned after saving settings) has `settings`, `running`, `timezone`,
`results` and `early_cleanups`. Settings are:

```json
{
  "enabled": false,
  "weekdays": [],
  "hour": 3,
  "minute": 0,
  "keep_deployments": 3,
  "build_cache": true,
  "build_cache_keep_gb": 0,
  "stopped_containers": true,
  "temp_dirs": true,
  "log_days": 30,
  "log_mb": 30
}
```

`weekdays` is empty for daily execution, otherwise a set of weekday numbers (0 Sunday through
6 Saturday). Time uses the panel timezone reported by `timezone`. `hour` accepts 0–23,
`minute` 0–59, `keep_deployments` 1–20, `log_days` 1–365, and `log_mb` 1–10240. Fields left out of a PUT keep
their defaults. Invalid settings return 422. The log limits apply per container: every run
trims older and larger container logs, and new deployments get `log_mb` as their Docker log cap. Cache capacity applies
per organization BuildKit daemon; zero removes all unused cache. Image pruning and orphan
volume reporting are always part of a run. The settings enable switch controls the scheduler;
an administrator can still run cleanup manually while scheduling is disabled. The same switch
governs the panel's early image cleanup of a node whose disk is nearly full: with it off, that
cleanup deletes nothing and only logs that cleanup is disabled.

Each result includes `node_id`, `status` (`ok`, `failed`, `agent_too_old`, or `offline`),
`started_at`, `finished_at`, `containers_removed`, `images_removed`, `image_bytes`,
`build_cache_bytes`, `temp_dirs_removed`, `temp_bytes`, `log_files_removed`, `log_bytes`,
`warnings`, and `orphan_volumes`.

`early_cleanups` lists, for each node the disk guard has tried to clean, the last early image
cleanup (the one started ahead of the schedule when a node's disk is nearly full; it never replaces
the node's entry in `results`): `node_id`, `started_at`, `finished_at`, `images_removed`,
`image_bytes`, and `error` when it failed, was refused by the node, or was skipped (node offline, or
node cleanup disabled, in which case nothing was deleted). The record is kept in the panel's system
settings, so it survives a restart; a node never attempted has no entry. Each new attempt replaces
the previous one for that node.
Failures may include `error`. Warnings describe partial failures even when the command completed.
An orphan entry includes `name`, `size_bytes` (-1 if unknown), and `created_at`. Besides
`berth-<org>-<service>-<environment>-<name>` volumes of services the panel no longer knows, an
**anonymous volume** (a 64-hex name, created by an image's own `VOLUME` declaration) that no
container mounts and that is over an hour old is reported and can be deleted the same way.

The image keep policy retains container-referenced and platform images, live and in-progress
deployments, serving instances, and the last configured number of successful superseded
deployments per service/environment. Recent images have an additional one-hour grace period.
Temporary build directories use a 24-hour age threshold. Failed node operations do not stop
maintenance on other nodes.

Manual volume deletion requires an exact confirmation and membership in that node's last orphan
report. The panel rejects currently valid service/environment prefixes and the agent refuses
mounted volumes and non-service volumes. A stale report is therefore not sufficient authority
to delete a now-used volume. Successful deletion removes the candidate from the stored report.
Settings changes, run-now requests, and manual deletions create `platform.node_cleanup.*` audit
records. There is no bulk volume-prune endpoint.
## Storage (platform admins)

System settings → Storage. All paths require a platform administrator (OAuth scope
`platform:admin`) and CSRF for writes. Volumes are only ever deleted one at a time by exact name.

| Method | Path | Description |
|---|---|---|
| GET | `/platform/storage?fresh=1` | Per-node disk use and breakdown, per-service usage, log limits, keep count and the node maintenance schedule. Expired entries are answered at once and measured again in the background (`refreshing: true`); a node never measured, or `fresh=1`, waits up to 15 s and is otherwise `measuring`/`refreshing`. A forced refresh within 10 s of the last measurement is answered from cache |
| POST | `/platform/storage/cleanup/preview` | `{node_id?, images?, build_cache?, logs?, temp_dirs?, org_id?, service_id?}` → `{dry_run: true, total_bytes, results: [...]}`; changes nothing |
| POST | `/platform/storage/cleanup` | The same body; runs the cleanup → `{dry_run: false, total_bytes, results: [...]}` |
| POST | `/platform/storage/nodes/{node}/volumes/{name}/preview` | Checks that the volume is still an orphan and returns `{node_id, name, size_bytes, removed: false, dry_run: true}` |
| DELETE | `/platform/storage/nodes/{node}/volumes/{name}` | Body `{"confirm":"<exact volume name>"}`; deletes one orphan service volume |

Preview or cleanup is chosen by the path only. The body is decoded strictly: an unknown field
(including `dry_run`, or a misspelling such as `dryRun`) is 422, so no body can turn a preview
into a cleanup or the reverse. A result has `node_id`, `status`, `error?`, `images`, `image_bytes`,
`build_cache_bytes`, `log_files`, `log_bytes`, `temp_dirs`, `temp_bytes` and `warnings`; failed
nodes are reported with 200 and their status. `images` may be non-zero with `image_bytes` 0 (all
layers shared with other images).

Each node has `node_id`, `status` (`ok`, `failed`, `agent_too_old`, `offline`, `measuring`), `refreshing`,
`refresh_error?` (the last refresh failed: the numbers are the previous measurement's, `refreshing` is
false, and the node is not measured again for a minute unless `fresh=1`), `error?`, `measured_at`,
`disk_path`, `disk_total_bytes`, `disk_used_bytes`, `disk_free_bytes` (-1 unknown), `categories`,
`orphan_volumes` and `warnings`. A category is `{kind, bytes, reclaimable_bytes, count}`; kinds are
`images_in_use`, `images_unused`, `images_dangling`, `build_cache`, `containers` (writable layers),
`container_logs`, `volumes_service` (of an existing service or database, running or not),
`volumes_orphaned`, `volumes_platform`, `temp` and `other` (disk used minus everything measured);
they do not overlap. A service row is `{org_id, service_id, nodes, image_bytes, volume_bytes, log_bytes,
container_bytes, reclaimable_bytes, orphan_volume_bytes, visible, deleted, org_name?, service_name?,
project_id?}`, summed over nodes and sorted by total. Names are resolved through the org-scoped store
only for organizations the admin is a member of (`visible`); other rows carry ids and bytes only.

Cleanup uses the node maintenance protection lists (retained images with `keep_deployments`,
current service/environment volume prefixes) and refuses with an error when either cannot be
loaded. `logs` applies `log_days`/`log_mb`; `temp_dirs` removes build temp dirs older than 24 hours;
`build_cache` prunes unused cache of idle daemons down to `build_cache_keep_gb` per daemon (0: all of it), as
scheduled maintenance does, and the preview estimates the same. With `org_id`+`service_id` only that service's
images (built `berth/<service>` tags with its org label) and container logs are touched, and
`build_cache`/`temp_dirs` are 422. No step → 422. A run (not a dry run) shares the node maintenance
guard: 409 while maintenance or another cleanup runs. Volume deletion: 422 on a wrong confirmation or
a name not in the service volume form, 404 unknown node, 409 when a current service/environment
uses the prefix or the agent finds the volume mounted, missing or otherwise not an orphan, 502 when
the node could not inspect or remove it (Docker failed), 503 when the node is offline or its agent
is too old. `size_bytes` is -1 when the node has no recent measurement of the volume. Cleanup runs
and volume deletions are audited twice, on a context the client cannot cancel: the intent before
dispatch (`platform.storage.cleanup.requested`, `platform.storage.volume_delete.requested`) and the
outcome after it, also when the handler panics (`platform.storage.cleanup` with the steps, scope,
freed bytes and failed nodes, or the error; `platform.storage.volume_delete` with node, name and size,
`size_bytes: 0, size_unknown: true` when the size is not known, or the error). A 422 for a body names
the offending field only. A request
refused before dispatch (bad body, wrong confirmation) and previews are not audited.

## GitHub Actions image builds

See [Actions build setup and limitations](ACTIONS_BUILDS.md) for trust configuration and rollout.
GitHub-connected Git services accept `build.executor:github_actions` with `build.actions`:
`trigger:dispatch`, `workflow`, `runs_on:{labels,group?}`, `image_repository`,
`registry_credential_id?`, `timeout_minutes` and `allow_fork_on_self_hosted`.
The default executor remains `berth`; external triggers are deferred. Changes to build settings
require an org owner. `production_deploy:auto|manual` controls push-driven production deploys
independently of previews.

| Method | Path under `/api/v1` | Access and result |
|---|---|---|
| GET | `/orgs/{org}/services/{service}/build/integration` | owner; integration metadata, enabled/trusted flags and build-secret key names |
| GET | `/orgs/{org}/services/{service}/build/workflow` | owner; `{path,content}` for the default-branch caller using configured trusted reference |
| GET / POST | `/orgs/{org}/registry-credentials` | owner; list metadata / create sealed pull credential |
| GET / PUT / DELETE | `/orgs/{org}/registry-credentials/{credential}` | owner; metadata / update / delete; referenced credential deletion conflicts |
| POST | `/builds/callback` | public route authenticated only by GitHub OIDC bearer token; no session/CSRF authentication |

Credential writes accept `name`, `server`, `username`, `password`; create requires password,
update may omit it. Read responses expose metadata and `password_last4`, never the password.

### Registry check (new-service wizard)

`POST /orgs/{org}/registry/check` (member, scope `services:read`; `berth registry check`) body
`{image}` → `{host, public, has_credential, reason?}`. It answers, before a service exists,
whether the image pulls without credentials and whether this org has a credential for its
registry:

- `host`: the registry as the image names it (`docker.io` for Docker Hub short names).
- `public`: `true` (the manifest was served anonymously), `false` (the registry asked for
  credentials: a 401 or 403 on the token or the manifest, or Basic-only auth) or `"unknown"`.
  `reason` explains `"unknown"`: `blocked_address`, `unreachable`, `timeout`, `not_found` (404:
  a missing image and a private one look alike on some registries), `unsupported`.
- `has_credential`: this org has a registry credential for `host` (Docker Hub's aliases and an
  explicit `:443` are one registry). Only the org's own credentials count, and nothing about them
  is returned.

The panel probes anonymously with the standard token flow (`GET /v2/` and its
`WWW-Authenticate`, an anonymous token for `repository:<name>:pull`, `HEAD` on the manifest) and
never sends a stored credential. Requests are https only, without redirects or environment
proxies, with short timeouts (4 s per request, 8 s in all), and refuse loopback, private,
link-local, CGNAT and unspecified addresses after DNS resolution, for the registry and for the
token realm. Answers are cached for 30 s. Limited to 30 checks a minute per user (429 with
`Retry-After`); an invalid reference is 422 `image`. Responses carry `Cache-Control: no-store`.
The check is advisory: a failed or slow check never blocks creating a service.

**Pull failures.** When a pull is refused (`unauthorized`, `denied`, 401 or 403, or
`manifest unknown` / `not found`, in Docker and Podman wording) the deployment `error` and the
timeline `failed` event say so in plain words, naming the registry and whether a credential
was used, followed by `Registry said: <the engine's text>`. The wording is stable, because the
console links on it: `…: the registry <host> refused access…` or `…: the registry <host> did not
find the image…`, then `and no registry credential was used for <host>` or `and the credential
Berth sent for <host> was not accepted for it`. For `ghcr.io` it says a classic personal access
token with `read:packages` is needed (a GitHub App installation token is not accepted by the
container registry) and points to Settings → Registry credentials. No credential value is ever
part of the message. Other pull failures (network, timeout) keep the plain `could not pull
<image> on node <node>: <error>`.
Tenant IDs are always resolved through the org scope.

Deployment creation accepts `mode:rebuild|redeploy|image`, default `rebuild`. Redeploy uses the live
image and rejects `ref`; rollback also reuses a historical artifact. Remote deployments expose
`build_executor` and pass through `dispatching`, `waiting_runner`, `building` and
`artifact_ready` before the normal start/health/switch phases. The remote-build view carries
source/built SHA, run/attempt/link, digest and status; an artifact being ready is not a live
service. The recorded runner environment identifies the OIDC publish job.

Callback JSON is `{build_id,run_id,run_attempt,status,image,digest,built_sha,error?}` with
numeric run and attempt, and status `succeeded|failed`. The maximum body is 64 KiB. Success
requires the exact registered image repository and SHA plus `sha256:` followed by 64 lower-case
hex digits. The bearer token must bind the configured audience, repository/owner, default-branch
caller workflow, explicitly trusted reusable workflow, run and attempt. The publish runner must
be GitHub-hosted. Old attempts, terminal/inactive builds, moved preview heads and superseded
deployments conflict; an identical accepted artifact/attempt is idempotent. The callback only
registers an artifact; it cannot select an org, environment, service, credential or deployment.

### DuckDB storage bindings

A service with `duckdb.storage=r2` can use its active writable project-storage binding when its
configured bucket and HTTPS endpoint match that binding. Runtime binding resolution runs before
DuckDB deployment validation. Explicit `DUCKDB_S3_ACCESS_KEY_ID` and `DUCKDB_S3_SECRET_ACCESS_KEY`
remain supported. A partial explicit pair, read-only binding or mismatched destination fails
validation. Runtime binding credentials are redacted and excluded from builds.

Dispatch checks that the same binding remains active and refreshes derived DuckDB credentials
when that binding's keys rotate. A revoked or replaced binding fails dispatch. Preview bucket
scope and deployment data prefixes remain separate, and production bindings are not inherited
by previews.

### DuckDB writer protocols

`duckdb.writer` lets a deployment overlap old and new containers while DuckDB keeps one
writer. Berth knows protocols, not applications; the image opts in with the label
`dev.berth.duckdb.writer` listing the protocols it implements (for example
`LABEL dev.berth.duckdb.writer="handoff-v1,lease-v1"`).

| `writer` | Service requirements |
|---|---|
| absent | stateful, one replica, `recreate`, no `volume_overlap` |
| `handoff-v1` | one replica, `volume_overlap: true`, `bluegreen` or `rolling`, a `port`, `health.path`, `stop_grace_seconds >= 60` |
| `lease-v1` | `storage: "r2"`, no volumes, `replicas >= 1`, `bluegreen` or `rolling`, a `port`, `health.path`, `stop_grace_seconds >= 60`; sets `instance_addressing` |

Violations are 422 `writer` (or `storage`). The rules are checked again at deploy time, and a
`lease-v1` deployment also needs `DUCKDB_STORAGE=s3` in that environment (bucket credentials
present), so a preview without them fails instead of writing to a local disk.

Before starting each container the agent reads the image's label and refuses an image that does
not list the protocol; the check covers pulled and Berth-built images and rollbacks, and is
repeated on the image the container is created from. A node whose agent does not advertise the
check (older than this contract) is never sent such a container: the deployment fails with
"upgrade this node agent". The protocol is recorded on the deployment. An overlapping
deployment runs next to running instances only when their deployments recorded the same
protocol; otherwise it stops them first (`recreate`), with a line in the deployment log. A
matching image is not enough: the label says the image can run the protocol, not that the old
container did. So attaching a writer to a running service stops it once; later deployments
hand over. Berth sets `DUCKDB_WRITER` to the protocol (unset without one); the application must
run that protocol or refuse to start.

Evumi 0.2.10 to 0.2.23 digests reviewed before the label existed (`internal/panel/duckdb/legacy.go`,
a frozen list) keep deploying as before: with the analytics entrypoint they count as declaring
their protocol, and the releases that read their address from `EVUMI_HANDOFF_HOST` get it next
to `BERTH_INSTANCE_HOST`. Every other image needs the label. The application implements the
protocol itself: with `handoff-v1` the old instance closes the database before the new one
opens it and the new one is healthy only once it holds it; with `lease-v1` a lease (in the
application's own store, such as Redis) decides the holder and the others forward to it at
`BERTH_INSTANCE_HOST`. Berth never takes ownership on the application's behalf.

## Optional WAF

Platform administrators use `GET/PUT /platform/waf` and `POST /platform/waf/reinstall`, and
read matching events of every organization with `GET /platform/waf/events` (`{items,next}`,
newest first; filters `action` `block`/`log`, `org`, `request_id`, `before`, `limit` 1–200,
default 50; each item is a project event plus `org_name`, `project_name`, `service_name` and
`environment_name`; an unknown `org` gives an empty list; `Cache-Control: no-store`).
Project members read `GET /orgs/{org}/projects/{project}/waf`, `/waf/events`, `/waf/stats`, and `/waf/trend`;
member/owner writes use `PUT .../waf`, `POST .../waf/exclusions` and
`DELETE .../waf/exclusions/{exclusion}`. All paths have the normal `/api/v1` prefix.
Production/previews independently support `response_headers` (default false), enabled,
mode, paranoia, fail_mode, and `attack_mode` (`{enabled, adaptive? ("off" default, "observe", "on"), difficulty? (14..22, default 18), ttl_minutes? (5..1440, default 30), auto_trigger_rps?, bypass_paths?: ["/prefix"]}`; see "Browser check" below). `GET/PUT .../waf` also returns `effective_attack_mode: {production, previews}`. `attack_mode` runs natively inside Berth Edge even when the platform Coraza WAF is disabled, and like `detection` it can be changed while the platform WAF is off and the project's own is on (other changes then answer 409). The project-wide `api_compat` (default false, also for projects
saved before it existed) widens two CRS allow-lists for REST APIs in block mode: methods gain
`PUT`, `PATCH` and `DELETE` (CRS rule 911100) and request body types gain
`application/octet-stream`, `text/plain`, `application/x-ndjson`, `application/vnd.api+json`,
`application/merge-patch+json`, `application/json-patch+json` and `application/graphql` (rule
920420). `TRACE`, `CONNECT` and every other rule stay enforced; the lists are fixed, never
caller text. Stats are retained matching-event totals, not throughput; `blocked_requests` and
`logged_requests` add up the `count` of merged events.
Platform `client_ip.mode` uses `cloudflare` for automatic direct/Cloudflare detection, or
`custom` with an explicit header and trusted CIDRs. Legacy `direct` input and stored values
normalize to `cloudflare`; the default is automatic. Custom mode remains independent.
See [WAF.md](WAF.md) for contracts, filters, privacy and effective-policy rules.

### Browser check

`attack_mode.adaptive` checks a visitor by what attack detection makes of them: `observe` only
counts, `on` asks. `enabled`, which checks everyone, goes before it. `PUT .../waf` merges it like
the other `attack_mode` fields; `"off"` clears it. Turning it `on` for an environment whose
detection is `off` (also in the same request) is `422` on `attack_mode.adaptive`. Turning detection
off while it is on is accepted and answered with `adaptive_warning`.

It needs `Hello.edge_check_v2` on **every** connected ingress node. Until then the panel sends no
`adaptive` to any of them (`enabled` and `auto_trigger_rps` keep working), nothing is counted by
visitor, and `pow_warning` says how many nodes are old.

| Method | Path | Body → result |
|---|---|---|
| GET | `/orgs/{org}/projects/{project}/waf/browser-check` | Query `env?` (`production` default, `previews`: every other environment summed), `range?` (`24h`, `7d` default, `30d`) → `{range, env, mode, since, items: [{at, counts}], total: {kind: n}, last7d: {total: {kind: n}, observed_days}}`. `mode`: `off\|observe\|on\|always`, what is saved now. `items`: 24 UTC hours or 7/30 UTC days ending with the running one, empty ones zero. `counts` has every kind: `pages, light, full, refused, would_light, would_full, would_refuse, passed_light, passed_full, failed, observed` (`observed`: page views while `observe` applied and detection was on, what `would_*` is a share of); they count page views and requests, never people. `since`: the first hour with counts, or `null`. `last7d`: the 7 UTC days of `range=7d`, whatever the range; `observed_days`: completed UTC days with `observed` page views in the last two weeks, at most 7. Counts are kept 90 days. Same read permission as `GET .../waf`; `422` unknown `env` or `range` |

Agent stream: `Hello.edge_check_v2`, `EdgeStatus.check_deltas` (`{org_id, environment_id,
hour_unix, counts}`, increments). The panel takes them from ingress nodes only and stores them only
for an environment of that organization.

### Custom rules and presets

Rules are part of the project's WAF settings and are judged by the ingress edge
([WAF.md](WAF.md) "Custom rules and presets"). Reads need `projects:read`, writes
`projects:write` plus member/owner; writes carry the CSRF header like every session write.
Every ID is loaded through the organization-scoped store: another organization's project or
rule is `404`. All responses are `Cache-Control: no-store`; `503` while the platform WAF feature
is not available.

A rule:

```json
{"id":"wfr_…","code":970001,"name":"WordPress probes","enabled":true,"action":"block","scope":"all",
 "conditions":[{"field":"path","op":"under","values":["/wp-admin"],"not":false}],
 "rate":null,"preset":{"id":"wordpress-probes","version":1}}
```

`field`/`op`: `path` with `equals|under|prefix|suffix|contains`; `method` `in`; `user_agent`
`contains|empty`; `client_ip` `in`; `country` `in`. `action` is `log|block`, `scope`
`all|production|previews`. `id`, `code` and `preset` are server-owned. `rate`
(`{"requests":n,"window_seconds":s}`) is described below; a build without rate limiting
(`core.WAFRateLimitSupported`) refuses it with `501`.

| Method | Path | Body → result |
|---|---|---|
| GET | `/orgs/{org}/projects/{project}/waf` | `{settings, platform_enabled, max_paranoia, allow_block_mode, effective: {production, previews}, effective_attack_mode?: {production, previews}, geo_available, rule_updates, rules_warning?, pow_warning?, adaptive_warning?, routes_warning?}`. `settings` gains `rules` (list), `next_rule_code`, `api_compat`, per-environment `ssrf` (`""` or `log`, `block`, `off`), `detection` and `attack_mode` (`{enabled, adaptive? ("observe"\|"on"; absent is off), difficulty (14..22), ttl_minutes (5..1440), auto_trigger_rps? (0 or 10..100000), bypass_paths?}`). `effective.*.rules` are the enabled rules of that environment kind (codes, actions, conditions only). `geo_available`: a ready country database exists, so country rules can match. `rule_updates`: rule id → newer catalogue version of its preset (informational). `rules_warning` / `pow_warning`: an ingress node runs an older agent that cannot evaluate custom rules or Edge PoW yet; `pow_warning` also says, with the number of nodes, that `adaptive` is held back. `adaptive_warning`: `adaptive` is `on` where detection is off. Cluster-wide Edge PoW counters (`pow_stats`) are exposed strictly on platform-admin `GET /platform/waf` |
| PUT | `/orgs/{org}/projects/{project}/waf` | Merged into the stored settings as before. `rules`, when present, replaces the list: an entry whose `id` is stored keeps its `code` and `preset`; any other entry becomes a new rule with a new id and the next code. `next_rule_code` in the body is ignored. `422` invalid, `501` only for a feature the build lacks (`api_compat: true`, a rate rule). Returns the GET shape |
| GET | `/orgs/{org}/projects/{project}/waf/presets` | `{items: [preset]}`, preset: `{id, version, category: "compat\|probes\|bots\|rate\|access\|geo", kind: "rules\|setting", action, recommended, risk: "low\|medium\|high", requires: ["rate_limit"\|"geo"\|"api_compat"], params: [{name, kind: "paths\|cidrs\|countries", required, default?}], available, unavailable_reason?, rules: [rule for the default parameters, empty when a required parameter has no default]}`. Static: no tenant data |
| POST | `/orgs/{org}/projects/{project}/waf/presets/{preset}/apply` | `{params?: {name: [values]}, action?: "log\|block"}` → `201 {rules: [created rules]}`. Copies the preset; the rules are ordinary rules with `preset.{id,version}`. `404` unknown preset, `422` invalid or missing parameters, `409` more than 50 rules or no codes left, `501` the preset needs a feature this build lacks |
| POST | `/orgs/{org}/projects/{project}/waf/rules` | `{name, action, conditions, enabled?: true, scope?: "all", rate?}` → `201` rule |
| PATCH | `/orgs/{org}/projects/{project}/waf/rules/{rule}` | any of `name, enabled, action, scope, conditions, rate` (`rate: null` removes it); other fields are `422` → `200` rule |
| DELETE | `/orgs/{org}/projects/{project}/waf/rules/{rule}` | `204`. The rule's code is never assigned again |

Audit actions: `project.waf.preset_apply` (`preset`, `version`, `action`, `codes`),
`project.waf.rule_add`, `project.waf.rule_update` (`code`, `fields`), `project.waf.rule_delete`,
and `project.waf.update`, which now records `production`/`previews` (`enabled`, `mode`,
`paranoia`), `api_compat`, the rule count and `changed` (the names of the settings that
changed). They carry rule shapes, never condition values.

The node WAF status in `GET /platform/waf` gains `rules_unsupported` and `rate_unsupported` (each
omitted when false): the node's agent cannot evaluate rules at all, or evaluates them but cannot
count requests for rules with `rate`. `rules_warning` covers both (it names the rate limits only
when the project has an enabled rate rule).

`rate` is `{requests: 1–10000, window_seconds: 1–3600}`. A rule with it counts only the requests
that match its conditions, per client address and per ingress node, and hits once the client is
over the limit: `block` answers `429` (`WAF_RATE_LIMITED`) with `Retry-After`, `log` records it
(WAF.md "Rate limiting"). **Events** (`GET .../waf/events`) gain `count`: the number of requests
the event stands for, present only when more than one (the node merges the same rules, client,
host and action within 10 seconds); `at`, `request_id` and `method` are the first request's.

### Attack detection

Contract and levels: [WAF.md](WAF.md) "Attack detection".

`settings.production.detection` and `settings.previews.detection` are always filled in answers:
`{mode: "off|observe|enforce", ban_scope: "environment|project|organization", observe_score,
limit_score, ban_score, limit_rpm, ban_minutes, repeat_ban_minutes, max_ban_minutes, min_signals,
min_error_percent, weights: {signal: 0–50}, allow_ips, exempt_paths, app_events_off}`. `PUT .../waf` merges them like
every setting (`{"production":{"detection":{"mode":"enforce"}}}`); a field that is absent or 0 (a
weight aside) takes its stored value or default. `422` names the field as `detection.<field>`. Only an
owner may change `ban_scope` to `organization` (`403`). Detection can be changed while the platform
WAF is off. `detection_warning` is present when a connected ingress node's agent is too old.

| Method | Path | Result |
|---|---|---|
| GET | `/orgs/{org}/projects/{project}/waf/detections` | `{items: [detection], next_before?, nodes: [{node, state}], groups: [{class: files\|panels\|injection\|ssrf, clients, nodes, first_at, last_at}]}`, newest first. Filters `env`, `level` (`observe\|limit\|ban`), `active=1` (bans in force), `before`, `limit` 1–200 (50). `projects:read` |
| POST | `/orgs/{org}/projects/{project}/waf/detections/{detection}/release` | `200` detection, with `pending_nodes` when ingress nodes have not confirmed. `409` not in force, `403` a ban of the whole organization and not an owner. `projects:write` plus member/owner |
| GET | `/orgs/{org}/projects/{project}/waf/ip-blocks` | `{items: [{id, project_id?, environment_id?, scope, address, reason, created_by, created_at, expires_at?, removed_at?, removed_by?, blocked, last_hit_at?}], next_before?, nodes: [{node, state}]}`, newest first, with the organization's own. Filters `active=1`, `before`, `limit`. `projects:read` |
| POST | `/orgs/{org}/projects/{project}/waf/ip-blocks` | `{address, scope: environment\|project\|organization, environment_id?, duration_minutes? (60) \| permanent?, reason?, confirm?}` → `201` block, with `nodes` (as in the list), `pending_nodes`, `unsupported_nodes`, `unverified_nodes` and `in_effect`: true when every ingress node confirmed the list and the routes. `409` `ip_block_confirm` or `ip_block_refused` with `error.problems: [{kind: proxy\|node\|allow_list\|self\|wide, hard, value?}]`; `409 conflict` blocked already in this scope; `409 ip_block_limit` the list is full, the message names the limit. `projects:write` plus member/owner; organization scope and `permanent` are an owner's |
| DELETE | `/orgs/{org}/projects/{project}/waf/ip-blocks/{block}` | `200` block, with `pending_nodes`. `409` not in force. `projects:write` plus member/owner |
| GET, POST, DELETE | `/platform/waf/ip-blocks[/{block}]` | The platform's own list, for every domain: the same without `scope`. Platform administrators |
| GET | `/orgs/{org}/projects/{project}/waf/event-keys` | `{items: [{id, environment_id, created_by?, created_at}]}`, newest first, never the value. `projects:read` |
| POST | `/orgs/{org}/projects/{project}/waf/event-keys` | `{environment_id}` → `201` key with `key`, the value, this once. `409` when the environment has two. `projects:write` plus member/owner |
| DELETE | `/orgs/{org}/projects/{project}/waf/event-keys/{key}` | `204`; events signed with it are refused from the next route update. `projects:write` plus member/owner |

### API routes, trusted gateways, inspection time

Contract: [WAF.md](WAF.md) "API routes", "Trusted gateway", "Where an address comes from" and
"Inspection time and why it runs out".

**Settings.** `settings.api_routes` (`PUT .../waf`) is a list of `{id?, enabled, scope?: all|production|previews,
service_id?, path, match?: exact|segment, methods, content_types?, body?: "json", note?}`, at most 50.
When present it replaces the stored list; an `id` that is not stored is replaced by a new one. A
`service_id` must be a service of the project (`404`); invalid routes are `422`.
`effective.*.api_routes` holds the enabled routes of the environment kind that name no service.
`exclusions[]` (also `POST .../waf/exclusions`) accept `path_match: exact|segment|prefix`; `prefix`
is stored as absent. `api_routes_warning` is present when the project has routes or an exclusion with
`path_match` and a connected ingress node's agent is too old to apply them. The audit record
`project.waf.update` gains the number of `api_routes` and may list `api_routes` in `changed`.

| Method | Path | Result |
|---|---|---|
| POST | `/orgs/{org}/projects/{project}/waf/api-routes/preview` | `{method, path, content_type?, service_id?, kind?: "production" (default)\|"previews", api_routes?}` → `{method_allowed, type_allowed, by?, as_json}`; `by` is `default`, `api_compat` or a route's id, absent when refused. A query in `path` is dropped. `api_routes` tries that list instead of the stored one. Saves nothing. `projects:read` |
| GET | `/orgs/{org}/projects/{project}/waf/api-routes/observed` | `{items: [{service_id, environment_id, method, route, content_type, rules, events, requests, last, covered}], events, truncated}`: protocol-only events of rules 920420 and 911100 grouped, at most 50, most requests first; `events` is how many were read (up to 1000 a rule). `projects:read` |
| GET | `/orgs/{org}/projects/{project}/waf/gateway-keys` | `{items: [{id, environment_id, service_id, created_by?, created_at}]}`, never the value. `projects:read` |
| POST | `/orgs/{org}/projects/{project}/waf/gateway-keys` | `{environment_id, service_id}` → `201` key with `key` (`<id>.<secret>`), this once, `no-store`. `404` not of this project, `409` two exist. `projects:write`, not a viewer |
| DELETE | `/orgs/{org}/projects/{project}/waf/gateway-keys/{key}` | `204`; signatures of the key are ignored from the next route update. `projects:write`, not a viewer |
| GET | `/orgs/{org}/projects/{project}/waf/health` | `{items: [{environment_id, service_id, ...summary, nodes: [{node, ...summary}]}], window_minutes: 60, outcomes: [names in order], nodes_without_timings: [node]}`. `projects:read` |

Health summary: `{requests, timeouts, failed_open, failed_closed, outcomes: {name: n}, wait_ms?, run_ms?,
total_ms?, bodies: [{le, requests, timeouts}], sources?: {source: n}, gateway?: {result: n}}`. The three
times are `{p50, p95, p99}` in milliseconds, absent without a sample. `le` is a size in bytes (0, 1024,
4096, 16384, 65536) and `-1` for the last bucket.

Audit: `project.waf.gateway_key_create` and `project.waf.gateway_key_delete` (`key`, `environment`,
`service`).

**Events** (`GET .../waf/events` and `/platform/waf/events`) gain `kind` (`attack|protocol|rule`),
`source`, `peer_ip`, `route`, `content_type`, `client_request_id` and `trace_id`; each is absent when
unknown, and `route` and `content_type` are `*` when a merged event's requests differ.

**Platform node status** (`GET /platform/waf`) gains `canceled` (requests whose client left, no longer
counted in `timeouts`; absent from older agents), `engine` (`{slots, in_use, waiting, abandoned,
abandoned_total, abandoned_ms, abandoned_max_ms, profiles, configuring, last_configure_ms,
goroutines, heap_bytes, gc_cycles, gc_pause_ms, gc_cpu_percent, cpu_seconds, cpu_percent}`) and
`timings` (a health summary of all services of the node).

Applications send events to `POST /_berth/security-events` on their own hostname, not to the panel
([WAF.md](WAF.md) "Events from the application").

Detection: `{id, org_id, project_id, environment_id, service_id, host, nodes, client, level, shadow,
scope, scope_id, score, window_minutes, requests, signals: [{kind, count, points, types?}], strike?, blocked,
started_at, updated_at, expires_at?, released_at?, released_by?}`. `types` are the event types behind an `app`
signal. `client` is an IPv4 address or an IPv6 /64; `shadow` means the environment only observed; `blocked` counts the requests the ban
refused. A ban of the whole organization is listed in every project; where it started in another one
the item has `foreign: true` and no project, environment, service, host, nodes or signals. Node
`state`: `ok` (holds the current list in full), `syncing` (has not confirmed it), `partial` (no room for
`missing` entries), `unsaved` (enforced, not on disk), `unverified` (took it, and is too old to say
whether in full), `offline`, `unsupported`; for `ip-blocks` also `routes` (has the list, has not confirmed
the routes). A node also has `list_version` and `route_version`, the last it confirmed. A release's
`pending_nodes` includes the unverified ones. `rev` of a detection grows with every change.
`ban_scope` of previews is accepted and acts as `environment`.

Audit: `project.waf.detection_release` (`detection`, `client`, `scope`, `strike`, `pending_nodes`);
`project.waf.event_key_create` and `project.waf.event_key_delete` (`key`, `environment`);
`project.waf.update` gains each environment's `detection` mode and `detection` in `changed`.

Agent stream: `Hello.attack_detection`, `EdgeHost.waf_detection_json`, `AgentMessage.waf_detections_json`
(up), `PanelMessage.waf_bans` (down, `SetWAFBans`, answered with
`CommandResult.waf_bans`: what the node holds) and `PanelMessage.waf_app_events_json` (down: events
other nodes accepted).

## Optional JavaScript extensions

All paths below have `/api/v1` prefix. Authenticated mutations use normal session/CSRF
and explicit OAuth scopes; source/results use `Cache-Control: no-store`.

| Method | Path | Contract |
|---|---|---|
| GET/PUT | `/platform/moe` | platform admin; `{enabled,cpu,memory_mb}`, status includes ingress counters |
| GET | `/orgs/{org}/projects/{project}/scripts` | member; immutable versions and active bindings |
| POST | `/orgs/{org}/projects/{project}/scripts` | owner; `{name,kind,source}`, creates immutable version, max100/project |
| PUT | `/orgs/{org}/projects/{project}/scripts/bindings/{kind}` | owner; `{version_id,fail_closed,revision}`; empty version disables; stale revision409 |
| POST | `/orgs/{org}/projects/{project}/scripts/test` | owner; `{kind,source,input}`; isolated synthetic test,10/min/user, no business effects |
| GET | `/orgs/{org}/projects/{project}/scripts/webhooks` | member; `{webhooks:[{id,service_id,environment_id,created_at,path}]}`, never key |
| POST | `/orgs/{org}/projects/{project}/scripts/webhooks` | owner; `{service_id,environment_id,secret}` (32–256 bytes); returns endpoint path, never key |
| DELETE | `/orgs/{org}/projects/{project}/scripts/webhooks/{webhook}` | owner; revokes the endpoint and its replay hashes, 204; audited |
| POST | `/script-webhooks/{org}/{webhook}` | public signed endpoint; JSON body max96KiB,30/min/binding |

Project kinds: request, webhook, deploy. Organization templates use notification kind.
Each source exports default function(input).
Webhook headers: `X-Berth-Timestamp` Unix seconds (past5min/future1min tolerance), and
`X-Berth-Signature: sha256=<hex HMAC-SHA256(secret,timestamp+'.'+rawBody)>`.
Webhook converter input includes `payload`; output `{event:"deploy",ref?,commit?}` needs
at least one ref/commit, or `{event:"ignore"}` acknowledges the delivery with 200 `{ignored:true}`
and no deployment. Ref must match the prebound service's configured branch; commit
must be7–40 lowercase hex. Successful enqueue202; completed replay200; temporary execution
failure503 is retryable. The signing key is encrypted through panel/secrets.

Request output `{action}` permits allow/log/block (block403), redirect with root-relative
`location` and301/302/303/307/308 status, or respond with400–599 `status`, plain-text `body`
max8KiB and optional numeric `Retry-After` header. Deploy output requires boolean `allow`
and optional fixed reason: policy_denied, approval_required, outside_window, untrusted_source.
Notification output requires title<=256bytes and message<=8KiB; these remain plain text.

Notification templates use owner-only `/orgs/{org}/notifications/scripts` (GET/POST),
`/orgs/{org}/notifications/scripts/binding` (PUT), and
`/orgs/{org}/notifications/scripts/test` (POST), with
org.admin scope. Only notification kind is accepted there; project endpoints reject it.
The existing org notification settings page owns the template UI. Project settings expose
request, webhook and deploy scripts in a separate Advanced entry (`settings/extensions`);
the existing Danger zone entry and URL remain unchanged.

## Geographic routing

See [GEO-ROUTING.md](GEO-ROUTING.md) for activation and fallback semantics.
Platform admins use GET/PUT `/platform/geo` with `{enabled,city,default_node,rules:[{country,regions}]}` (`city`, default false: ingress nodes load db-ip City Lite in addition to the country database, which keeps deciding the country, and the edge sets the `X-Berth-Client-City/-Region/-Latitude/-Longitude` request headers, see [GEO-ROUTING.md](GEO-ROUTING.md#city-headers); a PUT that leaves it out turns it off; each node in the GET reports `database` (the country database), `city`, `city_database` and `city_bytes`) (GET also returns the server-owned `default_node_auto`: the default node was picked automatically because it was saved empty; PUT ignores it, and any non-empty `default_node` is explicit, the control node included);
`revision` is server-owned, and saved enabled is distinct from observed active.
Node PATCH accepts admin-owned `region`. Members read GET `/orgs/{org}/services/{service}/geo`;
member/owner PUT saves `{production,previews}` for eligible public stateless HTTP services.
Responses are no-store, mutations use normal CSRF/OAuth scopes, and all service IDs are org-scoped.

## Edge response cache

See [EDGE-CACHE.md](EDGE-CACHE.md). All paths have the `/api/v1` prefix; responses are
`Cache-Control: no-store`.

| Method | Path | Body / notes |
|---|---|---|
| GET / PUT | `/platform/edge-cache` | admin: `{settings: {enabled, memory_mb, disk_mb, max_object_mb}, nodes: [{node, name, enabled, hits, misses, stale, revalidated, bypass, memory_bytes, disk_bytes, entries, evictions, hosts: [{host, hits, misses}]}]}`. PUT takes `settings` fields (defaults `true, 256, 2048, 8`; `disk_mb: 0` = no disk tier; 422 `field: settings` out of range), saves them under the system setting `edge_cache`, pushes routes and returns the view. `nodes` are the connected ingress nodes that report a cache. Audited `platform.edge_cache.update` |
| GET / PUT | `/orgs/{org}/services/{service}/cache` | `{settings: {off}, platform_enabled}`; PUT (member) takes `{off}`, pushes routes (an `off` service loses its entries on every node) and returns the view. Audited `service.cache.update` |
| POST | `/orgs/{org}/services/{service}/cache/purge` | member: `{prefix?}` (absolute path prefix, at most 512 characters; empty or no body: the whole host) → 202 `{accepted: true, hosts}` with the number of the service's hostnames covered (all environments; storage domains excluded). The purge is pushed to every ingress node and repeated for ten minutes so a reconnecting node runs it once. Audited `service.cache.purge` |

`GET /nodes` adds `edge_cache` to each node: the status above as of the node's last heartbeat,
or `null` when the node is not connected or its agent has no cache.

`GET /nodes` also adds `s3_gateway` to each node: `{connections, environments, dial_failures,
members_down}`, the node's object storage gateway as of its last heartbeat added up over its
environments (`dial_failures` count from the agent's start; `members_down` is how many storage
members its probes see down), or `null` when the node reports none, is not connected or has been
silent for 60 s.

## Edge overview

See [EDGE-OVERVIEW.md](EDGE-OVERVIEW.md). `/api/v1` prefix, `Cache-Control: no-store`.

| Method | Path | Body / notes |
|---|---|---|
| GET | `/platform/edge/overview` | admin: `{totals: {ingress, activating, failed, connected}, cache: {settings, nodes, entries, memory_bytes, disk_bytes, memory_limit_bytes, disk_limit_bytes}, waf: {enabled} \| null, geo: {enabled, state, database_version, error?} \| null, nodes: [row]}`. A row: `{node, name, version, connected, ingress, ingress_phase?, ingress_error?, edge: {running, port, error?} \| null, control: {path, remote_addr, dial_addr?, switch_error?} \| null, http3, compression, cache: edge_cache \| null, waf: {state, version, error?, blocked, blocked_24h, profiles, dropped_profiles} \| null, geo: {state, version, revision, error?, bytes, database?, city?, loaded_at, age_seconds} \| null, http: {requests_per_second, at} \| null}`. `http3` and `compression` are `"on"`, `"off"` or `"unknown"`. `blocked_24h`, `profiles`, `loaded_at` and `age_seconds` are `null` when the agent does not report them. Rows are the nodes that serve ingress or have an `ingress_phase`. The cache limits are the platform setting times the nodes that report a cache. 503 without the agent registry |

## Node Edge runtime logs

`GET /api/v1/nodes/{node}/edge-logs?before={cursor}&level={DEBUG|INFO|WARN|ERROR}` is
platform-admin-only (OAuth `platform:admin`), requires an ingress node, and returns
`Cache-Control: no-store`. Omit `before` for the latest page and `level` for all levels.

```json
{"state":"ready","entries":[{"id":12,"sequence":1,"at":"2026-11-02T12:00:00Z","level":"INFO","message":"edge: listener started"}],"next":"","retention_days":30,"max_mb":30}
```

Each page contains at most 200 entries in chronological collection order. `next` is the opaque
cursor for an older page; filters apply in the database across all retained history. `state`
reflects the current connection: `ready`, `offline`, or `unsupported` (upgrade the Agent).
Offline/unsupported nodes still return saved history. Missing nodes return 404; non-ingress
nodes and invalid cursors/levels return 422. Reads query the platform database, not the Agent.

The collector reads ingress snapshots every five seconds, at most four nodes concurrently,
with three-second RPC deadlines. Boot IDs and per-boot sequences make snapshots idempotent,
including after panel restarts and log expiry. Agent buffers contain the latest 200 events;
uncollected events can be lost on Agent exit or ring overflow. Detectable sequence gaps are
stored as `edge: runtime events lost before collection`; collection is not a durable Agent spool.

History uses `node_cleanup.settings.log_days` and `log_mb` (defaults: 30 days and 30 MB), applying
the size budget per node. Retention age starts at first receipt by the panel, independent of
node clock skew. Age and payload-size cleanup runs once per minute, including when scheduled
node cleanup is disabled; changed settings apply on the next collection cycle. Age filtering
also applies immediately at read time. The payload budget includes 128 bytes of metadata per
entry, excluding SQLite indexes/pages, and can transiently exceed the budget between sweeps.
Node deletion cascades to history and checkpoints. No independent retention setting is added.

Only fixed diagnostic messages are stored: timestamp, level, message and sequence, with no
attributes, raw errors, hostnames, URLs or tokens. DEBUG events are captured even if ordinary
Agent logs start at INFO. This is runtime history, not per-request geographic/access logging.
The UI refreshes its latest page every two seconds; pause/close stops UI reads, while backend
collection continues. History navigation pauses live refresh, and copy exports the shown page.

## Worker to ingress upgrade

Platform-admin-only, OAuth `platform:admin`; writes use normal session/CSRF checks. All
responses are `Cache-Control: no-store`. Paths have the `/api/v1` prefix.

| Method | Path | Result |
|---|---|---|
| GET | `/nodes/{node}/ingress` | `{node, supported, records, blocked, summary, dns}`. Current connection capability, persisted progress and the last backend verification (see below). `dns` is the DNS check over every record of both lists: `{state, total, points_to_node, proxy, other_target, missing, lookup_failed, unchecked}`; it is `unchecked` here, because DNS results are not stored |
| POST | `/nodes/{node}/ingress` | 202 `{state:"preparing"}`; start or retry; audited |
| POST | `/nodes/{node}/ingress/dns-check` | Updated view; bounded DNS queries (20 s for the whole check), never writes records. A record's `state` is `points_to_node`, `cloudflare_proxy`, `other_target`, `missing` (the resolver answered: no address record), `lookup_failed` (timeout or resolver error: says nothing about where the hostname points) or `unchecked` (the check ran out of time before it). `dns.state` is derived from all of them: `incomplete` when any lookup failed or did not run, else `mismatch` when any is `missing` or `other_target`, else `proxied` when any is behind a recognized proxy (the origin cannot be seen), else `pointing` |
| POST | `/nodes/{node}/ingress/recheck` | Verifies every hostname's backends from the node again and returns the updated view. 409 while the node is not a ready ingress or a check is running |
| POST | `/nodes/{node}/ingress/migrate` | `{confirm?}` → 202 `{queued: [result], needs_confirm: [result]}`. Runs the migrate-backend action (below) for every service that blocks one of the node's hostnames with a loopback-published instance. A stateful service stops once, so it is listed under `needs_confirm` until `confirm: true`. 409 while the node is not a ready ingress. Audited `platform.node.ingress_migrate` |

Two readiness notions. "Ingress ready" (`ingress_phase: ready`) means the node's public HTTPS
probe reached its catch-all and its panel relay is healthy. "A hostname can be switched" means
the node reached the backends of that hostname. The view separates them:

- `records`: the hostnames that can be switched now. `blocked`: the ones that cannot yet.
  `summary` is `{switchable, blocked}` (the two lengths).
- Every record carries the DNS fields (`host, kind, type, value, state, addresses,
  check_command, cloudflare_command`) plus `backend`, `checked_at` and `instances`.
- `backend` is `served` (every routed instance answered the node's health check over the
  mesh), `partial` (some did, switchable with a warning), `unserved` (none did) or
  `unchecked` (never verified from this node, a hostname that appeared after the last check).
  Panel hostnames are covered by the relay check and are always `served`. A wildcard is
  `served` only when every hostname it covers is. Otherwise it is blocked and `blocking` lists
  those hostnames.
- `instances`: `[{org_id, service_id, service, environment_id, instance_id, node, node_name,
  addr, ok, reason?, detail?, hint?, migrate?}]`, one per routed instance of the hostname's
  service. `reason` is `loopback_on_node` (published on 127.0.0.1 of another node, never
  dialled), `unreachable` (dial error in `detail`), `unhealthy` (health check failed, HTTP
  status in `detail`) or `agent_unavailable`. `migrate` says how the migrate-backend action
  would recreate the instance: `rolling` (one at a time, no downtime) or `restart` (a stateful
  single-copy service stops once). It is absent when the action does not apply.
- The verification runs during promotion (phase `verifying`, after the public probe), on
  `POST .../recheck`, and shortly after every route push to the node (a deployment changed
  instances). Results are kept on the node row and cleared by a new attempt, a rollback or a
  failure. A backend failure never fails the promotion.

Several replicas of a service do not mean it runs on more than one node. They may all be on
one node, and a hostname served by one node only has no cross-node high availability.

Nodes add `ingress_phase` and `ingress_error`. Phases are preparing, plugins, routes, opening,
verifying, activating, rolling_back, ready, failed; unset means no promotion. The node becomes
an ingress member (`ingress: true`) only with `ready`, after its Agent acknowledged the commit
of the public listener. Existing ingress, pending promotion or
offline intent returns 409 on start; unsupported/disconnected agents or a missing public
node IP return 422. A remote candidate whose rendered panel HTTP origin is loopback-only
also returns 422 before preparation; configure the panel listener on its mesh address first.
A DNS-name public-address override can use the Agent-reported public IP. Ordinary node PATCH cannot set ingress. Failures retain the node and
its workloads; restarting a panel resumes pending preparation/activation/rollback. A retry rechecks every stage.
Temporary public listeners have a container-enforced two-minute lifetime and do not restart.
Only publicly verified nodes enter `activating` (ordinary ingress route maintenance), then
commit and route confirmation complete `ready`. Failed public probes return to private mode.

`records` is empty until ready. It includes panel names, preview wildcards and deployed public
HTTP service domains (including independent overrides); TCP database domains are excluded.
The console groups direct application hostnames under a suggested wildcard with the same
type and target, rather than suggesting duplicate records. Each hostname is still checked
individually to detect explicit-record overrides; this grouping does not prove wildcard
coverage in the DNS provider. Uncovered panel/custom domains remain separate, optional
suggestions. Each record has `host`, `kind`, `type` (A/AAAA), `value`, `state`, `addresses`, `check_command`,
and `cloudflare_command`. Commands contain only public metadata and shell environment variable
placeholders, never saved DNS credentials. The Cloudflare example creates a new DNS-only record;
existing records must be edited rather than duplicated. DNS states are `unchecked`, `missing`,
`points_to_node`, `other_target`, and `cloudflare_proxy`. The last cannot verify the configured
origin. Checks use the panel resolver, four workers and a 20-second deadline, with only one
check run at a time. They do not require every domain to use this ingress or change readiness.

## Optional Service OpenTelemetry

See [OTEL.md](OTEL.md) for isolation, three-hop reporting, per-org SQLite storage, and `moejs`
hooks. All paths below have the `/api/v1` prefix, set `Cache-Control: no-store`, return `503` if
the OTel manager is not configured, and scope tenant reads/writes through `store.Org(orgID)`.

| Method | Path | Role / Scope | Body / notes |
|---|---|---|---|
| GET | `/plugins/otel` | platform admin (`platform:admin`) | `{settings: {enabled, cpu_limit, memory_limit_mb, retention_days, warm_retention_days, max_storage_mb_per_org, grpc_port?}, nodes: [{node, name?, state, version, error?, rss_bytes, isolated, grpc_port?, edge_tracing?, spans_in, metrics_in, logs_in, dropped, rate_limited, batches_sent, batches_failed, destinations?, services?}], org_storage: [{org_id, org_slug, traces_bytes, metrics_bytes, warm_bytes, warm_retention_days, total_bytes, max_bytes, retention_days, trace_count, oldest_trace_at?}]}` |
| PUT | `/plugins/otel` | platform admin (`platform:admin`) | `{enabled, cpu_limit? (1–16, default 1), memory_limit_mb? (64–4096, default 128), retention_days? (1–90, default 90), warm_retention_days? (30–1095, default 365), max_storage_mb_per_org? (32–102400, default 100), grpc_port? (0 or 1–65535, default 7303)}` → same shape as GET; reconciles worker/ingress nodes. Audited `platform.otel.update` |
| GET | `/orgs/{org}/projects/{project}/otel/overview` | viewer (`projects:read`) | Query `environment_id?` (defaults to production) → `{plugin_enabled, capability_enabled, items: [{service_id, service_name, service_slug, mode, active, data_status, last_received_at?, requests_1h, error_rate_1h, p95_ms_1h}]}`. `data_status` is `receiving`, `idle`, `never_received`, `rate_limited`, `plugin_offline`, or `disabled` |
| GET | `/orgs/{org}/projects/{project}/otel/service-map` | viewer (`projects:read`) | Query `environment_id?`, `from?`, `to?` (RFC 3339, default last 1 h, max 90 d) → `{edges: [{source_service_id, source_service_name, target_service_id, target_service_name, calls, errors, error_rate, avg_ms}]}` |
| GET | `/orgs/{org}/projects/{project}/otel/traces` | viewer (`projects:read`) | Query `environment_id?`, `service_id?`, `status?` (`ok`\|`error`\|`unset`), `operation?`, `http_status?` (100–599), `deployment_id?`, `min_duration_ms?`, `trace_id?` (32-hex trace ID or `X-Berth-Id`/`X-Berth-Request-Id`), `request_id?` (exact `X-Berth-Request-Id` or `X-Berth-Id`), `from?`, `to?` (default last 24 h), `limit?` (1–200, default 50), `before_id?` → `{items: [OTelTraceSummary]}` |
| GET | `/orgs/{org}/services/{service}/otel/env-preview` | viewer (`services:read`) | Query `environment_id?` → `{active, reason?, data_status, last_received_at?, variables: [{key, value, masked?}]}`; `OTEL_EXPORTER_OTLP_HEADERS` is always returned masked |
| GET | `/orgs/{org}/services/{service}/otel/red` | viewer (`services:read`) | Query `environment_id?`, `from?`, `to?` (default last 1 h, max `1095 d` / 3 years; auto-routes `1m` / `1h` / `1d` warm yearly shards) → `{from, to, resolution_seconds, total_requests, total_errors, error_rate, p50_ms, p95_ms, p99_ms, series: [{bucket, requests, errors, error_rate, p50_ms, p95_ms, p99_ms, avg_ms}], operations: [{operation, requests, errors, error_rate, p50_ms, p95_ms, p99_ms, avg_ms, total_time_ms, time_share}]}` |
| GET | `/orgs/{org}/services/{service}/otel/traces` | viewer (`services:read`) | Query `environment_id?`, `status?`, `operation?`, `http_status?`, `deployment_id?`, `min_duration_ms?`, `trace_id?` (32-hex trace ID or `X-Berth-Id`/`X-Berth-Request-Id`), `request_id?`, `from?`, `to?` (default last 24 h), `limit?` (1–200, default 50), `before_id?` → `{items: [OTelTraceSummary]}` |
| GET | `/orgs/{org}/traces/{trace}` | viewer (`services:read`) | `trace` must be 32 lowercase hex chars → `{trace_id, request_id?, started_at, duration_ms, status, span_count, error_count, services, spans: [{trace_id, span_id, parent_span_id?, service_id, service_name, environment_id, name, kind, start_unix_ns, duration_ms, status, status_message?, attributes?, events?}], external_url?}`; stitches cross-node spans of the org |
| GET | `/orgs/{org}/otel-destinations` | member (`org:admin`) | `{items: [DestinationView], storage: OTelOrgStorageUsage}`. Header values are never returned (`headers: [{name, last4}]`); `status` aggregates per-node delivery counters |
| POST | `/orgs/{org}/otel-destinations` | owner (`org:admin`) | `{name, target_type?: "external"\|"service", protocol?: "http"\|"grpc", endpoint?, target_service_id?, target_port?, headers?: [{name, value}], signals?: ["traces"\|"metrics"\|"logs"], project_ids?, include_previews?, trace_url_template?, enabled?}` → `201 DestinationView` (max 16 headers). External `endpoint` must be a public `https://` URL (SSRF-checked; no trailing `/v1/{signal}` for HTTP; no path/query for gRPC). `service` targets require an org-owned `target_service_id` and `target_port` (1–65535). `trace_url_template` must be `https://` (substitutes `{{trace_id}}`). Audited `otel_destination.create` |
| PUT | `/orgs/{org}/otel-destinations/{destination}` | owner (`org:admin`) | Same body as POST → `200 DestinationView`. A header with `value: null` keeps its saved secret **only** when `target_type`, `protocol`, and external `scheme://host:port` (or `target_service_id` + `target_port`) are unchanged; otherwise `422`. Omitted headers are removed. Audited `otel_destination.update` |
| DELETE | `/orgs/{org}/otel-destinations/{destination}` | owner (`org:admin`) | `204`; triggers node config resync. Audited `otel_destination.delete` |
| POST | `/orgs/{org}/otel-destinations/{destination}/test` | owner (`org:admin`) | Rate-limited; sends one synthetic OTLP probe (10 s timeout, no retries) → `{ok, error_class?, status_code?}` (`error_class`: `blocked`, `dns`, `tls`, `timeout`, `network`, `auth`, `rate_limited`, `unavailable`, `rejected`, `server_error`) |
| GET | `/orgs/{org}/projects/{project}/errors` | viewer (`projects:read`) | Query `environment_id?`, `service_id?`, `status?` (`open`\|`resolved`\|`ignored`\|`all`), `q?`, `deployment_id?`, `sort?` (`last_seen`\|`count`), `limit?` (1–200, default 50), `before?` → `{items: [ErrorIssueSummary], next?}` |
| GET | `/orgs/{org}/services/{service}/errors` | viewer (`services:read`) | Same filters scoped to one service → `{items: [ErrorIssueSummary], next?}` |
| GET | `/orgs/{org}/errors/{issue}` | viewer (`services:read`) | Full error issue detail including culprit, normalized fingerprint, deployment bounds, sample stacktrace/attributes/trace link, 14-day hourly bucket trend, and `buckets_1d` warm daily trend buckets |
| PATCH | `/orgs/{org}/errors/{issue}` | non-viewer (`services:write`) | `{status?: "open"\|"resolved"\|"ignored", assigned_to?: "<user_id>"\|""}` → updated issue (audited `otel.error.update`) |
| DELETE | `/orgs/{org}/errors/{issue}` | `owner`/`admin`/`eng` (`services:write`) | `204`; deletes the error issue and its 1m/1h buckets (audited `otel.error.delete`) |
| GET | `/orgs/{org}/services/{service}/otel/sentry-dsn` | viewer (`services:read`) | Query `environment_id?` → `{enabled, project_num?, dsn?, dsn_masked?, key_last4?, ingest_url?, environment_id?, created_at?}`; viewers and read-only (`services:read`-only) bearer tokens see only `enabled`, `project_num`, `dsn_masked`, and `key_last4`, while members/owners (or bearer tokens with `services:write`) also receive the full `dsn` (`Cache-Control: no-store`) |
| POST | `/orgs/{org}/services/{service}/otel/sentry-dsn` | member/owner (`services:write`) | `{environment_id?}` → creates or rotates the numeric `project_num` + 32-hex public key and returns the full Sentry-compatible DSN (`Cache-Control: no-store`, audited `otel.sentry_dsn.upsert`) |
| DELETE | `/orgs/{org}/services/{service}/otel/sentry-dsn` | member/owner (`services:write`) | Query `environment_id?` → `204`; revokes the Sentry DSN for that `(service, environment)` (audited `otel.sentry_dsn.delete`) |
| GET | `/orgs/{org}/services/{service}/otel/sourcemaps` | viewer (`services:read`) | Query `release?` → `{items: [{id, service_id, release, deployment_id?, file_path, size_bytes, uploaded_by?, created_at}]}` |
| POST | `/orgs/{org}/services/{service}/otel/sourcemaps` | member/owner (`services:write`) | Accepts either `application/json` `{release, deployment_id?, files: [{path, map}]}` or `multipart/form-data` (`release`, `deployment_id?`, `name?`, `file`/`files` parts, up to 12 MiB, validated Source Map v3 JSON) → `201 {items}` (audited `otel.sourcemaps.upload`) |
| POST | `/orgs/{org}/services/{service}/sentry-compat/releases/{release}/files{/}` | member/owner (`services:write`) | `sentry-cli` / `@sentry/webpack-plugin` compatible `multipart/form-data` release file upload (`name` + `file`, up to 12 MiB, validated Source Map v3 JSON) → `201 {id, name, sha1, size, dateCreated}` (audited `otel.sourcemaps.upload`) |
| DELETE | `/orgs/{org}/services/{service}/otel/sourcemaps/{sourcemap}` | member/owner (`services:write`) | `204`; deletes an uploaded Source Map artifact (audited `otel.sourcemaps.delete`) |
| POST / OPTIONS | `/sentry/api/{project_num}/envelope{/}` & `/store{/}` | public (Sentry key) | Official Sentry SDK ingestion endpoints (`X-Sentry-Auth`, `?sentry_key=`, or envelope `dsn`, gzip/deflate up to `512 KiB`, IP + project rate limits, CORS enabled). Symbolicates JS/TS stacktraces via uploaded Source Maps, stores up to 15 sanitized breadcrumbs (`berth.breadcrumbs`) and browser/OS/runtime/masked-user context (`sentry.*`), and upserts into per-org `errors.db` |

## Tiered telemetry storage & cold Parquet archives

All paths below have the `/api/v1` prefix and set `Cache-Control: no-store`. Service metrics
(`/orgs/{org}/services/{service}/metrics`), HTTP router metrics (`/http-metrics`), and node
metrics (`/nodes/{node}/metrics`) accept `since` up to `1095` days (3 years) and auto-route
between `1m` hot, `1h` hot rollup, and `1d` warm yearly shards (`resolution_seconds`, `tier`,
and `series` / `used_mb_max`).

| Method | Path | Role / Scope | Body / notes |
|---|---|---|---|
| GET | `/platform/telemetry` | platform admin (`platform:admin`) | `{settings, system_hot_bytes, system_warm_bytes, system_warm_years, migrated_from_db, org_storage, duckdb?}`; S3 credentials are write-only (only `credentials_configured` + `access_key_last4` returned); `duckdb` reports pinned DuckDB CLI binary status (`installed`, `version`, `source`, `platform`, `expected_sha256`) |
| PUT | `/platform/telemetry` | platform admin (`platform:admin`) | Updates hot/warm retention (up to `1095 d`), `edge_hll_precision` (`10`\|`12`\|`14`), per-org warm quota (`64–102400` MB), cold archive config (`mode`: `off`\|`local`\|`s3`\|`s3_only`, `datasets`: `["otel-traces","waf-events","edge-events"]`, `retention_days`: `90–1095`, `max_local_mb_per_org`: `64–102400`, `encryption`: `encrypted`\|`plaintext`, `overflow_policy`: `fifo_with_alert`\|`pause_prune`, `s3`, optional write-only `s3_access_key`/`s3_secret_key`/`s3_session_token`/`clear_s3_credentials`), `raw_ingest` (100% raw Edge Parquet micro-batch + compaction settings), and `duckdb_query` (`enabled`, `memory_limit_mb`, `threads`, `timeout_seconds`, `max_scan_mb`). Broadcasts updated `SetEdgeIngestConfig` to connected ingress nodes; audited `platform.telemetry.update` without secrets |
| POST | `/platform/telemetry/duckdb/install` | platform admin (`platform:admin`) | Downloads, SHA-256 verifies, and installs the pinned official `duckdb` CLI release (`v2.0.1`) under `<DataDir>/plugins/duckdb/` → `BinaryStatus`. Audited `platform.telemetry.duckdb_install` |
| GET | `/orgs/{org}/projects/{project}/waf/trend` | viewer (`projects:read`) | Query `range?` (`7d`\|`30d`\|`90d`\|`180d`\|`1y`\|`3y`, default `30d`), `service?`, `env?` → `{range, from, to, items: [WAFDailyStat]}` |
| GET | `/orgs/{org}/telemetry/archives` | org-wide viewer (`org:admin`) | Requires org-wide membership (`access_scope: all_projects`; project-scoped members get `403`); query `dataset?` (`otel-traces`\|`waf-events`\|`edge-events`) → `{items: [ColdArchivePartition]}` scoped to the org |
| POST | `/orgs/{org}/telemetry/archives/export` | org-wide `eng`/`owner` (`org:admin`) | Requires org-wide `eng`/`owner` (`access_scope: all_projects`; `viewer`/`qa`/project-scoped get `403`); rate-limited (`20/min` per user) & audited; `{dataset, day_utc (YYYY-MM-DD), part?, trace_id?, request_id?}`. With `trace_id`/`request_id`, returns `{dataset, day_utc, items}` JSON from that day's archive; otherwise streams a decrypted `application/vnd.apache.parquet` file |
| POST | `/orgs/{org}/telemetry/query` | org-wide viewer (`org:admin`) | Runs an isolated on-demand read-only DuckDB analytical query over the org's verified/decrypted/purge-scrubbed cold Parquet archives (no raw user SQL); rate-limited (`20/min` per user) & audited `org.telemetry.duckdb_query`. Body: `{dataset ("edge-events"\|"waf-events"\|"otel-traces"), from?, to?, mode? ("summary"\|"timeseries"\|"breakdown"\|"rows"), service_id?, environment_id?, project_id?, group_by?, bucket? ("auto"\|"1m"\|"5m"\|"1h"\|"1d"), filters?, limit? (1–500), offset? (0–10000)}` → `{dataset, mode, from, to, partitions_scanned, bytes_scanned, rows_scanned, execution_ms, rows, truncated?}` |
| POST | `/orgs/{org}/telemetry/compact` | org-wide `eng`/`owner` (`org:admin`) | Triggers immediate Parquet micro-batch compaction for the org, merging micro-parts into sorted 65,536-row-group files and scrubbing pending purges; rate-limited (`20/min` per user) & audited `org.telemetry.archive_compact` → `CompactionReport` |

Deleting a service (`DELETE /orgs/{org}/services/{service}`) or project
(`DELETE /orgs/{org}/projects/{project}`) automatically purges all matching telemetry rows across
hot SQLite (`hot.db`, OTel `traces.db`/`metrics.db`), active and sealed (`0400`) warm yearly
shards, and cold Parquet archives (local + S3/R2, with durable `pending_purges` retry and
immediate read/export filtering if S3 is temporarily unreachable).

## Zero-container edge static sites

Create a service with `kind: "static"` and `source: {"type":"static"}` for direct publishing,
or a Git source with a repository for builds. Existing Git sources with an empty repository
still accept uploads. The service uses no port or container. Public access defaults to true
for static sites. When a base domain is available, creation provisions a production hostname
and sends the waiting route to Edge. Explicit `public: false` disables that route.
Environment summaries include the live `static_file_count` and `static_bundle_size` in bytes.

| Method | Path | Role / Scope | Body / notes |
|---|---|---|---|
| GET / PUT | `/platform/static-storage` | platform admin (`platform:admin`) | Configure the default backend (`local`, `external_s3`, `internal_s3`) |
| GET / PUT / DELETE | `/orgs/{org}/static-storage` | org-wide read (`org:read`), owner writes (`org:admin`) | Optional org override with sealed credentials |
| POST | `/orgs/{org}/services/{service}/static-upload` | non-viewer (`deploy`) | Raw tar, tar.gz, ZIP or single file, or multipart with one `file`, `archive` or `bundle` part. Supply a single file's name via `filename`, Content-Disposition or multipart. Query parameters take precedence over form fields |
| POST | `/orgs/{org}/services/{service}/static-files` | non-viewer (`deploy`) | JSON object with `files: [{path, content, encoding?}]`. Default `utf8`, also accepts `base64`. Limit 16 MiB for the complete request, 1 MiB over remote MCP |
| PATCH | `/orgs/{org}/services/{service}/static-files` | non-viewer (`deploy`) | Incremental JSON with `upsert` and/or `delete`. Same request limits as POST |
| GET | `/orgs/{org}/services/{service}/static-diff?from={a}&to={b}` | viewer (`services:read`) | Compare retained deployment IDs belonging to this service |
| POST | `/orgs/{org}/services/{service}/static-fork` | engineer or above (`services:write` + `deploy`) | Create an independent site from a retained snapshot |
| POST | `/orgs/{org}/sandboxes/{sandbox}/publish-static` | engineer or above (`sandboxes:write` + `deploy`) | Publish a workspace file or directory. Creating a service or changing settings also needs `services:write` |
| GET | `/orgs/{org}/deployments/{deployment}/static-files` | viewer (`services:read`) | Retained snapshot as `{deployment_id, sha256, size_bytes, file_count, raw_bytes, backend, files, redirects, headers}`. Files sorted by path carry `path, size, content_type, etag, sha256, br_size?, gz_size?, immutable?` |
| GET | `/orgs/{org}/deployments/{deployment}/static-files/{path}` | viewer (`services:read`) | Exact, case-sensitive manifest path with each component URL-encoded. Returns an octet-stream attachment up to 4 MiB (413 above this), with `nosniff` and `Cache-Control: no-store` |
| GET / HEAD | `/_berth/static-ready` | Edge host only | GET returns `{"ready":false}` while waiting, then `{"ready":true}`. Uncached, 404 on other service types |

POST to `static-upload` or `static-files` replaces the whole site. Pass options as query/form fields for uploads or JSON
properties for inline publishes. A typical inline request is

```json
{
  "source": "mcp",
  "base_deployment_id": "",
  "ttl_seconds": 86400,
  "files": [{"path":"report.html","content":"<h1>Daily report</h1>"}]
}
```

- `environment_id` defaults to production. `message` is the deployment title.
  `source` is `web` (default), `cli` or `mcp` and maps to trigger `upload`, `cli` or `mcp`.
- Archives accept `strip_root=auto` (default), `true` or `false`. Auto and true remove a
  single common wrapper directory. A lone HTML file becomes `index.html` unless
  `promote_single_html=false`. Inline paths retain their directories by default.
- `base_deployment_id` checks the live version. The empty string expects no deployment.
  A mismatch or pending publish returns 409 `version_conflict` with `live_deployment_id`,
  `live_trigger` and `live_at` alongside `error`. Inspect the snapshot before retrying.
  `force=true` bypasses this check and deduplication. Release policy and quotas still apply.
- A new deployment returns **201** with the deployment fields, `url` and `unchanged: false`
  in one object. The URL can be empty without a domain. **200** with `unchanged: true`
  reuses the live deployment when bundle SHA-256 and compiled rules match. New deployments
  begin queued and may be held for approval.
- Optional `spa_fallback`, `clean_urls`, `auto_viewer`, `directory_listing`, `auto_evumi` and `ttl_seconds`
  update service-wide settings even on an unchanged publish. These fields, including
  explicit `false` and `0`, require architecture edit permission and, for bearer tokens,
  both `deploy` and `services:write`. Omit them for a content-only publish with `deploy`.
  TTL is 1–31,536,000 seconds, or 0 to clear. Service PATCH accepts
  `static.expires_at` as a future RFC 3339 timestamp within 365 days or null to clear.
  Expiry pauses the service and withdraws routes. Extend or clear the expiry before resuming.
- `static.redirects` and `static.headers` replace the corresponding rule arrays on PATCH.
  Empty arrays clear them. They compile with the uploaded or built `_redirects` and
  `_headers` at the next publish. Rollback reuses the retained bundle and compiled rules.
  `auto_viewer` and `directory_listing` default off and only apply without an index.
  Single Markdown, CSV, TSV, JSON and SVG files get an automatic preview unless the
  artifact is explicitly a `site` with its viewer off. Enabling either option presents
  image-only collections as galleries.

Direct uploads, inline files, patches, forks and sandbox publishes share a limit of ten requests per minute per user and organization,
two simultaneous uploads per organization, deployment and storage quotas, and release
controls. The panel rejects links, unsafe or reserved paths, more than 20,000 files, files
over 32 MiB and bundles over 256 MiB. Snapshot reads share a limit of 60 per minute per
user and organization. Foreign or pruned snapshots and absent paths return 404.
Audit events record deployment and channel metadata without file bodies.

Direct publishing persists `==> Upload` and `==> Validate & Pack` before returning.
Deployment then appends `==> Staging`, `==> Switching` and `==> Live` or a failure.
Use the ordinary deployment detail, `/build-log`, `/stream` and
`/services/{service}/logs/search?source=build` endpoints for all sources.

### Artifact gallery and analytics

Each artifact is one `kind: "static"` service. The organization quota reports
`usage.static_sites` against `limits.max_static_sites` (100 by default) and
`usage.static_bytes` against `limits.max_static_mb` (1,024 MiB by default).
`usage.services` and `limits.max_services` cover container services. A fork uses another
static slot and a new bundle. Pausing a site preserves its slot and retained data.
A quota of zero inherits the platform setting.

`GET /orgs/{org}/artifacts?range=7d&project_id={project}` requires viewer access and
`services:read` for bearer tokens. Both parameters are optional. Supported ranges
are `24h`, `7d` (default) and `30d`. Other ranges return 422. The response is
`{items, evumi_available}` with `Cache-Control: no-store`. Each item has the service
list fields, production environment status and two additional objects.

- `traffic` contains `requests`, `visitors`, `bytes`, `status_2xx`, `status_4xx`,
  `status_5xx` and `sparkline`. Totals use the service Edge report window and sum
  daily visitor estimates. The trend always contains seven request counts in UTC
  day order, oldest first, ending with today. Days without requests are zero.
- `evumi` contains `tracked`, `bound` and `collecting`. They distinguish local
  tracking, an authorized site binding and active Edge script injection.
  `evumi_available` indicates an active provider registered in this organization.

Project-scoped machine tokens and members with `selected_projects` see only allowed
projects. An inaccessible `project_id` returns 404. Edge counts requests independently
of Evumi. For the full report use `GET /orgs/{org}/services/{service}/edge-traffic`.

Set `static.auto_evumi` on service creation or PATCH, or `auto_evumi` on publication.
When omitted on creation, an active provider enables automatic tracking on public sites
with no expiry or more than 24 hours remaining. `true` includes shorter lifetimes.
`false` opts out and removes tracking. PATCH with `null` restores the default.
A fork evaluates its own settings and destination provider. The panel asynchronously
enables the project capability and tracks production. A bearer token needs
`services:write` for automatic tracking and `capabilities:write` to enable a
missing project capability. Insufficient scopes skip provisioning without
blocking publication. A service needs its own OAuth
grant to bind or create the Evumi site. After authorization, automatic collection
uses the service's eligible domain and checks for an existing tracker. Resuming
or extending the site's lifetime preserves a manual collection opt-out. Provider
failures do not delay publication. Expiry and deletion remove the Berth binding
without deleting an Evumi account or its historical reports.

### Artifacts and version history

A PATCH starts from the live snapshot, preserves untouched paths and compiles updated
rules. It never renames a single HTML file. Use the reviewed deployment ID for optimistic
concurrency. Omitting the ID pins the live version at the start of the request. After a
409, compare the two versions and reconcile before retrying.

```json
{
  "base_deployment_id": "dep_reviewed",
  "source": "web",
  "message": "Refresh the report",
  "upsert": [{"path":"assets/totals.json","content":"[1,2,3]"}],
  "delete": ["assets/old.csv"]
}
```

Use unique, relative paths across both lists. Empty file content is valid. The resulting
snapshot must contain a file. The same 201 / 200 response includes `service_id`,
`deployment_id`, `url`, `status` and `unchanged`. Look for `==> Patch` in the build log for
per-file changes. Diff returns four path-sorted arrays, `added`, `removed`, `modified`
and `unchanged`. Entries include `path`, `text`, and the applicable `before_size`,
`after_size`, `before_sha256` and `after_sha256`. Fetch text on demand from the deployment
file endpoint. Compiled rules are available on the snapshot manifest.

Fork accepts `{name, project_id?, deployment_id?, environment_id?, message?, ttl_seconds?, auto_evumi?}`. It defaults
to the same project and the live production version. The environment selects the source.
The destination gets a separate production deployment, domain and storage object. It
inherits visibility, metadata, viewer options and site rules. Its project supplies access
policy and storage. Build credentials, proxy bindings, state and expiry are excluded.
The audit action is `service.static_fork`.

Sandbox publishing accepts `{path, project_id?, service_id?, name?, env?, message?,
ttl_seconds?, auto_evumi?, auto_viewer?, directory_listing?}`. Use a path relative to `/home/user` or
an absolute path there. The sandbox must be running. Choose an existing site by
`service_id` or create one in the given project (defaulting to the sandbox project).
`env` accepts an ID or name. For project-scoped sandboxes the equivalent route is
`/orgs/{org}/projects/{project}/sandboxes/{sandbox}/publish-static`. The panel audits
`sandbox.publish_static`. The same deployment stream and release gates apply to both flows.

### Artifact settings and same-origin endpoints

Set these fields inside `static` on service create or update. The first four also work
as top-level options on a direct upload or patch with settings permission.

- `artifact_kind` accepts an empty string for automatic classification, `site`, `doc`,
  `slides`, `data`, `diagram` or `gallery`. `title` allows 120 characters and `description`
  allows 500. `tags` accepts up to ten normalized, deduplicated labels of 64 characters each.
- `proxy_routes` accepts up to ten entries such as
  `{"prefix":"/api/","service_id":"svc_example","strip_prefix":true}`.
  Each prefix ends with a slash. The longest matching prefix wins. A target must be an
  HTTP service or Worker in the same organization and project. Only instances from the
  current environment are eligible. This exposes the target through the site's origin,
  including when the target has no public hostname. Keep private APIs authenticated.
- `state_enabled` requires project KV. GET `/_berth/state/{key}` reads JSON on the
  published host. PUT stores UTF-8 JSON up to 64 KiB and DELETE removes it. Both return
  204 on success. Keys match `[A-Za-z0-9][A-Za-z0-9_.-]{0,127}`. Access follows the site's
  gate. Writes require a signed-in member on a protected environment unless
  `state_public_write` is explicitly enabled. A share link alone grants no member rights.
  Each ingress allows 60 reads and 20 writes per minute per client IP and service.
  The environment's KV prefix contains `artifact:<service_id>:<key>`. Data persists across
  publishes. Use this endpoint only for content intended for the site's visitors.

## Public TCP/UDP port exposure

Exposes non-HTTP TCP/UDP ports on ordinary services via Phase 1 Direct (host port on the
service's worker node) or Phase 2 Forwarded (L4 TCP forwarder on a chosen ingress/listener node
forwarding over the node mesh to the worker). Default allocatable range is `20000–29999` plus
optional platform-allowlisted custom ports.

`host_port` (optional, 0 = auto) must be in the auto range `20000–29999`, or in the platform
allowlist (`allowed_custom_public_ports`, a platform admin sets it; empty by default). Ports below
1024 (so 22, 25, 53, 80, 443), the platform's reserved ports and the ephemeral range
`32768–60999` are never allowed. Anything else is a 422 naming this rule. A direct TCP public port
on a container port that is also one of the service's `extra_ports` is a 422 too: remove it from
`extra_ports`, or use `mode: "forwarded"`.

Changing the set of direct ports (adding, removing or moving a host port) redeploys a running service: the container itself must publish the new host port, so the response carries `redeploy_queued` and a recreate service is unavailable for the length of that deployment. Changing only `allow_cidrs` or the rate limit of ports a running instance already holds is pushed live without a redeploy.

`state` of a port: `active` (direct) and `serving` (forwarded) mean the node listens and forwards
the port. They do not mean it is reachable from the internet: Berth cannot see the cloud provider's
firewall or security group, which must allow the host port (the `cloud_firewall` warning is always
returned with the ports). A cloud firewall that drops everything but 22, 80 and 443 makes an `active`
port time out. Templates declare public ports with `x-berth-public-ports` (see "Compose mapping").

| Method | Path | Role / Scope | Body / notes |
|---|---|---|---|
| GET / PUT | `/platform/public-ports/` | platform admin (`platform:admin`) | `{allowed_custom_public_ports, default_udp_rate_limit_pps}` — configure allowed ports outside `20000–29999` and default per-IP UDP packet rate limit |
| GET | `/orgs/{org}/services/{service}/public-ports` | viewer (`services:read`) | List configured public TCP/UDP port mappings and live runtime status (`state`: `active`/`serving`/etc., `allowlist_enforced`, assigned `host_port`, listener node) |
| PUT | `/orgs/{org}/services/{service}/public-ports` | `owner`/`admin`/`eng` (`services:write`) | Replace `{ports: [{container_port, protocol ("tcp"\|"udp"), host_port?, mode ("direct"\|"forwarded"), allow_cidrs?, proxy_protocol?, listener_node_id?, rate_limit_pps?}]}` (`[]` clears); enforces `max_public_ports` org quota and rejects static/database services |

## Public status pages

Organizations can publish sanitized public status pages backed by Berth services and uptime
monitors with manual incident timelines and Atom 1.0 feeds.

| Method | Path | Role / Scope | Body / notes |
|---|---|---|---|
| GET / POST | `/orgs/{org}/status-pages` | GET org-wide; POST `owner`/`org-eng` | List or create status pages (`{slug, title, description?, custom_domain?, enabled?, show_uptime?}`) |
| GET / PATCH / DELETE | `/orgs/{org}/status-pages/{page}` | GET org-wide; writes `owner`/`org-eng` | Read, update, or delete one status page |
| PUT | `/orgs/{org}/status-pages/{page}/items` | `owner`/`org-eng` | Replace monitored components (`service` or `uptime_monitor` items with display names and ordering) |
| POST / PATCH / DELETE | `/orgs/{org}/status-pages/{page}/incidents` | `owner`/`org-eng` | Create, update, or delete public incidents (`{title, status, impact, message?, affected_item_ids?}`); `POST .../incidents/{incident}/updates` appends a timeline update |
| GET | `/public/status/{slug}` | Public (no auth) | Cached sanitized status page JSON with live component states, active/recent incidents (active incidents sorted newest-first), and uptime history |
| GET | `/public/status/{slug}/feed.atom` | Public (no auth) | Atom 1.0 XML incident feed |

## Isolated sandboxes

Org-scoped, ephemeral gVisor containers for AI agents, code interpreters, and one-off scripts.
Org-wide `all_projects` membership is required (members with `selected_projects` scope receive
403). Environment variables are write-only (metadata and `last4` only) and encrypted at rest with
the org DEK; exec output is redacted on the agent before transmission. Dedicated OAuth scopes
`sandboxes:read` and `sandboxes:write` (high-risk, step-up, 24 h third-party cap) allow remote MCP
clients to use sandboxes without granting `terminal` access to production containers.

| Method | Path | Role / Scope | Body / notes |
|---|---|---|---|
| GET / PUT | `/platform/sandboxes/settings` | platform admin (`platform:admin`) | `{allow_standard_runtime, prepull_templates, warm_pool}` — platform sandbox policy (warm pool defaults to empty / `0`) |
| GET / POST | `/orgs/{org}/sandboxes/templates` | GET `viewer+` (`sandboxes:read`); POST `eng+` (`sandboxes:write`) | List built-in templates (`code-interpreter`, `claude-code`, `codex`, `bosun-claude-code`, `bosun-codex`, `alpine`, `void`, `debian`, `arch`, `base`, `python`, `node`, `bun`, `go`, `rust`), org custom templates, and resource defaults; or create a custom template preset (`registry_credential_id` requires org `owner`) |
| GET / PATCH / DELETE | `/orgs/{org}/sandboxes/templates/{template}` | GET `viewer+` (`sandboxes:read`); PATCH/DELETE `eng+` (`sandboxes:write`) | Inspect, update, or delete one org custom sandbox template (env returns `key` + `last4` only) |
| GET / POST | `/orgs/{org}/sandboxes` (and `/orgs/{org}/projects/{project}/sandboxes`) | GET `viewer+` (`sandboxes:read`); POST `eng+` (`sandboxes:write`, 20/min) | List (`?status=&node_id=&project_id=&external_user_id=&limit=`) or create a sandbox (`{name?, project_id?, template?, template_id?, image?, registry_credential_id?, node_id?, cpu_milli?, memory_mb?, disk_mb?, pids_limit?, network_mode? ("isolated"\|"internet"\|"allowlist"), egress_allowlist?, egress_secrets?, runtime_mode? ("runsc"\|"standard"), rootfs_mode? ("readonly"\|"writable"), storage_mode? ("tmpfs"\|"volume"), workspace_mode? ("workspace-write"\|"read-only"), lifecycle_mode? ("ephemeral"\|"persistent"), idle_action? ("kill"\|"stop"\|"pause"), external_user_id?, env?, idle_timeout_seconds?, from_snapshot_id?, startup?}`) → 201 `Sandbox`. `startup` is described in "Startup process" below. In `tmpfs` mode `disk_mb` is bounded to 75% of `memory_mb` (implicit defaults clamp automatically); `volume` mode supports persistent named volumes up to 50 GiB and breaks the 24h cap when `lifecycle_mode: "persistent"`. Project-scoped routes also accept project-scoped `bmt_` machine tokens and `selected_projects` members with strict project isolation. |
| GET / DELETE | `/orgs/{org}/sandboxes/{sandbox}` | GET `viewer+` (`sandboxes:read`, or `bst_v1`); DELETE `eng+` (`sandboxes:write`) | Inspect sandbox metadata (env/egress_secrets return `key`/`name` + `last4` only, plus `data_url` when direct worker data plane is active) or destroy and delete record. GET of one sandbox adds `startup.status` |
| PATCH | `/orgs/{org}/sandboxes/{sandbox}` (and `/orgs/{org}/projects/{project}/sandboxes/{sandbox}`) | `eng+` (`sandboxes:write`) | Change the image of a stopped `volume` sandbox: `{image? \| template? \| template_id?, registry_credential_id?}` → `Sandbox`. See "Changing the image" below |
| GET | `/orgs/{org}/sandboxes/{sandbox}/stats` | `viewer+` (`sandboxes:read`, or `bst_v1` `stats`) | Live CPU/RAM/network counters plus `/home/user`, `/tmp`, and `/` mount usage |
| POST | `/orgs/{org}/sandboxes/{sandbox}/stop` / `start` | `eng+` (`sandboxes:write`) | Stop a `volume`-backed sandbox (preserving its workspace volume and encrypted env/egress_secrets) or cold-start a stopped `volume` sandbox |
| POST | `/orgs/{org}/sandboxes/{sandbox}/pause` / `resume` | `eng+` (`sandboxes:write`) | Memory-level gVisor (`runsc`) checkpoint/restore (`{archive?, fallback?: "stop"}` → `paused`; `{allow_cold_fallback?}` → `{sandbox, restored_mode: "memory"\|"cold_start"}`), gated by worker `Hello.sandbox_checkpoint` |
| POST | `/orgs/{org}/sandboxes/{sandbox}/revert` / `fork` | `eng+` (`sandboxes:write`) | Revert `/home/user` to `{snapshot_id}` or fork a running/stopped sandbox into a new sandbox on the same node (`{name?, storage_mode?, workspace_mode?, lifecycle_mode?, idle_action?, disk_mb?}`) |
| POST | `/orgs/{org}/sandboxes/{sandbox}/tokens` / `tokens/revoke` | `eng+` (`sandboxes:write`) | Issue a short-lived Ed25519 single-sandbox token (`bst_v1.*`, 60–14400s TTL, `{capabilities?, ttl_seconds?, external_user_id?}` → `{token, jti, expires_at, capabilities, epoch, data_url, fallback_url}`, `Cache-Control: no-store`) or revoke by `{jti?, all?}` (bumping `token_epoch` and syncing immediately to the worker node) |
| POST | `/orgs/{org}/sandboxes/{sandbox}/exec` | `eng+` (`sandboxes:write`, or `bst_v1` `exec`, 120/min) | Sync exec `{argv?, cmd?, cwd?, env?, stdin?, stdin_encoding?, timeout_ms?, max_output_bytes?}` → `{stdout, stderr, exit_code, duration_ms, timed_out, truncated}` (`Cache-Control: no-store`) |
| GET | `/orgs/{org}/sandboxes/{sandbox}/exec/ws` | `eng+` (`sandboxes:write`, or `bst_v1` `exec`) | WebSocket (`berth-sandbox.v1`) streaming exec: send `{type:"exec",...}` / `{type:"cancel"}`; receive `{type:"stdout"\|"stderr",data}`, `{type:"exit",...}`, `{type:"error",...}` |
| GET | `/orgs/{org}/sandboxes/{sandbox}/terminal` | `eng+` (`sandboxes:write`, or `bst_v1` `pty`) | WebSocket (`berth-terminal.v1`) interactive PTY shell running as UID `1000:1000` in `/home/user` (`?shell=sh\|bash\|ash&cols=&rows=`); output redacted before leaving agent |
| GET / PUT / DELETE | `/orgs/{org}/sandboxes/{sandbox}/files` | `eng+` (`sandboxes:write`, or `bst_v1` `files:read`/`files:write`, 120/min) | Container-side `1000:1000` file ops confined to `/home/user` and `/tmp` (symlink escape rejected, read-only workspace enforced, read output redacted & audited): `GET ?path=...&list=1&depth=1..4` (list) or `?path=...&encoding=utf8\|base64` (read ≤ 4 MiB, `no-store`); `PUT {path, content, encoding?, mode?}`; `DELETE ?path=...` |
| GET / PUT | `/orgs/{org}/sandboxes/{sandbox}/files/stream` | `eng+` (`sandboxes:write`, or `bst_v1` `files:read`/`files:write`) | Streaming binary file download/upload (`?path=...&mode=...`, Panel fallback ≤ 4 MiB; direct worker `data_url` supports up to 1 GiB and `?archive=tar.gz` directory sync with zero Panel buffering) |
| GET / POST / DELETE | `/orgs/{org}/sandboxes/{sandbox}/processes` (`/{proc}`, `/{proc}/logs`, `/{proc}/input`, `/{proc}/signal`) | `viewer+` / `eng+` (or `bst_v1` `processes`) | Managed background processes (max 16/sandbox, 1 MiB redacted ring buffer, gVisor-safe container signaling `INT\|TERM\|KILL\|HUP`) |
| GET / POST / DELETE | `/orgs/{org}/sandboxes/{sandbox}/code/contexts` (`/{context}`, `/{context}/restart`) & `/code/run` | `viewer+` / `eng+` (or `bst_v1` `interpreter`) | Offline-capable stateful Python Code Interpreter over container-local Unix socket (`/tmp/.berth-kerneld.sock`) returning `stdout`, `stderr`, rich MIME `results[]` (`text`, `html`, `markdown`, `svg`, `png_base64`, `jpeg_base64`, `json`), and structured `error` |
| PATCH | `/orgs/{org}/sandboxes/{sandbox}/timeout` | `eng+` (`sandboxes:write`) | `{idle_timeout_seconds}` — restart the inactivity deadline: it becomes the time of the call plus `idle_timeout_seconds` (60–3600), for ephemeral and persistent sandboxes alike (ephemeral ones stay within their 24 h hard lifetime) |
| POST | `/orgs/{org}/sandboxes/{sandbox}/kill` | `eng+` (`sandboxes:write`) | `{reason?}` — immediately stop and destroy the container |
| POST / DELETE | `/orgs/{org}/sandboxes/{sandbox}/ports` (`/{port}`) | `eng+` (`sandboxes:write`) | Expose (`{container_port, protected?}` → 201 `{port, url, access_token?}`, `no-store`; `SandboxPreviewPort` omits internal `host_port`/`backend_addr`) or unexpose a temporary HTTPS preview port (max 2, non-isolated sandboxes) |
| GET / DELETE | `/orgs/{org}/sandboxes/snapshots` (`/{snapshot}`) | GET `viewer+` (`sandboxes:read`); DELETE `eng+` (`sandboxes:write`) | List or delete encrypted S3 workspace snapshots (up to 2 GiB) |
| POST | `/orgs/{org}/sandboxes/{sandbox}/snapshots` | `eng+` (`sandboxes:write`) | `{name}` — archive `/home/user` as `1000:1000` to org S3 storage → 201 `SandboxSnapshot` |
| GET | `/orgs/{org}/sandboxes/usage` & `/usage/export` | `viewer+` (`sandboxes:read`) | Query immutable sandbox usage ledger (`?granularity=hour\|day&group_by=org\|project\|external_user\|template\|sandbox&from=&to=&project_id=&external_user_id=&template=`) or export raw slices (`?format=ndjson\|csv`, `Cache-Control: no-store`); retained independently of 7-day sandbox row pruning |

Direct worker data plane (P2d): when a base domain is configured and a worker node has active sandboxes, Traefik routes `https://sbx.<base>/v1/n/<node_id>/sandboxes/<sandbox>/{exec,exec/ws,terminal,stats,files,files/stream,files/watch,processes...,code/...}` directly to the node's lazy `sandboxdata` HTTP/WS server with local Ed25519 `bst_v1.*` verification (zero Panel round-trip, zero per-sandbox Traefik reload). `GET /files/watch` streams debounced SSE filesystem events (`?path=/home/user&debounce_ms=100`). At most 2 file transfers per sandbox, 8 per organization and 16 per node run at once; more wait for a slot, up to 32 per organization and 64 per node in all, then 429 `rate_limited`. Other operations do not wait for them. A transfer that spends more than a minute waiting for its client, plus the time the bytes moved so far take at 8 KiB/s, ends: an upload answers 408 `timeout` and writes nothing.

### Workspace volumes

Only an explicit `DELETE`, a `kill` of a sandbox that is not stopped, or the chosen
`idle_action: "kill"` destroys the volume of a persistent sandbox. If the node is offline at that
moment, it deletes the volume when it reconnects. A removal the node refuses is repeated
every 10 minutes. `kill` on a stopped sandbox changes nothing; use
`DELETE`. Deleting a project does not delete its sandboxes: delete them first. When an idle stop or pause fails
or the node is offline, the sandbox keeps its volume, its secrets and its status, and the panel
tries again after 30 s, doubling up to 10 minutes. A container that is still running when its
sandbox is recorded as stopped is removed without its volume once the node reconnects, and so is one the panel has no record of.

### Startup process

`startup` is one process the node keeps running beside the sandbox:

```json
{"startup": {"argv": ["/usr/local/bin/bosun", "daemon"], "cwd": "/home/user", "env": {"KEY": "value"}, "restart": "always"}}
```

- `argv` is an array (a string is refused with 422); nothing is passed to a shell. It is stored and
  returned in plain text, so secrets belong in `env`.
- `cwd` defaults to `/home/user`. `restart` is `never`, `on-failure` or `always` (default).
- `env` follows the rules of the sandbox's `env`: encrypted, redacted from logs, and returned as
  `key` and `last4` only.
- It runs as UID 1000 after create and after every `start`. After an exit it is restarted after
  1 s, doubling up to 60 s; the delay resets once it has run for 60 s. An agent restart adopts the
  running process instead of starting another.
- `stop`, an idle stop and `kill` send TERM to the process and its children and wait up to 20 s
  before the container is removed.
- It appears in `/processes` under the ID `startup`, with its redacted log. Killing it there keeps
  it down until the next `start`; any other exit follows `restart`. After an agent restart, output
  is captured again from the next restart of the process.

`GET` of one sandbox returns `startup: {argv, cwd, env, restart, status}` with `status`:
`{state, exit_code?, restart_count, started_at?, exited_at?, next_restart_at?}`. `state` is
`running`, `backoff`, `exited`, `killed`, `stopped` (the sandbox is not running) or `unknown` (the
node did not answer). Lists omit `status`. Forks do not copy `startup`. A node whose agent is older
than this feature is not chosen for such a sandbox.

### Changing the image

`PATCH` works only on a sandbox with `storage_mode: "volume"` and status `stopped`; anything else is
409. The sandbox ID, its volume and its startup process stay the same, and the next `start` uses the
new image. If that image cannot be pulled, the sandbox stays `stopped` with its volume, and another
`PATCH` can set the old image again. Images are checked as on create, including the node's
architecture. Only an owner may set `registry_credential_id`, or change the image of a sandbox that
has one. An image on another registry drops the saved credential unless a new one is given; `""`
removes it. Audited as `sandbox.update`.

### Bosun machine templates

`bosun-claude-code` and `bosun-codex` run `bosun daemon` as a startup process with `restart:
"always"`. Their defaults are 1000m CPU, 2048 MB memory, a 10240 MB persistent volume and `internet`
network access (bosund cannot use an HTTP proxy, so `allowlist` does not work). Pass `pids_limit:
512`. The default organization quotas fit four running machines (`max_sandbox_memory_mb` 8192) and five
in all (`max_sandbox_storage_gb` 50). The images are published for `linux/amd64` and are placed on amd64 nodes only.

Each time `bosun daemon` starts, the machine looks up the latest releases of Bosun (GitHub) and of
its agent, Codex or Claude Code (`registry.npmjs.org`). A newer one is downloaded, checked against
the checksum its publisher lists and for whether it runs, and then used. Bosun is upgraded before
bosund starts, which delays the start by at most about 20 seconds; the agent is upgraded in the
background, and sessions started after that use it. Upgrades are kept on the volume
(`~/.local/share/berth`) with the version before them, which running sessions may still use. When a
release cannot be downloaded or checked, the newest copy on the volume or in the image stays in use.
A Bosun release that stops 5 times within 10 minutes is replaced by the version before it until there
is a newer one. To upgrade the agent without a restart, run `install-codex` or `install-claude-code`.

Claude Code is not open source and not in its image, so `claude` waits for the very first download.

Both images are rebuilt within a day of a Bosun or Codex release and published once they pass their
checks. A sandbox created from one of these templates stores the digest the template's tag names at
that moment (`ghcr.io/evumi/berth-sandbox-bosun-codex@sha256:...`), so its `image` changes only when
it is changed. To upgrade a stopped machine, `PATCH` it with `{"template": "bosun-codex"}` and start
it; `image` in the response is the new reference. To go back, stop it and `PATCH` it with
`{"image": "<the previous reference>"}`: published images are not deleted. The volume and the sandbox
ID stay, and so do the upgrades on the volume: an older image does not bring back an older Bosun or agent. If ghcr.io does not answer, `PATCH` succeeds and leaves `image` as it was, and a new sandbox
stores the tag.

In `bosun-codex` sandboxes that run under gVisor on Docker, unprivileged programs may create user
namespaces, so that Codex can confine its own commands with bubblewrap. No capability is added, and
the setting is ignored under any other runtime.

Org quotas (`PATCH /orgs/{org}/` and `GET /orgs/{org}/quota`) additionally accept and report
`max_sandboxes` (default `10`), `max_sandbox_cpu_milli` (default `8000`),
`max_sandbox_memory_mb` (default `8192`), `max_paused_sandboxes` (default `20`), and
`max_sandbox_storage_gb` (default `50`). Machine tokens (`bmt_`) may be granted `sandboxes:read`
and `sandboxes:write` (org-wide or pinned to a single project via `/orgs/{org}/projects/{project}/sandboxes...`).


## Cloud compute & GitHub Actions runners

Platform-level multi-cloud VM provisioning (`cloud_providers`, `machine_pools`, `machines`) and
org-scoped cost-first GitHub Actions runners (`runner-profiles`, `runner-jobs`).

| Method | Path | Role / Scope | Body / notes |
|---|---|---|---|
| GET / POST | `/platform/cloud-providers` | platform admin | List configured cloud providers (credentials masked to `credentials_last4` only) or add a provider (`{name, kind ("gcp"\|"vultr"\|"aws"\|"hetzner"\|"oci"), config?, credentials, max_instances?, max_creates_per_hour?, enabled?}`) |
| PATCH / DELETE | `/platform/cloud-providers/{provider}` | platform admin | Update provider limits/config/credentials or delete (409 while active machines exist) |
| POST | `/platform/cloud-providers/{provider}/validate` | platform admin | Validate sealed credentials against the remote cloud API |
| GET | `/platform/cloud-providers/{provider}/regions` & `/instance-types` | platform admin | Query provider region and VM plan catalog (`?region=...`) |
| GET / POST | `/platform/machine-pools` | platform admin | List or create a machine pool (`{name, provider_id, bootstrap_mode ("berth_node"\|"standalone_runner"), roles, region, arch, instance_type, image_ref?, spot?, billing_unit ("second"\|"hour"), cost_tier?, hourly_cost_cents?, min_instances?, max_instances?, idle_ttl_seconds?, max_lifetime_seconds?, boot_timeout_seconds?, reuse_policy ("ephemeral_vm"\|"same_org_hourly"), provider_config_json?, enabled?}`) |
| PATCH / DELETE | `/platform/machine-pools/{pool}` | platform admin | Update pool scaling/billing settings or delete (409 while active machines exist) |
| GET / POST | `/platform/machines` | platform admin | List machines (`?pool_id=&include_deleted=true`) or manually provision one (`{pool_id}`) |
| POST / DELETE | `/platform/machines/{machine}/drain` & `/{machine}` | platform admin | Drain stateless services or terminate VM (also revokes Berth node cert & Headscale ACL for `berth_node` machines) |
| GET / PUT | `/platform/machines/kill-switch` | platform admin | Inspect or toggle global cloud provisioning kill switch (`{paused, reason?, terminate_all?}`) |
| PATCH | `/nodes/{node}` | platform admin | Additionally accepts `runner`, `dedicated_ci` (requires `worker=false` and `ingress=false`), and `cost_tier` (`0..1000`, `0` = free/static preferred) |
| GET / POST | `/orgs/{org}/runner-profiles` | GET `viewer+`; POST `owner` | List or create an org GitHub Actions runner profile (`{name, match_labels, pool_ids?, execution_mode ("auto"\|"sandbox"\|"dedicated_ci"\|"vm"), require_docker?, image?, arch?, cpu_milli?, memory_mb?, timeout_minutes?, allow_public_repos?, allow_fork_prs?, cache_enabled?, enabled?}`) |
| PATCH / DELETE | `/orgs/{org}/runner-profiles/{profile}` | `owner` | Update or delete an org runner profile |
| GET | `/orgs/{org}/runner-jobs` | `viewer+` | List org GitHub Actions runner jobs (`?status=&limit=`), showing `tier_used` (`static_free`, `hourly_reuse`, `elastic_vm`), `execution_mode`, and `billable_seconds` |
| POST | `/orgs/{org}/runner-jobs/{job}/cancel` | `member+` | Cancel a queued/running runner job and release its node/VM lease |
| POST | `/internal/bootstrap/exchange` | internal (`bootstrap_token`) | One-time 3-min HTTPS exchange returning `join_token` (`berth_node`) or `runner_token` + `initial_job` (`standalone_runner`); `Cache-Control: no-store` |
| POST | `/internal/runner/claim` & `/complete` | internal (`Bearer <runner_token>`) | Standalone VM job lifecycle endpoints supporting `same_org_hourly` reuse until the hourly billing boundary |
| GET / POST / PATCH | `/internal/runner/cache/*` | internal (`Bearer <hmac_cache_token>`) | Actions Cache API compatible proxy partitioned by `(org_id, repo_id)` with read-only enforcement for PR/public tokens, atomic `index.json` persistence across restarts, 7-day TTL, and 10 GiB LRU disk-cap cleanup |

All platform cloud-compute routes (`platform:admin` scope) and org runner routes (`org:read`, `org:admin`, `deploy` scopes) are also exposed through bearer tokens and the `berth cloud` / `berth runner` CLI & MCP catalog (`cloud provider-create` and `cloud provider-update` are marked `secretInputs` and remain CLI-only). Consecutive provisioning failures (3x), orphaned cloud VM deletions, and emergency `terminate_all` kill-switch actions emit platform alerts via `notify.Notifier.CloudAlert`.


## Demo mode

Available when `berth-panel` runs with `--demo-mode` (`BERTH_DEMO_MODE=true`; optional
`--demo-ttl` / `BERTH_DEMO_TTL`, default `4h`, range `1h–24h`).

| Method | Path | Role / Scope | Body / notes |
|---|---|---|---|
| GET | `/auth/methods` | public | Includes `demo_mode` (`bool`) and `demo_ttl_seconds` when enabled |
| POST | `/auth/demo-login` | public (`application/json`) | One-click sign-in into the shared `eng` demo account; skips argon2id, IP-rate-limited (`30/min`), sets a `6h` session cookie, returns `{user, demo_org_id, demo_ttl_seconds}` |
| GET | `/me` | authenticated | When demo mode is active, adds `demo_mode`, `demo_user`, `demo_org_id`, `demo_ttl_seconds`; `project_roles` maps `demo_protected` projects to `viewer` for non-admins |
| PATCH | `/orgs/{org}/projects/{project}` | platform admin (for `demo_protected`) | Accepts `demo_protected?: boolean` on projects in the Demo Org (403 for non-admins, 422 outside Demo Org) to pin/unpin a read-only showcase project exempt from TTL cleanup |
| GET | `/platform/demo` | platform admin (`platform:admin`) | Current demo status (`enabled`, `initialized`, `org_id`, `org_slug`, `org_name`, `user_id`, `user_email`, `ttl_seconds`, `protected_projects`, `temporary_projects`, `temporary_services`, `last_sweep`) |
| PUT | `/platform/demo` | platform admin (`platform:admin`) | Update runtime TTL (`{ttl_seconds}` between `3600` and `86400`) |
| POST | `/platform/demo/init` | platform admin (`platform:admin`) | Idempotently initialize the Demo Org and shared demo user after `/setup` |
| POST | `/platform/demo/cleanup` | platform admin (`platform:admin`) | Immediately delete all non-protected projects, services, and sandboxes in Demo Org and trigger node image/cache cleanup; returns `SweepReport` |
| GET / PUT | `/platform/orgs/{org}/demo-sandbox-exemption` | platform admin (`platform:admin`) | `{org_id, exempt}`; PUT `{exempt: bool}` lifts or restores the sandbox limits below for one organization, its members and its machine tokens. Off by default; 422 for the shared Demo Org. Audited as `platform.org_demo_sandbox_exemption.update` and, in the organization, `org.demo_sandbox_exemption.update` |

While demo mode is active, `/auth/register` and `/auth/invitations/accept` return `403`,
non-platform-admin services are capped at `1024 MB` RAM / `1000m` CPU / `1` replica (no autoscale,
custom service/storage domains, public TCP/UDP ports, or external database ports across CRUD,
Compose, templates, and portable import; arbitrary public Docker images are permitted), sandbox
create/fork/timeout are limited to `1h` / `512 MB` / `1000m` / `256 MB` tmpfs disk / `256` PIDs /
ephemeral `kill` / `runsc` (no snapshots, pause, revert, or standard runtime, with `demo_protected`
project isolation and periodic TTL sweep), portable export refuses `include_values` on read-only or
`demo_protected` projects, and the shared demo account is blocked from modifying `/account/*`,
creating orgs (`POST /orgs`), or mutating OAuth grants, org-wide variables, status pages, uptime
monitors, alert silences, runner jobs, GitHub App connections, custom sandbox templates, and sandbox
snapshots.

A sandbox request above these limits is refused with 422 `demo_limit` and the `field` at fault; a
sandbox feature that demo mode turns off answers 403 `demo_limit`. Nothing is reduced silently.
Values the request leaves out are filled in from the limits, and the response carries the ones in
effect (`cpu_milli`, `memory_mb`, `disk_mb`, `storage_mode`, `lifecycle_mode`, ...). An exempt
organization skips these sandbox limits only, and a sandbox it made above them cannot be started or
resumed once the exemption ends: token scopes, project scope, roles and organization
quotas still apply. Organizations carry `demo_sandbox_exempt`.

## Platform feature flags

Berth's own org-level progressive rollouts, internal platform-admin previews, and per-organization
feature slugs (`internal/panel/flags`, `docs/ARCHITECTURE.md` §18.1).

- `GET /me` includes `feature_flags: string[]` on each item of `orgs[]` listing the org's currently
  effective enabled platform flag keys (explicit org overrides + percentage rollout hits + internal
  admin previews when the signed-in user is a platform admin and the flag sets `allow_internal: true`).

| Method | Path | Role / Scope | Body / notes |
|---|---|---|---|
| GET | `/orgs/{org}/feature-flags` | viewer (`org:read`, org-wide only) | Effective platform flags for `{org}`: `{org_id, feature_flags: string[], flags}`. Non-platform-admin callers receive only enabled flags with `{key, enabled, variant, value?}` (`reason` and `rule_id` omitted); platform admins receive full `FlagEvalResult` entries |
| GET | `/platform/feature-flags` | platform admin (`platform:admin`) | Summary list of built-in catalog and custom platform flags `{items}` (each with `key`, `name`, `description`, `status`, `percentage`, `variants`, `allow_internal`, `internal_access`, `holdout_required`, `is_catalog`, `org_count`) |
| POST | `/platform/feature-flags` | platform admin (`platform:admin`) | Create a custom platform flag (`{key, name?, description?, status?, percentage?, variants?, payloads?, allow_internal?, internal_access?, holdout_required?, rules?}`). Audited `platform.feature_flag.create` |
| GET | `/platform/feature-flags/{key}` | platform admin (`platform:admin`) | `{flag, orgs}` including explicitly assigned organizations |
| PUT | `/platform/feature-flags/{key}` | platform admin (`platform:admin`) | Update rollout status/percentage/variants/rules/guardrails or `rotate_salt: true`. Audited `platform.feature_flag.update` |
| DELETE | `/platform/feature-flags/{key}` | platform admin (`platform:admin`) | Delete a custom platform flag and its org assignments (built-in catalog flags return 422). Audited `platform.feature_flag.delete` |
| PUT | `/platform/feature-flags/{key}/internal-access` | platform admin (`platform:admin`) | `{enabled: bool}` to toggle internal platform-admin preview (422 for `allow_internal: false` org-only flags or `holdout_required` flags). Audited `platform.feature_flag.internal_access` |
| GET | `/platform/feature-flags/{key}/orgs` | platform admin (`platform:admin`) | Paginated (`?limit=&offset=`) explicitly assigned organizations for `{key}` |
| POST | `/platform/feature-flags/{key}/evaluate` | platform admin (`platform:admin`) | `{org_id, internal?, attributes?}` → single `FlagEvalResult` preview |
| GET | `/platform/orgs/{org}/feature-flags` | platform admin (`platform:admin`) | `{org_id, org_slug, org_name, explicit_flags, feature_flags, effective_flags}` |
| PUT | `/platform/orgs/{org}/feature-flags` | platform admin (`platform:admin`) | `{flags?: [{key, variant?}], feature_flags?: string[]}` replaces explicit assignments for `{org}` (accepts arbitrary custom slugs alongside defined flags; up to 100 per org). Audited `platform.org.feature_flags.update` |
