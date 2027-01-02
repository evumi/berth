# Berth architecture

This is the contract between packages. If the code and this file disagree, fix one of them in
the same change.

## 1. Processes

```
                ┌──────────────── control node ────────────────┐
 browser ─HTTPS─▶ Traefik (host network) ──▶ berth-panel :7000 (API + SPA + SQLite)
                │                       └──▶ headscale :8085  (mesh control, P1)
                └──────────────────────┬────────────────────────┘
                                       │ gRPC over mTLS, agent dials panel :7001
          ┌────────────────────────────┼──────────────────────────────┐
     node A (ingress+worker)       node B (worker)               node C (worker)
     berth-agent, Traefik,         berth-agent, buildkitd,       ...
     buildkitd, user containers    user containers
          └───────── mesh 100.64.0.0/10 (tailscaled → headscale, P1) ─────────┘
```

- **berth-panel** (`cmd/berth-panel`): REST API under `/api/v1`, serves the SPA, owns SQLite,
  schedules and orchestrates deployments, renders Traefik routes, issues certificates, runs the
  agent gRPC server. One process.
- **Optional handoff proxy** (`berth-panel handoff-proxy`, `internal/panel/handoff`): a separate
  operator-managed process that queues new panel HTTP requests while the single writer moves.
  It binds loopback, has a private Unix control socket, and never retries an attempted request.
  It does not perform migration, provide HA, or keep Headscale/agent connections alive. See
  [HANDOFF.md](HANDOFF.md) for the readiness, drain, routing and timeout requirements.
- **berth-agent** (`cmd/berth-agent`): one per node. Dials the panel, runs commands against the
  local container engine (`internal/agent/engine`: Docker by default, or opt-in rootful Podman
  6.0+ on worker and ingress nodes via `--container-engine podman` talking to Podman's
  Docker-compatible API on `/run/podman/podman.sock`, [DEPLOYMENT.md](DEPLOYMENT.md) §7.5) and
  `buildkitd`, health-checks containers, writes Traefik dynamic config files (ingress nodes),
  streams logs and metrics. Recoverable Cron commands also retain non-secret execution receipts
  in the agent data directory (§21), alongside container state. The control node still requires
  Docker for the panel registry and Headscale; Podman nodes require rootful `podman.socket`,
  cgroup v2, `iptables`, `nft` + `nft_fib_inet`, and `podman-restart.service` (Podman 5 and
  rootless Podman are refused, and rootless is never a substitute for gVisor `runsc`). What
  differs between the engines lives in `internal/agent/engine`: forwarded firewall chains hook
  `mangle`/`FORWARD` instead of `filter`/`DOCKER-USER`, registry CAs live in
  `/etc/containers/certs.d`, logs use `k8s-file`, gVisor registers via
  `/etc/containers/containers.conf.d/50-berth-runtime-runsc.conf` (plus
  `berth-podman-runsc.service` on Podman 6.2), `buildkitd` adds `SecurityOpt: ["unmask=ALL"]`
  (and `container_engine_t` under enforcing SELinux), bridge DNS uses `aardvark-dns` forwarding
  to the agent dataplane DNS on `berth-vip`, and the agent forwarder runs on Podman nodes as on
  Docker (falling back to HAProxy env proxies when unavailable). See
  [CONTAINER-ENGINE-PLAN.md](CONTAINER-ENGINE-PLAN.md) for what is built and what is left, and
  [CONTAINER-RUNTIME-EVALUATION.md](CONTAINER-RUNTIME-EVALUATION.md) for the evaluation behind
  it (#109).
- **berth-agent dataplane** (`berth-agent dataplane`, `internal/agent/dataplane`): one per node
  next to the agent, root, in the host network namespace. It holds the agent forwarder's data
  plane (§11 "Dataplane process"): the virtual-IP listeners and their forwarded sessions, the
  DNS on bridge gateways and the TLS listeners of database external ports. The agent configures
  it over `<agent data dir>/dataplane.sock` and keeps it running; restarting, upgrading or
  crashing the agent does not touch it. Under systemd it is its own unit,
  `berth-dataplane.service`; without systemd the agent starts it as a detached process.
- **Traefik v3** per ingress node, `network_mode: host`, file provider watching
  `<agent data dir>/traefik/dynamic/`. The agent writes files atomically (temp file + rename).
  The image is pinned by multi-arch digest in `core.TraefikImage`; on startup an upgraded agent
  reconciles any running Berth-owned `berth-traefik` still on an earlier digest in
  `core.PreviousTraefikImages` by pulling the new image first, swapping under the ingress lock,
  and rolling back to the previous image if the new container does not come up and stay up
  (unmanaged containers are left alone). A failed pull is retried with backoff; meanwhile the old
  container still takes trusted-proxy and tracing changes. For up to 20 s after agent start a route
  confirmation waits for the swap, so a fleet update moves to the next ingress node only after
  this one's new Traefik confirmed its routes (a slower pull no longer holds it). Closing an
  unfinished promotion never pulls: it reuses the container's image.
  The restart policy (`unless-stopped`) does not bring Traefik back after a Docker daemon that was
  killed: the next daemon stops the containers it finds still running and records that as a manual
  stop. So the agent starts its own Traefik when it starts and each time it can reach the engine
  again (`internal/agent/ingressrecover.go`), retrying while the start fails. It leaves alone a
  Traefik an operator stopped (§3 "Engine restarts and stops by hand"; recorded in
  `<agent data dir>/ingress-stopped.json`), one whose restart policy an operator changed, a
  promotion probe, another node's, and one Berth did not make. A change of Traefik's arguments
  replaces the container; the replacement of a stopped one stays stopped.
- **headscale** (P1, optional): its own process on the control node (pinned binary + systemd;
  tests use the pinned `headscale/headscale` image), `policy.mode: database`, embedded DERP
  (TLS on the Headscale port, reached through Traefik's SNI passthrough on 443, see
  "Multi-ingress routing" in §10; STUN on UDP
  3478 on the control node for endpoint discovery; UDP 41641 on every node for direct encrypted peer traffic). The panel talks to it **only** through
  the REST API (`/api/v1`, API key from `BERTH_HEADSCALE_API_KEY` or, once Berth keeps it,
  sealed in the panel's database); see §10. Berth can also operate the container ("Managed
  Headscale" in §10).
- **Password hashing** uses OWASP's low-memory equivalent Argon2id tier (`m=7 MiB, t=5, p=1`)
  and runs concurrently without any application-layer lock or queue, so multiple users logging in
  at the same time each start password verification immediately while keeping transient heap ~9×
  smaller than 64 MiB per check and avoiding per-hash goroutine fan-out. Existing hashes
  (including legacy `m=64 MiB, t=3, p=2` accounts) verify unchanged via their embedded PHC
  parameters and transparently rehash to the current `DefaultParams` on successful login
  (`NeedsRehash`). Once all in-flight hashes drain (`activeHashes == 0`), a single debounced
  `debug.FreeOSMemory` returns the transient work areas to the OS without stalling concurrent
  logins with back-to-back STW GCs. Public demo logins (`POST /api/v1/auth/demo-login`) skip
  password hashing completely and rate-limit per client IP. `--pprof 127.0.0.1:<port>` (panel and
  agent, off by default, loopback only) serves Go profiles for memory investigations.
- **tailscaled** (P1) on every node, installed by the operator; the agent drives it with the
  `tailscale` CLI (argv only). Containers are never registered as tailnet nodes.
- **registry** (P1, optional): a pinned `registry:2` container on the control node run by the
  panel through the Docker API, published only on the control node's mesh IP (or a LAN IP),
  htpasswd + TLS from the panel CA; see §10.
- **berth-builder** (`cmd/berth-builder`, `internal/buildwire`, `internal/agent/buildclient`):
  on-demand build helper installed alongside `berth-agent` (`/usr/local/bin/berth-builder`,
  overridable via `--builder-bin` / `BERTH_BUILDER_BIN`). Keeps the BuildKit client, Railpack
  planner, `go-git`, `containerd`, and transitive OTel SDK dependencies out of the always-resident
  `berth-agent` binary. `berth-agent` spawns it lazily on the first build, cache prune, or live
  cache query, passing an inherited `0600` Unix listener (`--listen-fd 3`) for NDJSON streaming
  RPCs and a private callback Unix socket (`--callback-sock`) for container network hooks,
  live `DialDeny` checks, and static-site bundle uploads (panel mTLS credentials never enter
  `berth-builder`). `berth-builder` sets `GOMEMLIMIT=256MiB` by default, inherits `Pdeathsig`
  on Linux, and exits cleanly once no RPCs are active, its idle grace has elapsed, and zero
  `buildkitd` containers remain running (0 B RAM when idle). Temp build directory sweeps
  (`buildwire.PruneTempDirs`), idle `CacheUsage` checks when no `buildkitd` container is running,
  and orphan `buildkitd` reaping run inside `berth-agent` without spawning `berth-builder`.
- **buildkitd** per node, run by `berth-builder` as a container on demand, one per org
  (`berth-buildkit-<orgid>`), so build caches never cross orgs, plus a separate one per org for
  preview environments (`berth-buildkit-<orgid>.preview`, label `berth.buildkit.pool=preview`,
  its own state volume and `bth-` network; `Build.preview`), so a pull request's build steps can
  neither poison nor read the layer cache or the Railpack/Dockerfile cache mounts production
  builds use. Railpack cache ids are `<org>-<project>` in production and
  `<org>-<project>-<env>` in a preview. Railpack's secrets hash (readable by build steps) is
  HMAC-SHA256 under a per-org key derived from the node's random `<data dir>/build-hash.key`.
  It runs the build step again in every deployment, because it covers `BERTH_DEPLOYMENT_ID` and
  the commit SHA; what invalidates an install step leaves those two out (`reuseInstallSteps`, and
  `BERTH_INSTALL_HASH` next to `BERTH_SECRETS_HASH` in the Dockerfiles Berth generates), so
  dependencies are installed again only when a manifest or a build variable changes.
  Agents explicitly advertise `Hello.preview_build_isolation`; preview scheduling requires it
  on the current connection (including volume-pinned builds), and command dispatch rechecks
  it on every retry. Older agents still build production; previews require upgrading an
  eligible builder. No database capability state or version-string inference is used.
  Rootless when the host allows unprivileged user namespaces, else the standard image with
  `CAP_SYS_ADMIN` and `CAP_NET_ADMIN` (+ unconfined seccomp/AppArmor, private cgroup ns), never `--privileged`, no
  host mounts, no published ports, its own bridge network and state volume per org. The agent
  reaches it through the Docker exec API (`buildctl dial-stdio`). Images pinned by digest.
  `NET_ADMIN` is needed by nested runc's cgroup-device BPF query on kernels such as Linux 6.8,
  even with `SYS_ADMIN`. It applies only to the standard build daemon in its own network
  namespace; rootless daemons and application containers do not gain this capability.
  Runtime-spec changes replace idle daemons while retaining their cache volumes; active
  builds finish before the replacement is applied on a later acquisition.
  Railpack plans are generated in-process; its `mise` helper at `/tmp/railpack/mise` is
  installed from a pinned, checksum-verified release.

The SPA shares one lazy Highlights engine and one CSS-variable theme for code inputs,
read-only snippets, diffs and language-service signatures. Its WebAssembly is served from the
panel's own assets; no CDN or separate highlighter process is used. Rendering uses escaped text
tokens and falls back to plain text when a language is unsupported or the engine fails to load.
Syntax colouring does not replace each editor's parsing, validation or secret-masking rules.
Terminals retain their terminal emulator; live log streams retain their log renderer.

Code formatting runs locally in a browser Worker using optional Prettier modules. Production
builds embed only the fixed-version integrity manifest, not Prettier or its parser code. The
panel serves `/assets/vendor/prettier-<version>/…` from an exact file allowlist, downloading
missing files from the pinned jsDelivr package and checking their byte length and SHA-256
before serving them. Redirects are disabled; downloads have bounded concurrency and timeouts,
a failure cooldown, and a memory cache bounded by the allowlist. Restarting the panel clears
this cache. Browser imports remain same-origin under the existing CSP; tenant source is never
uploaded for formatting. An unavailable formatter, unsupported file or parse error leaves the
original source editable. Development uses the installed package instead of remote downloads.

Editors keep saved raw source, the initially formatted baseline, and the current draft separate.
Opening or formatting the initial display does not mark a file dirty or save it. Initial formatting
has a one-second total budget: completed files keep their formatted display and the rest remain
editable as saved, with no late formatting applied. Explicit saves preserve the original bytes of
untouched files; each file's raw/display provenance moves with renames and participates in editor
undo/redo. Restoring a historical version preserves that version's raw source even when it matches
the current formatted display, and undoing the restore recovers the earlier provenance.
Asynchronous formatting cannot replace newer edits.
Language-service declarations load as a separate hashed asset only when needed. Web builds retain
ordinary assets for development/preview and generate a packed asset directory; the panel embeds
that directory alone and negotiates gzip. For embedded assets it caches representation sizes and
ETags, so subsequent HEAD and matching conditional requests do not decompress or hash bodies
again. Identity bodies are decompressed only for responses that need them and are not retained
in the handler cache. Directory-backed previews read a fresh response snapshot instead, keeping
metadata and body consistent when files are replaced.

## 2. Tenancy model

```
User ──< Membership (role: owner|member|viewer) >── Org ──< Project ──< Environment
                                                              │            (production | preview)
                                                              └──< Service ──< Deployment ──< Instance
                                                                     └──< Domain
Variables belong to (project, environment) and optionally a single service.
```

- An Org is the isolation boundary. Every tenant row carries `org_id`.
- New organization slugs are permanent, globally unique namespaces: generated as six
  lowercase base32 characters, or supplied as 5–8 lowercase ASCII letters/digits.
  Administrative and platform names (including `admin`, `super`, `system` and `support`)
  are reserved. Display-name changes never change the slug. New services use
  `svc_<org-slug>_<6 random base32 characters>`, with database uniqueness enforcement.
  Existing service IDs remain valid and unchanged. Legacy organizations whose slugs do
  not meet the new rules retain the old 20-character service-ID suffix format.
- A Project has exactly one `production` environment, created with the project, and zero or more
  `preview` environments (P1), one per (connection, base repository id, PR number) — the
  connection is empty for GitHub, whose repository ids are global, and a GitLab or Gitea
  connection's id otherwise, since their ids are unique only per instance: a project with
  services from two repositories has a PR #5 of each. Unique index
  `environments(project_id, pr_connection_id, pr_repo_id, pr_number)`; names `pr-<n>`, or `pr-<n>-<repo>` in
  multi-repository projects (`previews.EnvName`).
- A Service is one deployable unit: a git repo (Dockerfile or Railpack), an image, a database
  (P2), or one service of a compose file (P2). Its config is per project; per-environment
  differences are variables and domains only.
- Docker network per (project, environment): `berth-<envid>`. Services of the same environment
  reach each other by `svc-<org-slug>-<service-code>.pro.env-<dns-code>.berth.internal` in production and
  `svc-<org-slug>-<service-code>.env-<dns-code>.berth.internal` in previews, across nodes through the environment's east-west proxy (§11). Environment DNS
  codes are immutable, globally unique six-character random base32 strings. Migration 0044
  backfills existing environments transactionally; reopening also repairs empty codes left by
  an older panel during a temporary downgrade. Allocation retries collisions under a unique
  index. Environment IDs, networks, volumes, credentials and resource scopes do not change.
  Migration 0046 allocates immutable service DNS labels from each owning organization's slug
  and six random base32 characters, including legacy long-ID services. Existing short IDs
  retain their spelling. Invalid legacy organization slugs get a generated DNS namespace.
  A unique index with retries prevents collisions; existing short IDs are reserved first.
  Service IDs and all dependent references remain unchanged. Service slugs and both prior
  `<service-id>.pro.env-<dns-code>` / `<service-id>.<environment-id>` names remain aliases
  under `berth.internal`. Reopening repairs blank labels left by an older panel.
  Docker DNS resolves the registered aliases directly; it does not query the panel database.
  The stable hostname survives renames, restarts and deployments;
  deleting and recreating the service creates a new identity. It grants no access across
  projects or environments. Nothing else is attached to the network.
- **Name resolution.** `<slug>.agent.berth.internal` is the one name to hand to a program with
  its own resolver (nginx, HAProxy, Envoy, some Go and Java clients: they ignore the search
  list). It is answered by the agent's DNS only, never by an engine network alias: the engine
  answers its aliases ahead of the agent, with its local container whatever its state (a
  starting or draining copy included) and a long TTL (600 s on Docker). Every container's search
  domain is `agent.berth.internal` with `ndots:15`, so the bare slug is asked as
  `<slug>.agent.berth.internal` first. What each name gives (on a node whose agent runs the
  forwarder, the default; see "Agent forwarder" for the others):
  - *Bare slug, a resolver that does not use the search list.* Asked of the engine directly: the
    node's own containers of the service (the engine alias, any state, TTL 600 s on Docker),
    else the agent's virtual IP. This has not changed.
  - *`<slug>.agent.berth.internal`, and the bare slug through the search list.* The agent's
    virtual IP of the service in that environment (TTL 5 s), which forwards to the **routed**
    copies only (healthy, weight above 0, an address). `eastwest.Compute` gives the node a
    proxy entry (`EnvProxy.services`) while no routed copy runs on it, whose backends are the
    routed copies on other nodes, and a local entry (`EnvProxy.local_services`) while one does,
    whose backends are the routed copies on this node. The agent registers a local entry under
    the search-domain name only (`Service.Local`; the vipdns table key is the full name, so the
    bare name is not answered from it) and the forwarder dials the local container directly.
    The virtual IP of an alias is the same whether its entry is proxy or local, so a peer
    moving between nodes keeps the address.
  - *During a redeploy.* A starting copy is in no entry (not routed). When the old copy drains
    (weight 0) it leaves both kinds of entry at the next sync, and the name then follows the
    routed copies that remain, on this node or another. A resolver that asks the engine
    directly for the bare slug keeps getting the node's own container, whatever its state, until
    the container stops, as before.
  - *Programs without the search list on a node that runs no copy* reach the virtual IP too, as
    before.
  A node whose agent predates `local_services` ignores the field: the search-domain name then
  reaches the agent, finds no entry for a service with a copy on the node, and the resolver
  falls back to the bare name (engine alias). A node without the forwarder (`--forwarder off`,
  non-root agent, no :53) has no agent DNS and no search list: its HAProxy proxy container of a
  remote service carries `<slug>.agent.berth.internal` as a network alias next to the slug, so
  the name resolves for a remote peer there, and for a sibling on the node itself the engine
  knows only the bare slug and the `svc-….berth.internal` aliases (the search-domain name does
  not resolve for a local sibling on such a node; use the bare slug). `BERTH_SERVICE_HOST` is
  valid everywhere but is injected into the service's own container only; the variable
  reference language has no reference to a sibling's variables (only `${{ org.NAME }}`), so the
  hand-written search-domain name is how a compose file or template addresses a sibling.
  - *Isolation.* The agent's DNS answers a bridge only that environment's names (`vipdns`
    per-network tables built by `eastwest.Compute` per (org, environment, project), local
    entries included), and a proxy's aliases live on the environment's own network
    (`berth-<envid>`), so another project, environment or organization never resolves the name.
  - A clustered (replicated) database follows the same rule: its slug is carried by its proxy
    (or members), whose routed copies are the entry; a replicated Redis/Valkey keeps its
    forwarder routes that track the primary.
  - A copy published on a loopback address (a container created before the node joined the
    mesh) is not listed: for such a service the search-domain name stays on the proxy entry
    (if any) and the bare name works through the engine.
- `BERTH_SERVICE_ID`, `BERTH_ENVIRONMENT_ID`, and `BERTH_SERVICE_HOST` are runtime identity
  variables set by the orchestrator. One proxied service exposes its slug, short DNS name and
  legacy DNS name on the same proxy and port, rather than needing a proxy each. Local DNS keeps the existing Docker
  endpoint behavior; adding a name does not implement health-gated or weighted local routing.
  Panel-first rolling updates retain legacy displayed and injected endpoints until every
  enrolled agent advertises short-DNS support in Hello and every active instance of the
  target service records the current DNS code and service DNS label. Existing instance rows default to an empty
  marker; the orchestrator records the code only when creating a new container. An upgraded
  agent alone does not make an old local container's aliases ready. Offline older agents
  conservatively gate short endpoints too; no version-string guessing is used.
  EnvProxy carries the immutable DNS code and environment kind separately from its network ID;
  ProxiedService carries the immutable service DNS label separately from the service ID.
  Agents validate them and derive all compatibility hostnames. A separate short-service-DNS
  Hello capability gates promotion; older agents keep the environment-short endpoint. The panel loads the environment through its
  org-scoped store and checks that the service and environment belong to the same project.
  Existing containers acquire the added local DNS alias on their next deployment. Existing saved
  URL variables are not bulk-rewritten by this change. Explicit relinking selects the short
  endpoint only after this readiness check; a panel upgrade alone does not mutate running
  containers' Docker endpoint aliases. Application networks stay isolated by deployment
  environment and project. The separate, authorized shared-preview D2/KV gateways are unchanged.
- Docker volume per (org, service, environment, volume label):
  `berth-<orgid>-<serviceid>-<envid>-<name>`, built from server-side ids only, so no two
  environments or orgs ever share a volume, and two services only through an explicit share of
  the same project environment, still named for the owner ("Shared volumes", §3).

### Project capability scopes

Deployment environments retain independent containers, variables, networks and ordinary volumes.
Project capabilities have exactly two scopes: production and shared preview. Every PR, manual,
Compose and Docker preview resolves to the project’s canonical `env_resources_<projectID>` row
(`capability_scope=true`). It is hidden from deployment environment lists, excluded from preview
quotas and idle reclamation, and cannot accept ordinary application deployments. Production
identities remain unchanged. All tenant lookups still use the org-scoped store.

KV ACL prefixes, queue definitions/data, alarm targets/data, signing/encryption identities,
object buckets/bindings, D2 and Cron definitions resolve through `capabilityscope.Resolve`.
Shared data survives application deletion, PR closure and preview runtime expiry. There is no
scheduled reset. Owners can explicitly reset preview KV, queues, alarms, storage or D2 through
the dedicated API, after confirming the project name and preview scope. Stop writers first:
cleanup does not quiesce running applications. KV preserves queue/alarm internals; queue/alarm
resets preserve definitions and bindings; storage empties source buckets but retains replica
copies, buckets and policies; D2 drops user schema/data in a transaction and requires migrations
again. Resets preserve credentials. Failures may leave partial cleanup for multi-key/bucket
operations; clients do not automatically retry. Ordinary resource quotas and key/message TTLs
still apply. See `docs/CAPABILITY-SCOPES.md` for rollout and retained legacy data.

## 3. Deploy flow (zero downtime, all source types)

The orchestrator (`internal/panel/deploy`) drives a deployment through these states:

`queued → building → starting → healthy → switching → live`
with failure exits `failed` (old version untouched, except a partial rolling update or a
recreate past the stop, below) and `rolled_back`, and `superseded` for the
previous live deployment once the new one is live.

1. **queued**: API creates a Deployment row (status `queued`) and enqueues it. One active
   deployment per (service, environment); a newer one cancels an older queued one.
   **Preview pinning (rule 7)**: every deployment of a preview environment is queued with what
   it runs (`previews.PinDeployment`, used by webhooks, approve, wake and the API): services of
   the pull request's repository get the environment's approved `head_sha` read at queue time;
   services of other repositories get their branch head (GitHub App) or the image of their last
   live deployment, else build their configured branch (never pull request code). When a fork
   push moves a preview to `pending_approval`, its queued, building and starting deployments are
   cancelled. The orchestrator re-reads the environment when a run starts, after the image is
   resolved and before every batch of instances, and fails the deployment if it is
   `pending_approval` or `deleted`; it never takes a build ref from the environment's head (a
   preview deployment of the pull request's repository without a commit builds the commit live
   in that environment, or fails).
2. **building** (git sources): the scheduler picks a build node; the panel sends `Build` to its
   agent with the clone URL + short-lived token (GitHub App services: GitHub's `clone_url` for
   the service's repository id, https on the configured GitHub host, never the stored
   `repo_url`; `deploy.GitCloneSource`), build settings, and build-time secrets. The
   panel also supplies an explicit allowlist of public deployment metadata in `Build.build_env`;
   runtime capability credentials remain excluded. The agent replaces `BERTH_GIT_COMMIT_SHA`
   with the actual checkout SHA before planning/building. Dockerfile metadata uses build args;
   Railpack and generated Worker app builds mount it through the BuildKit session. Generated
   Worker app builds disable cache when build variables are present, including public metadata.
   Actions dispatches carry the same allowlisted metadata as `config.build_env`; the reusable
   workflow validates names, supplies Dockerfile args or Railpack session mounts, and includes
   public metadata in the Railpack cache hash. No tenant secrets travel in this JSON.
   Runtime containers, predeploy and Cron commands receive deployment metadata as well.
   The platform overrides reserved metadata names but does not set NODE_ENV or Vercel variables.
   Only public services with domains receive URLs. `BERTH_PROJECT_PRODUCTION_URL` resolves
   the same service in the project's production environment through the org-scoped store,
   including during preview builds and runs; it never falls back to a preview or another service. See [DEPLOYMENT-VARIABLES.md](DEPLOYMENT-VARIABLES.md)
   for the variable contract, immutable image versus runtime semantics and upgrade order.
   The agent clones with go-git, builds with BuildKit (Dockerfile frontend, or the Railpack frontend
   when there is no Dockerfile), and loads the image into the local Docker image store (P0) or
   pushes it to the panel registry (P1). Image tag: `berth/<serviceid>:<deploymentid>` locally,
   `<registry host:port>/<orgid>/<serviceid>:<deploymentid>` with the registry (instances of a
   pushed image may run on any worker; local images stay on the build node).
   The registry address is the control node's mesh IP; until the first mesh sync (Headscale
   down at panel start) it is the panel host's own tailnet address. While there is still no
   address the build is local and only a worker may build it.
   Redeploying a live local image and rolling back both restrict placement to the source
   deployment's recorded nodes. A missing node record requires a rebuild from source.
   Clone/fetch sideband progress is streamed through the secret redactor, with carriage-return
   progress converted to lines and percentage updates limited to approximately one per second.
   Clone, mise preparation, Railpack planning, BuildKit preparation and build/export each emit
   their stage and elapsed time. After 15 seconds without output, the stage emits a waiting
   heartbeat (not an estimated completion percentage). Failures name the stage and elapsed
   time; stage heartbeats stop on cancellation/completion. mise downloads report bytes and
   cached binaries are checksum-verified before use.
   For nodes with slow GitHub Release access, the agent's optional
   `BERTH_GITHUB_RELEASE_MIRROR` sets an HTTPS URL prefix for the pinned public mise archive
   (for example, `https://<mirror>/https://github.com/jdx/mise/releases/download/...`). It is
   read from the agent process, never tenant build variables. Empty means the official URL.
   Private clones, GitHub App tokens and panel update credentials are not sent to the mirror.
   The archive and extracted binary still require their pinned SHA256 values. Redirects must
   remain HTTPS without userinfo; errors omit signed download URLs. A mirror failure is
   reported instead of silently retrying a different source. This setting is a download URL
   prefix, not `HTTPS_PROXY` (which expects an HTTP/SOCKS forward-proxy endpoint).

   Configure each node through a systemd drop-in (choose a trusted, available mirror URL):

   ```ini
   # /etc/systemd/system/berth-agent.service.d/github-release-mirror.conf
   [Service]
   Environment="BERTH_GITHUB_RELEASE_MIRROR=https://<mirror>"
   ```

   Run `systemctl daemon-reload` and restart `berth-agent` after active deployments finish.
   Existing application containers stay running. Removing the drop-in and restarting the
   agent restores the official source; Docker registry mirrors are configured independently.
   Image sources skip this step and `PullImage` instead. An owner may bind an org-scoped
   registry credential through `source.registry_credential_id`; the panel checks its host
   against the resolved image on every deployment and sends it only over the agent stream.
   External registry credentials omit the agent auth `server` field: Docker resolves the host
   from the image and retains system roots instead of installing the panel CA for that host.
   A pull the registry refuses (401/403, `denied`, `unauthorized`, `manifest unknown`) fails the
   deployment with a message naming the registry host and whether a credential was used
   (`deploy/pullerror.go`; for `ghcr.io` it asks for a classic PAT with `read:packages`); the
   engine's text stays as detail and no credential is included. The wizard's early warning is
   `POST /orgs/{org}/registry/check` (`internal/panel/registrycheck`): an anonymous token-flow
   probe through the SSRF-guarded `outbound` client, plus whether the org has a credential for the host.
3. **starting**: before placing anything, a service that is not a worker or a database waits
   for the managed databases linked to it that have no routable instance and whose newest
   deployment is queued or in progress (`waitLinkedDatabases`): the database's stable hostname
   does not resolve until it has one, and an app that started earlier exits and burns the
   engine's quick restarts. The wait is bounded by `RunTimeout`, honours cancellation, parks
   the deployment slot only while it actually waits, and writes one timeline note when it
   starts and one when it ends. A database with no deployment, or whose newest one failed or was
   cancelled, is not waited for. The scheduler then places `replicas` instances. For each, the panel sends
   `RunContainer` with the image, env (decrypted variables + system variables), the env
   network, resource limits, runtime (`runsc` if the node advertises it), labels, and the
   container port. The agent publishes the container port on the node's backend address
   (`127.0.0.1` on a single node, the mesh IP in P1) at an agent-chosen free host port and
   returns it. The port is bound explicitly (never left for Docker to pick), so when Docker
   restarts a crashed container (restart policy `on-failure`, 5 retries) it comes back on the
   same address: the stored `backend_addr`, the running health check and the routes stay
   right. Containers an older agent created with a Docker-picked port can move on such a
   restart; the agent reports the address with every `start` event (`ContainerEvent`) and in
   Hello, and the panel stores it and pushes routes, but only for that instance's own container
   on its own node. A database with external access (§14) also gets `external_ports`: the same
   container port published on every host address at its reserved host port.

   **Container recovery** (`internal/panel/deploy/recovery.go`). Docker does not restart a
   container whose restart manager was cancelled (`docker kill -s <signal>`), that used up its
   retries, or that exited while its node was away, and the policy field still reads
   `on-failure` in each case. When a healthy instance of the live deployment dies (`die`/`oom`)
   and no `start` follows within 30 s, or a Hello reports its container `exited`, the panel
   re-reads the instance, deployment, service and environment and sends `RecoverContainer`
   only if all of these hold: the instance is still healthy on that node with that container,
   its deployment is the live one with nothing newer queued or running, the service is not
   being deleted and is not a database cluster with several members, the environment is active, and (for services
   with volumes) no other instance holds the volumes, except explicitly allowed
   same-deployment `volume_overlap` replicas. The agent inspects the container and
   starts it under the instance lock, and only when it exited and Docker is neither running
   nor restarting it. The fresh start re-arms Docker's restart manager. The panel makes at
   most 3 attempts per instance in 30 minutes, each waiting 4 times longer but at most a
   quarter of the window (30 s, 2 min, 7.5 min; a longer wait would let the earlier attempts
   age out of the window, so a crash loop never ran out), then writes one timeline note, sets
   the instance's health reason and stops until a new deployment. A service container that
   exits with code 0 after running at least a minute is restarted after 3 s without counting
   against these attempts (Compose's restart: unless-stopped). An explicit `docker stop` of a serving
   instance is honoured and noted, not undone (see below for the exception). Agents without `Hello.container_recovery`
   are never sent the command.
   **Engine restarts and stops by hand** (`internal/agent/stops`, `internal/panel/deploy/enginestop.go`).
   Docker stops every container when it stops, and those it finds running after it was killed;
   `on-failure` brings none back, and the agent stays connected to the panel, so no Hello follows.
   Once the engine serves again, the agent reports each container it finds exited as a `die` with
   `ContainerEvent.missed`. The panel starts it at once, under all the conditions above. This does
   not count as a crash or against the 3 attempts, up to 3 times in 30 minutes; after that it
   does, so a container that takes its engine down cannot do so for ever. A report that meets a
   deployment of the service is tried again until that ends: if it fails, the old instance is
   still the one to serve. Redis and libSQL clusters get one redeploy for the node's whole
   report, as after a Hello.
   The events of `docker stop` and of a Docker shutdown are the same. The agent tells them apart
   by the order of the shutdown (the same in Docker 24 to 29): dockerd first closes its API, waits
   for running requests, and only then stops the containers, while open event streams last to the
   end. So the agent holds an exit back until the engine either accepts a new connection (it was
   not shutting down: the exit and the stop are passed on) or its event stream ends (it was: they
   are dropped, and the containers are reported as `missed` later). No timeout decides. The next
   daemon can answer while an agent that was busy still has the old stream to read, so after an
   answer the stream must also be quiet for 50 ms, waiting 1 s at most. Podman needs none of
   this: it has no daemon that takes containers down, and records a user's stop on the container
   (`StoppedByUser`), which the agent reads.
   A stop by hand is kept in `<agent data dir>/stopped-containers.json` with the container's ID
   until the container starts or is gone. Hello carries it (`RunningContainer.stopped_outside`), so it
   also outlives a panel restart, and `RecoverContainer` answers `stopped_outside` instead of
   starting such a container. Limits, all on Docker: a stop made while the agent is not running, or
   while it is not connected to Docker, cannot be told from the engine's and is undone; so is one
   made in the moment before Docker itself begins to shut down. A `docker restart` whose start
   fails counts as a stop. Mixed versions: an older agent sends neither field and the panel acts
   as before; an older panel ignores them and handles the later `die` as an ordinary exit.
   **Lost networks.** Docker 29.0 to 29.9 removes a container's network when a start fails
   (moby/moby#53928), so the next start succeeds with loopback only. The agent compares
   `HostConfig.NetworkMode` with the attached networks before each recovery start and connects
   the network again first, under the names in the label `berth.network_aliases` or, for
   containers created before that label, `RecoverContainer.network_aliases`. A container
   already running that way is reported in Hello (`RunningContainer.network_lost`) and is
   reconnected and restarted once within the same attempt budget. Members of Redis and libSQL
   clusters are only reported on the timeline: they must not come back in place. A node on an affected
   Docker version carries a warning.
   To avoid the failed start itself, an agent on a mesh node sets `net.ipv4.ip_nonlocal_bind`
   (`internal/agent/meshboot.go`), so ports can be published before Tailscale has added the mesh
   address, and orders `docker.service` after `tailscaled.service`. Docker never waits for the
   address: the control node's Headscale runs in Docker, and each would wait for the other.
   After a node reboot every instance the reboot left exited is recovered, not one per
   service: recoveries of a service take turns, and an attempt that finds another one waits
   and re-arms instead of being dropped (a deployment still takes precedence). A database
   with one member and its proxy recover like any container; a proxy kept from an earlier
   deployment counts as live while its service's deployment is. The reconnect Hello handles
   multi-member databases: Postgres, MySQL and MongoDB members, whose role the panel never
   changes outside a deployment, and every proxy (they hold no data and follow the primary) are
   started again in place; only Redis and libSQL clusters, whose replicas the panel promotes
   when a node goes away, are redeployed (one queued redeploy, unless one is queued; members
   that stop while one runs are looked at again once it is over). A deployment first asks the nodes
   whether the members' containers run (`dropExited`): the panel keeps an exited one as healthy, and
   waiting for replicas to follow an exited primary never ended. The agent starts a gVisor container once more when `runsc` refuses the start
   because a killed sandbox left its overlay filestore behind. A start that fails under gVisor with
   `exit status 128` carries a hint: runsc exits 128 when it cannot exec the container's command,
   usually because the program is missing from the image. The config listener retries
   `EADDRNOTAVAIL` on a bridge gateway quietly for two minutes after a reboot.
   **Runtime health** (`runtime_health.go`). Every 15 seconds (`RuntimeHealthInterval`),
   bounded to four concurrent service checks, the panel checks live application instances
   through agents advertising `runtime_health_recovery`; instances that are failing are
   rechecked every 3 seconds (`RuntimeHealthRecheck`, at most the interval), and so is one that
   started again and waits for its traffic. Running is not
   readiness: a process that exited or is restarting is withdrawn at once (healthy lifecycle
   state, routing weight zero). A routed instance passes a check with one answer in the probe
   window; a withdrawn one needs two in a row to get traffic back. A running process that
   fails its probes is withdrawn only after two consecutive failed checks, and never as the
   last routed replica (on an online node) of its service and environment: one probe window (twice the health timeout) is as often a stall (GC
   pause, CPU burst) as a failure, and withdrawing every replica turns a slow service into
   the not-ready page while taking its backends out of the ingress pool. The last replica
   keeps its traffic, with the Traefik/edge health checks deciding per backend, until its
   restart is due; then it is drained like the others. An instance stopped outside Berth
   (`docker stop`, `podman stop`) stays stopped, but runtime health still inspects it: it
   withdraws its traffic without restarting it and restores the weight once the operator
   starts it. The instances API reports this as `routed: false`. After the configured startup window,
   Berth restarts an unhealthy process, using the existing recovery budget and backoff. A Docker start never restores traffic; only successful health probes do. Agent
   connection failures are unknown, not application failures. Recovery occupies the service's
   deployment slot, so stop/delete waits for it and deployment cannot race it. Database cluster
   members retain their own recovery. No-port workers retain process-exit recovery.
   **What the instance shows.** The lifecycle state stays `healthy` (recovery, routing and
   deployments read it); `instances.health_reason` (migration 0114, `Instance.health_reason`,
   `core.Instance.HealthReason`) says why it is not serving: runtime probe failing and traffic
   withdrawn, kept routed only as the last replica, container exited or restarting, the restart
   budget spent ("Automatic restarts stopped after N attempts"), or stopped outside Berth. A
   passing probe clears it; so does a start event for an instance that has no runtime probe
   (the "stopped outside Berth" reason, and the budget reason of an unprobed instance), and a
   stop event during Berth's own restart of the container (`restartingTill`, ten seconds past
   the command) is not taken for an outside stop. An instance that is not routed (no backend
   address, or already withdrawn) gets its reason from the first failing check too. The console shows such an instance with a red dot and the reason,
   and `runtime_status` of the service counts it as not available. Spent budgets and failing
   instances raise the existing `UnhealthyInstances` alert hook; an instance stopped outside
   Berth does not (it is the operator's choice).

   **Clean exits.** The engine restart policy stays `on-failure` (5 retries) so a crash loop
   ends and the panel sees it. Exit code 0 is not a failure to the engine, so Berth restarts
   such a service container itself, within the same budget (3 per 30 minutes, then the budget
   is spent and the instance shows its reason). Compose `restart:` is still ignored: the policy
   is Berth's, not the file's. While a deployment is starting, the agent's start-up check
   (`CheckHealth.restart_exited`, set by the panel; older agents ignore it and fail fast as
   before) starts a container that exited with code 0 again, at most 3 times per check, and
   writes "Container exited (exited (exit code 0)); restarting it (n of 3)" into the
   deployment log. After the deployment is live, the exit event arms a recovery attempt after
   3 s (a short wait so the stop event of `docker stop`, which often ends in code 0, arrives
   first and cancels it); the next attempts back off as for any exit. Only a `die` event with
   code 0 gets the short wait: an `oom` event carries no exit code and is a kill, so it waits
   the engine's grace like any crash. The agent's `StopContainer` takes the instance lock and
   marks the instance stopped by the panel for 5 minutes; the start-up check's clean-exit
   restart refuses it, so a cancelled deployment's stop is not undone before the removal.

   **Exits on the timeline.** Every die/oom event of a live instance is a deployment event and
   a platform line (`system` runtime log line, prefix `[berth]`) in the service's log history,
   at most 5 per instance per 10 minutes, then one "keeps exiting" note. An oom event and the
   die event of the same kill are one line. Exit code 137 on a container with a memory limit is
   worded "killed (exit code 137, usually out of memory; its container memory limit is N MB)",
   because gVisor does not always raise the engine's OOM flag or event. That wording is used
   only for an instance that was serving (`healthy`); an instance Berth is draining or starting
   that ignores SIGTERM and is killed after the stop grace gets the neutral SIGKILL line.
   The API exposes current degradation separately from deployment history. Upgrade agents
   before the panel; older agents reject health-aware recovery rather than silently ignoring it.

4. **healthy**: the agent health-checks each instance until it passes `healthy_threshold` times
   in a row, or fails after `start_timeout` (or at once when the container exits; one Docker is
   restarting is still starting, and a crash loop exits after the last retry). Any instance
   failing → stop new instances, deployment `failed`, routes untouched. The whole start-up
   check runs on the agent (one `CheckHealth` command, one result), so no probe pays a panel
   round trip. A successful command acknowledgement without an explicit `HealthResult` is
   a failed start-up check, never proof that the candidate is ready.
   - **Probe**: a database service gets an engine probe (`CheckHealth.probe`, from
     `databases.HealthProbe`): Postgres a StartupMessage, ready on an authentication request,
     not ready on SQLSTATE 57P03 (starting up, recovering, shutting down), like `pg_isready`;
     MySQL the server greeting (protocol 10 handshake, not an error packet); Redis `PING` after
     `AUTH` with the password the agent reads from the container's own `REDIS_PASSWORD` (it
     never travels in the command), ready on `+PONG` (`-LOADING` is not; a server answering
     `NOAUTH` counts as up); MongoDB `hello` over OP_MSG, ready on `ok: 1`; libSQL has no engine
     probe, its HTTP `/health` path already answers only when sqld serves. They are network
     probes from the agent, never `docker exec`. Other services: the HTTP `path` if set (2xx/3xx;
     redirects are not followed), else TCP. The HTTP probe connects to the backend address but
     sends the service's public hostname as `Host` (`CheckHealth.host`: the host of
     `BERTH_PUBLIC_URL`, a custom domain first, else the generated one, read through the
     org-scoped store), so an app that validates `Host` becomes healthy. When the app answers
     that name with an error status, the agent repeats the request with the backend address as
     `Host` and takes that answer: an app that was healthy before the field existed stays
     healthy when the name is one it does not serve (a custom domain added after its last
     deployment). A service without a
     domain (internal services, databases, workers) sends none and the probe's `Host` is the
     backend address. An older agent ignores the field, and an agent behind an older panel gets
     an empty host: both keep the backend address. The ingress backend check sends the same
     host. The TCP probe connects and then waits 100 ms for the
     peer to hang up: Docker's userland proxy accepts on a published port even when nothing
     listens in the container yet and then closes at once, so a bare connect proved nothing.
     A TCP-checked service therefore has to keep an accepted connection open for at least 100 ms
     or speak first; one that closes every connection at once never becomes healthy. An
     agent that does not know a `probe` value (older agents, engines without one) uses the path
     or TCP. The probe's detail (shown on the timeline) is redacted on the agent with the
     container's secret values and the probe password, like its logs (rule 5): an engine error
     or a backend echoing a request can quote them. Service kinds ("Service kinds" below): a
     `grpc` service gets `probe: "grpc"` (grpc.health.v1 over h2c with
     `CheckHealth.grpc_service`; an older agent ignores it and connects TCP), a `background`
     service with `health.command` gets `probe: "container"` (Docker's health status of the
     container, no address), and a `background` service without one is not probed.
   - **Cadence**: the first probe runs as soon as the container is started. A failure is retried
     after 100 ms, each next gap 1.25 times longer, up to `interval_seconds` (reached after about
     9 s of failures); a pass is confirmed 200 ms later (never more than `interval_seconds`). So
     an app that is up within a fraction of a second is healthy about 0.3 s after its start with
     the default threshold of 2, while one that boots slowly is probed at most once per interval
     after the first seconds. `interval_seconds` is the slowest start-up probe rate, not a fixed
     wait; once an instance is healthy, steady-state checks are Traefik's (every 10 s on the
     health path, §6).
   - **Probers.** Four things probe a running instance. All of them that Berth controls send
     `User-Agent: berth-health/1` (`core.HealthUserAgent`), so an app can leave those requests
     out of its access log. (1) The agent's start-up check: first probe at once, then 100 ms
     growing 1.25x up to `interval_seconds`, timeout `timeout_seconds`, `healthy_threshold`
     passes, until `start_timeout_seconds`. (2) The panel's runtime check through the agent
     (`RecoverContainer`): every 15 s per instance (3 s while one is failing), timeout
     `timeout_seconds`, one probe window of twice that timeout; routed instances need one
     pass, withdrawn ones two; a withdrawal needs two failed checks and never takes the last
     routed replica. Run on the instance's own node, so one prober per instance. (3) Traefik,
     on every ingress node: every 10 s (`Options.HealthInterval`), timeout
     `timeout_seconds`, no failure threshold (one failed check takes the server out until its
     next pass); it sends the User-Agent through the health check's `headers`. (4) The edge
     proxy, on every ingress node whose hosts go through it: every 10 s, timeout
     `timeout_seconds`, three consecutive failures take a backend out, retries back off 1 s, 2 s,
     4 s up to 10 s.
5. **switching**: the panel updates the route table: the service's servers become the new
   instances (blue-green), a weighted mix (canary), or a growing subset (rolling, batch by
   batch: start batch → healthy → add to routes → drain matching old batch). It renders Traefik
   dynamic config and sends `ApplyRoutes` to every ingress agent; each agent writes the file
   atomically and confirms by polling Traefik's API (`--traefik-api`, dev `127.0.0.1:18082`, path
   `/api/http/services`) until the new servers appear. Instance route writes are field-level
   CAS on the instance state (`UpdateInstanceRouting`: state and weight only), and so are
   reverts after a failure, so a revert never puts back an instance that a stop took down
   meanwhile. Addresses are written on their own (`UpdateInstanceAddr`: a started container, or
   an agent Hello that republished a port, which also updates the running deployment's
   in-memory copy), so no route write from an older copy undoes an address fix, and no
   address fix undoes a route change. A canary replaces an earlier
   canary: the stable deployment keeps `100 - canary`, earlier canary instances are drained
   and their deployment is superseded. When no earlier version serves (the first deployment,
   a recreate) and an ingress node has not shown the new routes yet, the deployment is not
   marked `live` until it does, at most `ConfirmTimeout` (then it is marked live with a
   warning; a service with no hostname does not wait at all, and a panel shutdown during the
   wait declares live the same way, since the routes are written and the status can no longer
   be rolled back): live before that is a window in which the entry still answers the not-ready page.
   **Rolling failures**: a batch that fails after earlier batches took traffic removes only
   itself; the serving new instances and the remaining old ones stay routed and the deployment
   is `failed` with "Partially rolled out: N new, M old serving." (never zero routed while a
   healthy instance exists). A failure in the first batch leaves the old version untouched.
   The same holds across a panel restart: the journal records the batches that took over
   traffic (`serving_instances`, written before their routes change) and the old instances
   already stopped (`stopped_instances`). Recovery restores the old routing of the old
   instances still running, keeps routed every serving new instance that passes a one-shot
   health check (an agent that cannot be reached yet counts as healthy: it was serving, and
   node failover handles a node that stays away), removes only the others, and fails the
   deployment with "... Partially rolled out: N new, M old serving." If nothing else would be
   left serving, any routed healthy new instance is kept as well (blue-green or recreate
   crashes without a journal).
6. **live**: after `drain_seconds` (default 30) the old instances get `StopContainer` (SIGTERM,
   then SIGKILL after `stop_grace_seconds`, default 10, or 30 for a service created with a volume and
   no explicit value: stateful apps flush journals on SIGTERM) and are removed. The same grace is the
   container's own stop timeout (`RunContainer.stop_grace_seconds`), which the engine uses when the
   node or the daemon shuts down; containers created before that keep 10 s, and the host's service
   manager can still end the daemon earlier (systemd's default is 90 s). The previous deployment becomes
   `superseded`. Old instances are never stopped while a connected ingress node that must
   confirm has not confirmed the routes that exclude them (an ingress still on the old routes
   would send traffic to a stopped container, whose host port may be reused). The wait never
   holds a worker slot, so one bad ingress cannot stall other deployments:
   - blue-green, canary and the last rolling batch drain in the background after the
     deployment is `live`, re-pushing every 5 s (`RouteRetry`) for at most `ConfirmTimeout`
     (default 10 min). Past it the deployment stays `live` with a warning on its timeline, the
     old instances keep running out of the routes ("kept"), and a background reconciler
     re-pushes every 5 s and stops them as soon as a push is confirmed;
   - earlier rolling batches do not wait: if one more push is not confirmed, their old
     instances keep running (out of the routes) and the final drain takes them along;
   - recreate must stop the old version before it starts the new one, so it waits (not
     counted toward `Concurrency`) for at most `ConfirmTimeout`, then stops it anyway with a
     warning (the service is down during a recreate in any case).
   Routes are rendered under the refresher's lock and pushed outside it, one queue per node
   (an older snapshot queued behind a newer one is covered by it and not sent), so a slow node
   delays nobody else, and every push respects its caller's context. A push cut short by its
   own caller's context is not recorded and covers nothing: the older caller queued behind it
   pushes itself. An ingress node that accepts but does not confirm `DegradedAfter` (3)
   pushes in a row, or does not answer a push within its timeout (60 s; a hung agent or
   Traefik), is **degraded**: it gets a node warning (written as that one field, so it never
   undoes a concurrent status or Hello write; heartbeats keep it) and, `DegradedGrace`
   (2 min) later, no longer counts as a node that must confirm; pushes to it continue and its
   first confirmation clears the state. A node that disconnects is no longer pushed to, also
   in the middle of a push (its failed push does not fail the caller; it gets the routes on
   reconnect); its own backends stay in the documents for the disconnect grace below. A reconnect (Hello) or leaving the ingress list resets the degraded state: a
   node that comes back must confirm again, with a new grace period. Every Hello, also one
   with unchanged addresses, converges all ingress nodes (`Refresher.Converge`): a node whose
   last confirmed version is not the current one is pushed again, so an ingress that was
   rendered a not-ready route while another node was away (or before a fresh panel ever saw
   it) recovers without an unrelated change. A failed or unconfirmed push is retried by one
   coalesced timer with backoff (2 s doubling to 1 min) until every connected ingress has
   confirmed; versions are ordered per node, so an older snapshot never replaces a newer one. The deploy journal
   (`<data dir>/deploy-journal.json`, written
   to a temp file, fsynced, renamed, directory fsynced) keeps a deployment until its drain is
   done or its kept instances are stopped, so a restart mid-drain hands the old instances to
   the reconciler, which stops them once the startup route push is confirmed. A journal that
   does not parse is moved aside (`deploy-journal.json.corrupt-<unix ms>`, logged as an error)
   and recovery falls back to the store's active deployments. At startup and on every agent
   Hello the panel also stops draining (or healthy, weight 0) instances of superseded, failed
   or cancelled deployments that nothing is draining or keeping.

   **One automatic retry after a panel restart** (`retryInterrupted`, `lifecycle.go`). A panel
   upgrade restarts the panel, so recovery queues one new deployment (trigger `restart-retry`,
   `rollback_of` = the interrupted deployment, same creator, same image or static bundle) when:
   the interrupted deployment was not cancelled, recovery kept none of its new instances (a
   "partially rolled out" deployment is not retried), it already had its artifact (the retry
   reuses it through the rollback path: nothing is rebuilt and no ref is re-resolved; a local
   image needs a recorded node), it is still the newest deployment of its service and
   environment with nothing queued or running, the service exists and is neither paused nor
   being deleted, and it was not itself a `restart-retry` (one retry, so a deployment that
   crashes the panel cannot loop). Scale and migrate deployments are never retried. Both
   deployments get a timeline event naming the other. The release policy and preview pinning
   ran for the original and the artifact is identical, so the retry skips them
   (`Deployment.IsRelease` is false for the trigger).

**An instance is marked stopped (or failed) only once its container is stopped.** Every stop
(drain, recreate, cleanup of a failed deployment, kept instances, preview close, service
delete, recovery) sends `StopContainer`; when that fails (node unreachable, Docker error) the
row stays `draining` with weight 0, the container is queued for the node's reconnect (with
its service and environment) in the durable cleanup queue (§17), and the next sweep tries
again. A start whose `RunContainer` did not report back (failed, cancelled, timed out: the agent
may still be creating the container, or one exited during start) is followed by
`RemoveContainer{instance_id}`: the agent waits for that start, removes every container of the
instance and refuses any later start of it, so no cancel or delete can leave a container behind. Recovery after a panel restart
removes an interrupted deployment's containers at once when the node is connected (its Hello
may have been handled before recovery ran: the agent server and the orchestrator start
together) and queues them otherwise; it also finishes stops the journal recorded
(`stopped_instances`) whose `StopContainer` may never have reached the agent.

**Stops** (`StopEnvironment`: preview close or sleep; `DeleteService`/`DeleteProject`, §17;
`PauseService`, "Pausing a service") first
hold the (service, environment) pairs so no new deployment starts, cancel the running deployment
and wait until its failure handling is done, and only then take the instances out of the routes
and stop them. A cancelled build is cancelled on its node too (`StopStream` with the build's
request id).

Replicated Postgres, MySQL, Redis and MongoDB use the member deployment flow in §16b.
The following single-volume rules apply to other stateful services.

Strategy `recreate` (other stateful services): place → network + image pull on the target node(s)
→ stop old → start new → health → route. Everything that does not need the old version gone
runs before the stop, while the deployment can still be cancelled, so the outage is stop +
start + health check (not the pull), and a failed pull leaves the old version serving. With
the start-up cadence of step 4 and the Traefik settings of §6 that is close to the app's own
stop and start time: measured on one node, nginx with a volume about 0.6-0.8 s (old stop
~0.12 s, create + start ~0.1 s, health ~0.3 s, route ~0.1 s), Postgres ~0.25 s for clients on
the environment network (they reach the new container by its alias as soon as it listens). It is
the only strategy with downtime and the UI says so. The deployment moves to `switching` before it stops
the old version, so it cannot be cancelled from then on (a cancel could not bring the old
version back); a failure after that says the previous version was already stopped. Its new
instances are journaled as serving once the old version is stopped, so a restart before it is
`live` keeps them.

**A stateful service never has two running containers on its volumes.** A recreate stops every
non-terminal instance of the service in the environment, not only the routed ones: copies
still draining, kept after an unconfirmed switch (taken from the reconciler first), or left
`starting`/`draining` by a crash. If any of those stops fails, the deployment fails with "the
previous version could not be stopped" and the new copy is not started; old instances that
were not stopped go back into the routes. Independently, no copy of a stateful service with
volumes starts (any strategy, any path) while another non-terminal instance of it exists in
the environment or one of its containers is queued for removal. A stateful service without
volumes (marked stateful only to run one copy) goes on with a warning when an old copy cannot
be reached, so it can still fail over from a node that is gone.

**Volumes are node-local.** Every instance of a service with volumes runs on the node that
holds them (`run.volumeNode`). That node is stored per (service, environment)
(`volume_nodes`, `OrgStore.VolumeNode`) when a copy first gets a container, so no number of
deployments that fail before getting one loses it. Data from before the table falls back to
the node of the serving instances, else of the newest non-failed instance that got a container
in that environment, across all deployments (and is then recorded); the first placement of
several copies puts them all on one node. CPU placement checks reservations on the pinned node; recreate credits only the old instances
it will stop, while overlapping strategies need additional CPU headroom. Memory placement
keeps the existing heartbeat estimate and least-loaded fallback. When that
node cannot run the service (offline, excluded) the deployment fails instead of starting on
empty volumes elsewhere, so failover does not move services with volumes. A node that is on its
way back is waited for first, without holding a deployment slot (`run.awaitNodes`): one offline
for less than the disconnect grace, or connected for less than 30 s and not in the mesh yet.
After a panel restart the agents reconnect one by one and the first of them starts the queue. A
node that was
removed releases the pin (the stored row is cleared), with a warning event (the service starts
on new, empty volumes).

**`volume_overlap`** (per service, default off): the app tolerates two copies mounting its
volumes at the same time (uploads, caches; not SQLite or other embedded databases). The service
is then not stateful: bluegreen, rolling and canary apply and replicas may exceed 1, all on the
volume node. Database services refuse it (422 `volume_overlap`): a database's data directory is
never mounted twice. Without it, a service with volumes is always stateful
(`core.Service.Defaults`, also applied by the orchestrator to stored rows); migration 0015
made existing services with volumes stateful, or `volume_overlap` when they already ran
several replicas on them. On a service without volumes the flag is ignored and does not touch
`stateful`.

**Shared volumes** (`core.Volume.FromService`, `core.CheckVolumeShares`,
`deploy/shared_volumes.go`). A service may mount a volume of another service of its project: the
entry `{name, mount_path, from_service: <owner id>}` mounts the owner's volume `name` at the
follower's `mount_path` (Mastodon's web and sidekiq sharing uploaded media, a worker sharing a
web app's uploads, an init service writing a config another service reads). The model is a star:
one owner, any number of followers; a follower mounts the volumes of one owner, never its own,
and a service that mounts another's volume cannot have its own volumes shared (no chains). Both
sides are image or Git services (no databases, Workers, static sites or platform services) and
run one replica without autoscaling; a DuckDB volume is never shared. The service API and the
compose importer apply the same rules through the org-scoped store, so an owner id of another
organization or project is "not a service of this project".

- *Naming and isolation.* A follower mounts `berth-<org>-<owner>-<env>-<name>` (with the owner's
  Blue-Green volume generation) of the deployment's own environment, built from server-side ids
  only: a preview pair uses the preview's volume, never production's (rule 7), and no engine
  volume name or host path comes from the user. `VolumeMount.from_service` (field 3) names the
  owner; the
  agent mounts a Berth service volume only when it is the container's own service's (its
  `berth.org`, `berth.service`, `berth.env` labels) or `from_service`'s, in the container's org
  and environment (`docker.checkVolumeOwners`), and leaves a shared volume's ownership to its
  owner (no Podman `U`, no new-volume chown). Agents advertise `Hello.shared_volumes` (468);
  the registry refuses a follower's start on an older agent, which would mount it unchecked
  ("shared volume refused: upgrade this node agent ..."). Jobs mount no volumes.
- *Placement.* The follower runs on the owner's volume node (`run.volumeNode` via
  `sharedVolumeNode`: the owner's pin, else the node of its newest instance with a container).
  Before placing, `waitVolumeOwner` waits like a linked database: while an owner deployment in
  the environment is queued or running (with the worker slot parked; at most the pull plus run
  timeout of running time and the build timeout overall), and it re-checks the share against the
  owner as stored now. A failed owner deployment, or none within 30 polls (services deployed
  together queue a moment apart), fails the follower with what to do ("deploy web first"). A
  volume node that cannot run the follower fails it ("... is on node N, which cannot run this
  service now"); it never starts elsewhere, which would create an empty volume. A follower's own
  volumes must be on the same node. The follower records its own pin like any service with
  volumes, so drain, failover and region plans treat it as node-local. The owner's first
  placement does not reserve room for its followers.
- *Copies.* Each side keeps the per-service rules (stateful: never two copies of one service on
  its volumes). Owner and followers mount the volume at the same time by design, so the apps
  must tolerate that, as they do under Compose.
- *File locks.* On a node with gVisor each service is its own sandbox, and gVisor keeps `fcntl`
  and `flock` locks inside the sandbox's kernel: owner and follower share the files, not the
  locks (runsc has no flag for it; without gVisor both use the host's locks). An embedded
  database that two services open is therefore unprotected: SQLite corrupts with two writers,
  and in WAL mode also when the second service only reads or backs up, since it sees no other
  connection and resets or removes the WAL (`core.SharedVolumeLocks`). Only one service may open
  it; another one gets a snapshot that service writes (`VACUUM INTO`, the backup API). The panel
  cannot see what a volume holds, so it does not refuse the share: both services carry the
  hint `shared_volume_locks`, a deployment on a gVisor node warns in its events and log naming
  the services that hold the volume in that environment (`run.noteVolumeLocks`), and the compose
  import warning says the same.
- *Deletion.* Deleting an owner while a service mounts its volume is refused (409, API and
  `Orchestrator.DeleteService`): its volumes would be removed under running followers, whose next
  start would then be on an empty volume, and dropping their mounts silently would change other
  services' configuration. Delete the followers, or remove the shared entry from them, first. A
  follower's delete queues `RemoveVolumes` for its own id only (the agent removes names with its
  `berth-<org>-<follower>-` prefix), so the owner's volume stays. A project delete removes them
  all together.
- *Moves and backups.* A service migration and taking a node offline refuse an owner and its
  followers (`shareBlocker` in `offlineBlocker`): a move copies one service's volumes and stops
  only its writers. Volume backups cover a service's own volumes; the owner's include the shared
  one. A quiesced backup of the owner also holds and stops its followers (`holdFollowers`), and a
  restore (`SwapVolumeGeneration`) stops them first and starts them again once the generation and
  node are settled, so they mount the restored generation. An export names the owner by slug.
- *Compose and templates.* A named volume several services mount is shared from the first
  service of its group in creation order that mounts every volume the group shares (API.md).

Rollback = new deployment of a previous image (no rebuild).

**Deployment log** (`internal/panel/deploy/deploylog.go`). Every deployment, whatever its
source, writes a log into its `build_logs` row (1 MB cap, retention below) and streams it live as
`build_log` chunks: a build's output, then the run phase. The panel writes its own lines
(section headers `==> Build|Deploy|Live|Failed|Cancelled`, "Pulling X on node N…", "Started
container …", the health result) and copies agent lines tagged with the request id of
`PullImage{progress}` (aggregated pull progress, at most about one line a second, then Docker's
Digest/Status and a summary) and `CheckHealth{stream_output}` (the container's stdout/stderr
from its start until the result, through the same redaction as `StreamLogs` plus
`CheckHealth.redact` and the container's secrets, capped at 500 lines / 256 KB per check with
the last 50 lines always sent after a failure). The panel prefixes container lines with
`[<instance short id>] ` and redacts everything again before storing it. Agents send these chunks
before the result on the same stream, so the panel drains them without waiting; an older agent
sends none and the log has only the panel's lines. Services without a port are not health
checked, so their log has no container output.

**Deployment concurrency** (`concurrencyLimit` in `internal/panel/deploy/orchestrator.go`). The
panel runs at most N deployments at once, on top of the per-service (one at a time) and per-node
rules. `--deploy-concurrency` / `BERTH_DEPLOY_CONCURRENCY` (0 to 256) sets N exactly. At 0, the
default, N is 2 per online connected node, at least 4 and at most 16, evaluated at every dispatch
so nodes joining or leaving count at once. The queued event reports the limit in force.

**Deployment log retention** (`internal/panel/deploy/retention.go`). Deployment rows are kept
forever (history, rollback). Their build logs (`build_logs`) and timelines (`deploy_events`)
are kept per (service, environment) only for deployments that are among the newest
`--deploy-log-keep` (default 10) **and** created within `--deploy-log-days` (default 5); both
must be at least 1 (the panel refuses to start with 0 or less).
Deployments that are not terminal and `live` ones always keep theirs (and still count towards
the newest N), so the service overview always has the serving deployment's log, and so do
`failed` deployments that still have a routed instance (a partial rolling update); previews and
production are counted separately. A pruned deployment gets `logs_pruned = 1`; later
`AppendBuildLog` / `AddDeployEvent` calls for it write nothing, so a late drain message cannot
leave a one-line timeline. Retention runs for a service and environment right after one of its
deployments leaves the worker, and as a sweep at startup and every hour:
`SystemStore.DeployLogScopes` names the (org, service, environment) triples that have a
deployment `PruneDeployLogs` would prune (ranked the same way), so the hourly sweep never
re-runs for a scope with nothing to prune, and each is pruned through `Org(org).PruneDeployLogs`, in batches of 100 deployments per
transaction. Deleted log rows return their pages to SQLite's freelist, which later writes
reuse; there is no VACUUM.

## 4. Agent protocol (`proto/agent/v1/agent.proto`)

- The agent opens one bidirectional stream `AgentService.Connect` to the panel.
- First message: `Hello` (node id, version, capabilities: container engine (`docker` or
  `podman`; agents that predate the field are Docker nodes) and its version, runsc available,
  TUN available, mesh IP, roles, `isolation` + `isolation_error`: whether the east-west
  isolation rules are in place, §11; `external_allowlist` + `external_allowlist_error` +
  `external_ports`: whether database external port allowlists are enforced, §14; `public_ip`).
  Then periodic `Heartbeat` (metrics, mesh state, isolation, external allowlist) every 10 s.
  The panel turns Hello/Heartbeat state into `Node.warnings`. Hello also carries
  `control_dial_addr` (the panel address this stream was dialed to), `mesh_control_supported`
  + `mesh_control_addr` (the control plane mesh address the agent stores) and
  `control_switch_error`; Heartbeat repeats the dial address and the switch error. The panel
  answers every adopted Hello with `HelloAck` (an agent's takeover to the mesh address waits
  for it; older agents answer it as an unknown command, which is dropped). See "Control
  plane over the mesh" in §10.
- Panel → agent: `Command` with a unique `request_id`. Agent → panel: `CommandResult` with the
  same id. The agent caches command results for 10 minutes; this cache alone does not survive
  restart or guarantee exactly-once side effects. Recoverable jobs additionally retain a
  receipt keyed by run id (§21); `InspectJob` and `CancelJob` bypass the result cache.
- Streaming outputs (build logs, container logs, container events) are agent → panel messages
  tagged with the `request_id` or `stream_id` that started them.
- Terminal sessions (§13) are the exception to request/result: `ExecStart` (its `request_id` is
  the stream id) and the `ExecInput`/`ExecResize`/`ExecClose` that follow are never cached or
  retried and get no `CommandResult`; the agent answers with `ExecOutput` messages, the last one
  with `eof`. A session lives as long as the stream it started on.
- Result semantics: `ok=false` means the command itself failed. `CheckHealth` always returns
  `ok=true` with `HealthResult{healthy, detail}`; unhealthy is `healthy=false`. `ApplyRoutes`
  returns `ok=true, confirmed=false` with a warning in `error` when Traefik did not show the
  services within 15 s, and for a stale version (then `version` is the applied one).
  `ApplyEnvProxies` returns `EnvProxiesResult{version, isolation}`; `ok=false` when a proxy
  could not be brought in line (the panel retries the same version), a warning in `error` for
  a stale version (then `version` is the applied one).
  `ApplyRoutes.edge` carries the edge proxy's host table (§15); the agent applies it before it
  writes the document, and an `ApplyRoutes` that is stale for the Traefik writer changes
  neither.
  `SetConfig` (project config, §18) answers `ok` once the whole message is applied; an invalid
  entry refuses the whole message (its `kv` entries included, §20).
  `ValkeyExec` (§20) answers `ValkeyResult` with one reply per command; `ok=false` when the
  container is not a platform Valkey or does not answer.
  `RunJob` (§21) answers `RunJobResult` (exit code, timed out, cancelled, OOM) after streaming
  `LogChunk{kind: JOB}` with `eof`. For `recoverable=true`, an error or missing result can
  follow a successful start: the panel must query `InspectJob{run_id, org_id}`, never infer
  that the job did not execute. Its fresh `JobStatus` is `unknown`, `running` or `completed`
  (with a `RunJobResult`). `CancelJob{run_id, org_id}` persists a recoverable cancellation
  before signalling Docker; `RemoveContainer{job_run_id, org_id}` validates the same ownership.
  Both run and org must match the receipt and container. `InvokeHTTP` (§21) answers
  `InvokeHTTPResult` for any HTTP status; `ok=false` only for a refused request (not a backend
  address of a running instance on the node, method, path, size).
  `UpdateAgent` (§19) answers `ok` once the new binary is in place, then the agent restarts;
  agents older than it answer "unknown command". The panel supports agents one version older:
  the protocol only grows additively.
  `StreamLogs` ends with a `LogChunk{eof:true}` followed by its `CommandResult`. `Ping` and
  `StopStream` answer immediately; `StopStream` with a `Build`'s request id cancels the build.
  Teardown (§17): `RemoveContainer.instance_id`, `RemoveVolumes` (`RemoveVolumesResult.removed`)
  and `RemoveNetwork`; agents without them answer an error and the panel keeps the entry queued
  (an unknown instance removal is dropped: the agent's Hello reconciliation covers it). `use_runsc` on a node without runsc is an error, never a
  silent fallback. A duplicate `request_id` while running waits for the same result; a command
  cut short by a disconnect is not cached.
  `RunImport` ("Database import") answers `ImportResult{received_bytes, applied_bytes, sha256}`
  after streaming `LogChunk{kind: IMPORT}` with `eof`; the dump itself arrives over the separate
  `FetchImport` RPC. Agents without `Hello.database_import` are never sent one. `RunImport` is
  never replayed after a reconnect (its transfer is single-use and the first attempt may have
  applied the dump): the registry answers "outcome unknown", as for `DatabaseQuery`. A
  `StopStream` with its request id (or the end of the session) kills the client; the result then
  carries `ImportResult.canceled` once the client is confirmed gone.
- **Mesh join (P1)**: after a node's Hello the panel checks the Hello `backend_ip` against
  Headscale's node list. If it is not one of the node's tailnet addresses (and Hello says
  `tun`), the panel creates a one-time pre-auth key (10 min, `reusable=false`, tagged
  `tag:berth-worker`, plus `tag:berth-ingress` for ingress nodes) and sends `JoinMesh` with
  empty `tags` (the key carries them; Headscale rejects advertised tags on a tagged key). The
  agent writes the key to a 0600 file, runs `tailscale up --login-server=... --auth-key=file:...
  --hostname=berth-<nodeid> --accept-dns=false --reset`, reads its IPv4 from
  `tailscale status --json`, records it in `<data dir>/mesh.json`, publishes new ports on it
  and answers `MeshResult{mesh_ip, relayed}`. The panel stores `Node.BackendIP = mesh_ip`.
  Heartbeats carry `mesh_ip` and `mesh_relayed` (the agent pings, every minute, the ingress
  peers, or every Berth peer when it is an ingress itself; DERP-only answers mean relayed);
  changes update the node row and the ACL policy. Until a node is verified in the mesh the
  scheduler gives it no work. Without Headscale configured none of this runs.
- **Enrollment**: the panel creates a one-time join token (24 h). The install command passes
  the token and the panel's CA fingerprint. The agent calls `Enroll` (TLS, server cert pinned
  by fingerprint, no client cert) with the token and a CSR; the panel returns a client cert
  signed by the panel CA (`CN=node:<nodeid>`). All later calls use mTLS. Certs rotate at 2/3
  of their 30-day lifetime.

## 5. Variables and secrets (`internal/panel/secrets`)

Selected environment variables can also be copied between services of the same project through
`variables/copy`. Both service IDs are explicit, tenant-scoped and loaded inside the transaction.
The effective source value is selected before `secrets.Box.Reencrypt` binds the ciphertext to the
target row's AAD. No plaintext leaves the secrets copy path. Platform-owned services and their
credentials stay hidden, and environment-only copies preserve their previous scope behavior.

- Master key (KEK): 32 random bytes in `<data dir>/master.key` (0600), outside the DB. Later KMS.
- One data key (DEK) per org, AES-256-GCM, stored wrapped by the KEK in `org_keys`.
- Each variable value: AES-256-GCM with the org DEK, random 12-byte nonce,
  AAD = `org_id|project_id|environment_id|service_id|key`, so a ciphertext copied to another
  row or org does not decrypt.
- Stored with `last4`: the last 4 chars of values of 20+ chars, the last 2 for 12–19, none
  below 12 (shown as `••••abcd`, or `••••` when empty).
- `secrets.Resolve(ctx, orgStore, envID, serviceID) map[string]string` is the only bulk
  decrypting call. It is used by the orchestrator right before `RunContainer`/`Build`.
- Service dependency discovery (`secrets.Box.DiscoverServiceReferences` and `service_dependencies`,
  migration 0109): `GET /orgs/{org}/projects/{project}/dependencies` is strictly read-only and
  combines explicitly declared app-to-app dependencies (`POST`/`DELETE .../dependencies`, with
  optional `env_key` injection using `serviceaddress.Hostname`, gated on `variables:write` for
  bearer tokens) with references inferred inside `internal/panel/secrets` (gated on
  `variables:read` for bearer tokens). Effective runtime variables of each non-database service
  are decrypted in-package, checked only against non-secret sibling service hostnames (internal
  DNS, production shared gateway hosts, Docker network slugs, generated domains, and issued custom
  domains, excluding CORS/origin-allowlist keys), and wiped (`clear`); only `(source_service_id,
  target_service_id, via_keys, match_kind)` leave the package, never values or secret comparisons.
- Org variables (`org_variables`, migration 0084): one row per (org, key), sealed with the
  org DEK under AAD `berth-org-variable-v1|org_id|key`, with a scope (project and service ID
  lists, `production`, `previews`). `Resolve` overlays them below environment-wide and
  service variables (service > environment > org) for the services they apply to
  (`core.OrgVariable.AppliesTo`: never platform or database services; previews only when
  `previews` is set, rule 7), and replaces `${{ org.NAME }}` references inside environment and
  service values. Only org variables that apply are decrypted; their values join the redact
  list (a referenced value also on its own), so they reach agents only in `RunContainer`/
  `Build` over the mTLS stream and are masked in logs. `ResolveBuild` inherits only
  `build_time` org variables, as BuildKit secret mounts. `RevealOrgVariable` is the explicit,
  audited single reveal (API §Org variables).
- Database-specific credential reveal: `secrets.Box.RevealDatabaseCredentials(ctx,
  orgStore, envID, serviceID)` decrypts the credential variables of a **database** service
  (only that service's own rows, only the keys `databases.CredentialKeys` lists for its engine:
  `POSTGRES_USER/PASSWORD/DB`, `MYSQL_ROOT_PASSWORD/USER/PASSWORD/DATABASE`, `REDIS_PASSWORD`,
  `MONGO_INITDB_ROOT_USERNAME/PASSWORD/DATABASE`), so members can connect from outside (§14). A value
  the user replaced is revealed as it is now (it is still the credential). The service must
  have been **created as** that database: `services.created_database_kind` (migration 0016) is
  set by the store on insert from the source and never updated, and the reveal requires it to
  equal the current `source.database_kind`; `PATCH` also refuses to change `source.type` to or
  from `database` and to change a database's engine. So an app whose source were turned into a
  "database" never reveals its own variables that happen to carry credential key names
  (existing database services were marked by the migration). Anything else is
  `ErrInvalid`; the API (`POST .../connection/reveal`, member+) rate limits it per user,
  answers `no-store` and audits `database.credentials_revealed` without values. The web keeps
  revealed values in component state only (never the query cache), masked by default.
- System variables injected at run time: `BERTH_SERVICE`, `BERTH_ENVIRONMENT`, `PORT` (the
  service's port, injected only when the service has no `PORT` variable of its own, set or
  inherited: it is a default, and an image that runs its own proxy in the container needs the
  user's value), `BERTH_PUBLIC_URL` (first custom domain, else generated; unset without a domain), and for
  previews `PREVIEW_URL`, `PR_NUMBER`. System variables are not secrets and are not redacted
  (`systemEnv` in `agent/docker/spec.go`, `systemEnvKey` in `agent/jobs.go`).
  Platform variables `BERTH_CONFIG_URL` (not secret) and `BERTH_CONFIG_TOKEN` (secret, redacted)
  are added by the config wrapper (§18), `BERTH_KV_URL` (secret, redacted) and
  `BERTH_KV_PREFIX` (not secret) by the capabilities wrapper when kv is on (§20),
  `BERTH_SIGNING_SECRET` and `CRON_SECRET` (secret, redacted) by the cron wrapper when cron is
  on (§21); users cannot set `BERTH_*` keys.
- Variable names match `^[A-Za-z_][A-Za-z0-9_.-]{0,127}$` (dots and dashes allow OpenSearch-style
  settings such as `discovery.type`; `BERTH_*` stays reserved). They reach the container
  unchanged. A dotted name cannot be referenced as `${KEY}` in compose interpolation, and it is
  never passed to a build (build secrets and build env keep the identifier form).
- Log matching excludes validated public diagnostic settings (`core.PublicLogVariable`):
  known port keys with decimal values 0–65535, standard `NODE_ENV` modes and `LOG_LEVEL` levels.
  Unknown keys and nonstandard values stay private. A few narrow relaxations keep ordinary
  configuration readable, defined once in `internal/core/log_redaction.go` (shared by the agent,
  panel and diagnostics redactors): boolean words (`true/false/yes/no/on/off`, any case) are
  never redacted under any name, and variables whose name carries no secret marker
  (`core.LogSecretMarkers`, case-insensitive; exact uppercase `PWD` excluded) may be relaxed
  only when both name and value qualify: decimal integers of at most 5 digits
  (`LogShapePublicFor`), clean absolute paths under location-like names (`LogPathPublic`), and
  validated connection metadata or run-mode words (`LogConnectionPublic`: safe ports, hostnames,
  identifiers, protocols and known run modes, never URLs or credentials; bare `HOST`, `USER`,
  `DB` and a general `_NAME` suffix do not qualify). The plain form of any other unmarked value
  shorter than 8 bytes (`LogTokenMaxLen`) is replaced only as a whole token (`LogTokenFits`,
  never inside a longer run of `[A-Za-z0-9_]`), while base64 and URL-encoded forms of every
  value stay plain substring matches. A non-boolean value also held by a secret-named variable,
  a non-public variable or a strict non-env source (git/registry/build credentials) is redacted
  in full. Redactors see values, not names: callers drop public variables by name
  (`PublicLogVariable`) and pass short unmarked values separately (`redact.NewSplit`,
  `core.SplitLogValues`, panel `Redactor.Relax`); a plain value list (`redact.New`, the
  `Redact` field the panel sends, `deploy.NewRedactor`) is all substring, so a caller without
  names over-redacts rather than leaks. A token touching a streamed chunk edge is treated as
  bounded there, so streaming may hide slightly more than a whole-text pass, never less. These
  rules apply to runtime, build and job logs; variables remain encrypted, hidden in bulk APIs
  and mounted as build secrets.
- The agent also redacts every other non-system env value of a container; it records which env keys to
  redact in the agent-owned label `berth.redact-env` so this survives agent restarts. Values
  shorter than 4 characters are not redacted (too many false positives). Output is matched per
  line, so each line of a multi-line value (a PEM key, JSON credentials), trimmed of whitespace
  and `\r`, is also redacted on its own when it has at least 8 characters (shorter lines are
  mostly structure such as `{`); the panel's redactor does the same.
  Reading existing container labels rechecks the public-setting policy. Explicit redaction
  lists remain authoritative; upgrade both panel and agents and redeploy to replace old lists.
  Previously stored redacted deployment logs cannot recover their original text.

### Service config files and entrypoint

A service can bring files and its own entrypoint, so apps that are configured only by a file
(Prometheus, Gatus, PrivateBin, Etherpad) can be deployed from a template.

- **Model.** `core.ServiceFile` (table `service_files`, migration 0115) belongs to one
  (environment, service) like a variable: a preview environment starts with none (rule 7), and
  deleting the service or environment deletes the files. Limits (`core/servicefile.go`): 16 files,
  64 KiB each, 256 KiB per service; the path is a clean absolute path, not under `/proc`, `/sys`
  or `/dev`, not under another file and not under one of the service's volume mounts. Unlike
  volume mounts, `/etc` and `/usr` are allowed: nothing is mounted, the file is written into the
  container's own filesystem. Mode defaults to 0444, owner to root.
- **Secrecy.** The content is sealed with the org DEK (`secrets.EncryptServiceFile`, AAD
  `berth-service-file|org|project|env|service|path`, domain-separated from variables). The API
  returns path, mode, uid, gid, size and `updated_at`, never the content and no digest of it (a
  hash of a small file is an offline guess oracle; a client compares `updated_at`); audit entries
  carry path and size only. Only `Box.ResolveServiceFiles` decrypts, at deployment.
- **Delivery.** `run.loadConfigFiles` decrypts the files of the deployment's environment once
  per run and `appSpec` puts them in `RunContainer.config_files` (field 31) with
  `RunContainer.entrypoint` (32). `Hello.service_config` marks an agent that understands both
  and `RunContainer.user` (the same release); the registry refuses a start that carries any of
  the three to an agent without it ("service config refused: upgrade this node agent"), so a
  container never starts without its files, with the wrong entrypoint, or as the image's user
  (often root) when the owner asked for another. Jobs are gated by `Hello.job_service_config`
  (467), which an agent sets when it also applies them to `RunJob` containers. A service whose files the panel cannot decrypt fails its deployment.
- **Agent.** `docker/configfiles.go` validates the same limits (it does not trust the stream),
  builds a tar of regular files with their modes and owners (no directory entries: the engine
  creates missing parents root-owned and leaves existing ones such as `/etc` alone) and
  `CopyToContainer`s it at `/` into the created, stopped container, in
  `startStopped`, before `ContainerStart`. It never sets `copyUIDGID`: with it the daemon replaces
  every owner in the archive with the container's user (the run-as user or the image's `USER`)
  and, on older engines, resolves that user in the host's passwd, so a declared `uid`/`gid`
  would be ignored and a `USER` the host does not know would fail the start. The tar headers
  carry the owners (mapped through the daemon's user namespace). This is the engine archive API only: no host path, no
  bind mount, no shell, nothing on the node's disk. It is the same call database TLS files use
  (`RunContainer.files`, which stays confined to `/etc/berth-tls` and still makes the command
  the entrypoint; config files do not). A replaced instance is a new container written at
  create time; a stopped container the engine or the runtime-health recovery restarts keeps its
  filesystem, so its files are still there. File content is not added to the redaction list (a
  file as a whole is not a secret value) and appears in no label, event, log line or error.
- **Entrypoint.** `Service.Entrypoint` is an argv; the container's entrypoint is set to it and
  `command` becomes its arguments, with no inherited image command (as in Compose). Empty keeps
  the image's. It was refused before only because nothing modelled it: `command` was always
  appended to the image's entrypoint; there is no security reason, since it is exec-form argv
  like `command` (rule 1). Platform proxies' `exec_command` is unchanged.
- **Jobs.** Predeploy and cron command jobs of a service run like `docker compose run`: the
  job container gets the service's `user`, its `entrypoint` (the job's command becomes its
  arguments) and its config files (`jobContainer`; a cron job decrypts them when it builds its
  target, without writing to a deployment log). The agent validates `user`, `entrypoint` and
  files on `RunJob` as it does on `RunContainer` and copies the files between create and start
  (`createJob`, so both the legacy and the recoverable job path). An agent without
  `Hello.job_service_config` is refused such a job.
- **Databases.** A database that starts as cluster members (`databases.Replicated`: every
  Postgres, MySQL, Redis and MongoDB, a Valkey or D2 with several members) is started from the
  member spec, which carries no config files, so `PUT .../files` answers 422 for it instead of
  storing files that are never written. Other databases start through the normal path and take
  files.
- **Sources.** The API (`PUT .../files`), compose import and templates. Compose takes top-level
  `configs` entries with inline `content:` referenced by a service (short form at `/<name>`;
  long form `target`, `mode`, `uid`, `gid`); `file:`, `external:` and `environment:` sources are
  refused. `${VAR}` in `content` is interpolated with the rest of the document; `$$` is a literal
  `$`.

## 6. Routing and certificates

- `internal/panel/routing` turns the route table into one Traefik dynamic config document per
  ingress node: routers (Host rules from domains, `websecure` entrypoint, TLS with a
  certificate from the file store), services (`loadBalancer` with server URLs
  `http://<backend addr>:<host port>`, health check), weighted services for canary, and a
  high-priority router for `/.well-known/acme-challenge/` on `web` pointing to the panel.
  The panel router (`--panel-url` host and the panel domain, see "Panel domain" below) also
  has an explicit top priority, and tenant domains equal to a panel, Headscale or DERP host
  are never rendered (the API refuses them too).
  Hostnames of environments whose project protects them or shows the toolbar there point at
  the ingress node's local edge proxy instead (`berth-edge`, §15); their backends are in the
  edge table, not in Traefik services.
- Traefik's `healthCheck` on a service with a health path (every 10 s) is the steady-state check;
  the start-up check is the agent's (§3). A `grpc` service's backends are `h2c://` URLs with a
  `mode: grpc` health check, and its routers bypass the edge ("Service kinds" below).
- The agent writes `berth.yaml` through a temp file in `<dynamic dir>/.staging` (temp files a
  crash left there are removed when the agent starts) and renames it into place, so Traefik's non-recursive watch on the dynamic dir sees one event, already with
  the new content. A temp file in the dir itself would first hand Traefik an unchanged
  config, and Traefik's provider throttle (`providers.providersThrottleDuration`, default 2 s:
  after applying a config it waits that long before the next) would hold the real change back.
  Ingress nodes run Traefik with `--providers.providersThrottleDuration=200ms` (install script,
  dev script), so a route push that follows another closely (a recreate's "old version out"
  then "new version in", now well under 2 s apart) is applied within 200 ms. A node installed
  before keeps the 2 s default until its Traefik container is recreated with the flag (rerun
  the install script); everything works, a recreate's outage is then at least ~2 s.
- Route versions are `<sequence>-<hash>`; the sequence is persisted in `<data dir>/route-seq`
  so it keeps growing across restarts and clock steps. Pushes go to every connected ingress node
  (also nodes not mesh-ready yet). An agent that reports a newer applied version ignored the
  push: the panel moves its sequence past that version and pushes again; that is never counted
  as a confirmation.
- `internal/panel/certs` uses lego. HTTP-01: the panel answers challenges itself (tokens in
  memory + SQLite), so it does not matter which ingress receives them. DNS-01 (Cloudflare) for
  preview wildcards `*.<org>.preview.<base domain>`. Certs are stored with the key encrypted by
  the KEK and pushed to ingress agents as files in the Traefik dynamic dir
  (`tls.certificates`). Cert paths in the YAML use the literal placeholder `${BERTH_CERT_DIR}`
  (`${BERTH_CERT_DIR}/<certid>.crt|.key`); the agent substitutes the directory as Traefik sees it
  and writes `CertFile.name` + `.crt` / `.key` there. Renew with ARI when the CA supports it, else at 1/3 lifetime left.
  Orders per sync: the panel's own names first, then renewals (soonest expiry first), then
  first issuances one org at a time (round robin). Caps: 20 orders per hour overall, and at most
  half of that per org for first issuances (renewals are exempt), so one org adding many
  domains cannot starve the others. The certificates of a sync go to the nodes in one push after
  its orders; when an order runs longer than 5 s (`certs.Config.SlowOrder`), those obtained so
  far are pushed without waiting for it.
- **Custom domain DNS** (`internal/panel/certs`: `domain_dns.go` checker, `dns_resolver.go`,
  `domain_proxy.go` prober, `domain_verify.go` verifier). Custom hostnames (every domain that
  does not use a platform certificate) follow a Vercel-style flow: the UI lists the records to
  create, the panel keeps checking DNS, and a first HTTP-01 order starts only after DNS is
  verified.
  - *Expected records*: a `CNAME` to `--domain-cname-target` for a subdomain (when set; never
    at the registrable apex, found with the public suffix list), and `A`/`AAAA` for every
    public address of every ingress node in any status (`public_address`, resolved when it
    is a name, and `public_ip`; an offline ingress is still in DNS and comes back), plus
    `--ingress-addresses` (NAT, load balancers) and `--public-ip`. Apex domains get A/AAAA
    (or the provider's ALIAS/flattening to the CNAME target).
  - *Resolution*: `certs.DNSResolver` (injectable). The default queries public resolvers
    directly (Cloudflare, Google, Quad9, OpenDNS, AliDNS and DNSPod, all asked at the same time,
    2 s per query, `--dns-check-resolvers`; a positive answer from any of them wins, and the mesh
    names of a panel move take the answers of all of them together, so one resolver that still
    has the old record keeps the old machine listed), never
    the panel host's resolver, so split-horizon DNS and a negative answer the host cached
    right after a record was added do not decide; a positive answer from any server wins over
    another's NXDOMAIN. When no public resolver answers (port 53 egress blocked) the system
    resolver answers with a `system_resolver` warning; the public servers get at most two
    thirds of the lookup budget so the fallback still runs when port 53 is silently dropped.
    A public resolver that answers with an error code (SERVFAIL, REFUSED) is not unreachable:
    the lookup fails (`lookup_failed`) without asking the system resolver, which may not
    validate DNSSEC and could pass a name the CA cannot resolve.
    A and AAAA are resolved in parallel, each with the whole 6 s budget, following CNAME
    chains.
  - *Statuses* (`core.DomainDNS.Status`, stored as JSON in `domains.dns_state`): `verifying`
    (not checked yet), `not_found` (`nxdomain`, `no_records`, `cname_dangling`), `invalid`
    (`mismatch`, `no_ingress`, or a probe reason), `proxy_blocked` (a recognized proxy answered
    but not with Berth's challenge: `challenge_blocked`, `https_redirect`, `unreachable`,
    `wrong_response`), `valid` (verification `direct`, `cname` or `http_probe`), `proxied`
    (Cloudflare whose HTTP path reaches Berth), `error` (`lookup_failed`: every family failed,
    or one failed and the other found nothing) and `exempt` (DNS-01 certificate). Only `valid`
    and `proxied` let a first order start.
  - *Classification*: every answer an ingress address, or the chain reaches the CNAME target →
    `valid`. Otherwise the unknown addresses are proven with an HTTP-01-path probe, exactly
    like the CA would: the panel serves a fresh random token from its challenge handler (in
    memory only, removed after the probe) and fetches `http://<host>/.well-known/acme-challenge/<token>`
    pinned to those answers (one probe per address family; non-public/mesh addresses are
    never dialed, no environment proxy, no second DNS resolution, redirects only to the same
    host and path on default ports, `https` certificate errors ignored like the CA does,
    bounded responses). A proof passes as `proxied` when every unknown answer is a
    recognized Cloudflare address (recognition alone never passes), else `valid`/`http_probe`
    (NAT, another CDN or load balancer). A failed IPv6 dial while IPv4 proves is an
    `ipv6_unverified` warning; an AAAA lookup failure while A passes is an
    `aaaa_lookup_failed` warning. Proxied domains carry guidance: keep the challenge path
    reachable over HTTP (no WAF block, no forced HTTPS that loses the path) or use DNS-01.
    Ingress routes `/.well-known/acme-challenge/` to the panel on `websecure` too
    (`berth-acme-tls`), so a proxy's http→https redirect still reaches the panel.
  - *Verifier*: a goroutine of the certificate manager, outside the serialized sync (`syncMu`).
    Every 2 s (and on `DomainsChanged`) it starts due checks; at most 8 checks and 4 probes
    run at once, and further ones wait for a slot instead of failing. Each probe has its own
    8 s deadline, separate from the 6 s DNS budget. Per hostname: a passing check is repeated
    hourly; a failing one backs off 10 s, 20 s, 40 s … up to 1 h; a changed DNS answer or the
    user's Refresh restarts at 10 s (a Refresh within 5 s of the last check returns that
    result). Status changes are logged and audited (`domain.dns_status`, actor empty, meta:
    hostname, from, to, reason; never secrets). A transition to passing wakes the certificate
    queue. The first pass after an upgrade or restart checks every custom domain right away.
  - *Gate*: the sync only reads the verifier's result (or a persisted passing result younger
    than 2 h, so a restart does not delay issuance). A custom HTTP-01 plan without a currently
    valid certificate and without a passing result stays `waiting_dns` with the DNS message
    and never calls ACME. A still valid certificate always renews, whatever DNS says; when DNS
    does not reach Berth the renewal still runs (the CA decides, ACME backoff applies) and
    `domain.certificate_renewal_dns_warning` is audited once per certificate. DNS-01 plans
    (org/project DNS providers, platform wildcards) and generated names are exempt; the panel's
    own names are never gated.
  - *Backoffs are separate*: the ACME failure backoff (5 min doubling to 24 h per hostname,
    surviving delete/re-add) is never reset by a DNS check, so a passing Refresh cannot burn
    the CA's failed-validation limits; `retry_at` shows it.
  - *Upgrade*: `dns_state` is empty on existing rows; the verifier fills it on its first pass.
    Issued certificates keep serving and renewing (never gated); redeploying a service does not
    touch its domain rows or certificates. Domains without a certificate wait for a passing
    check before their next order.
- **Automatic DNS records for custom domains** (`internal/panel/certs/domain_records.go`,
  `record_api.go`; API.md "Automatic DNS records"). When one of the organization's **own** DNS
  providers manages a custom domain's zone (longest zone, as certificate requests match), the
  records the DNS check expects are written through it, so nobody has to open the DNS console.
  Platform providers shared into an organization are never used for this: their credentials
  stand for the platform's zones, not the tenant's.
  - *What is written*: the CNAME alone when there is a CNAME target and the name is not the
    apex, else every A and AAAA target (`desiredRecords` over `DomainDNSChecker.Expected`).
    TTL 60, Cloudflare not proxied.
  - *Ownership*: every record Berth creates is a row of `domain_dns_records` (migration 0092,
    `OrgStore.OwnedDNSRecords`), keyed by the provider's record id. Only those are changed or
    deleted. A name that already has records Berth did not create is left alone: `existing`
    when the check accepts every one of them (any expected form: the CNAME or any ingress
    address), else `conflict` with the records listed. The rows outlive the domain row, so a
    deleted domain's records are deleted on the next pass; a record whose provider was
    deleted, whose credentials no longer open, or that the provider refuses to delete, is
    forgotten and stays in DNS (logged once; turning records off says so in `message`).
  - *Changes*: records are added before stale ones are removed, so the name never resolves to
    nothing; a switch between CNAME and addresses removes first. Records are only created and
    deleted, never edited in place, so no "update record" permission is needed.
  - *State*: `domains.dns_auto` (`core.DomainDNSAuto`): `off`, `no_provider`, `ambiguous`,
    `pending`, `created`, `existing`, `conflict`, `no_permission` (reason `edit` or `zone`) or
    `failed`.
  - *Providers*: Cloudflare, DigitalOcean, Hetzner, and AWS Route 53 use lightweight standard-library
    HTTP clients (`internal/panel/certs/route53_client.go` implements AWS SigV4 signing, XML API
    calls, and the ACME DNS-01 TXT provider with zero `aws-sdk-go-v2` / `smithy-go` dependency,
    guarded by `TestPanelHasNoAWSSDKDependency`); AliDNS, Tencent Cloud DNSPod, and Baidu Cloud
    DNS use their respective provider SDKs. Provider refusals are classified by each client into `certs.ErrDNSDenied`
    (Cloudflare 401/403 and its auth codes, or a zone the token cannot see; Route 53 auth/access
    codes; the AliDNS, DNSPod and Baidu SDKs' access codes), so the UI can say which permission is
    missing. Messages never carry provider responses or credentials.
  - *Passes*: a goroutine of the certificate manager every minute and on `DomainsChanged`;
    passes and member actions take one turn (`customSem`); a pass lists the ingress addresses
    once, starts no domain after 15 s and makes at most 25 provider writes, so a member's
    action (which waits up to 60 s for the turn) is not refused behind it. Records in place
    are read back every 10 minutes; `no_permission` and `conflict` are retried every 10
    minutes and `failed` after 2; a member's Retry (`SetDomainDNSAuto`) runs at once. Changes are audited as `domain.dns_records` (system actor) and
    `domain.dns_auto` (the member).
- **Panel URL** (`internal/panel/panelurl`): one `Provider` holds the effective panel URL,
  updated atomically, with `Subscribe` for changes. It is `https://<active panel domain>`
  when a platform admin switched to one, else `--panel-url`, else `http://<--http>`.
  Everything that builds panel links or checks the panel's own origin at runtime reads it:
  the API (cookie `Secure` flag per request: only a request for a panel hostname without an
  explicit port, i.e. through Traefik's 443, gets Secure cookies, so IP:port access over
  http keeps working; WebSocket Origin check accepts the `--panel-url` origin, the active
  and the pending domain, so a session on the old address survives a switch; tenant domains
  equal to any panel hostname are refused), the gate (`/gate/authorize` login redirects,
  toolbar links, the edge table's `panel_url`), `/install.sh` and join commands,
  GitHub status links (`Public()`: never the listener URL), `BERTH_CONFIG_URL` of containers
  started afterwards, routing (`PanelHosts`) and certificates (`ExtraHostsFunc`). A change
  re-pushes routes and kicks a certificate sync. The agents' gRPC address
  (`--advertise-grpc`) is not a panel URL and never changes with it.
- **Panel domain** (`internal/panel/paneldomain`, `system_settings` key `panel_domain`,
  `GET/PUT/DELETE /platform/panel-domain`, `POST .../switch`, `POST .../dns-check`): a
  platform admin binds a hostname after installing by IP. The DNS check compares the A/AAAA
  answers with the public addresses of online ingress nodes (`public_address`, resolved when
  it is a name, and `public_ip`) and `--public-ip`; saving with a mismatch needs an explicit
  `skip_dns_check` (proxied DNS). Names a tenant or the mesh uses are refused. Saving routes
  the name (the `berth-panel` router becomes `Host(a) || Host(b) …` over the `--panel-url`
  host, the active and the pending domain) and the certificate manager orders it with the
  panel's own names (first in the queue, the same lego path: HTTP-01 through the ACME router,
  pushed to every ingress node, renewed by the renewal loop). Its outcome reaches the setting
  through `certs.Config.OnHostStatus` (pending, failed with the CA's message and the backoff:
  5 min doubling to 24 h, so neither saves nor kicks retry inside it; issued with the
  expiry). The panel URL changes only on `switch`, which needs an issued certificate (the
  admin first opens `https://<domain>` to check; switching on its own would change where the
  admin must sign in without asking). After a switch to a new domain the previous one is
  dropped from routes and certificates (no renewal); while a newer domain waits for its
  certificate, the active one stays. `DELETE` goes back to `--panel-url` or the listener.
  "HTTPS only" (`https_only`, needs an active domain) redirects (308) requests that reach
  the panel by IP, by the `--panel-url` host or by the domain with an explicit port to
  `https://<domain>`; loopback names are never redirected (the recovery path over an SSH
  tunnel), nor ACME challenges, `/api/v1/github/webhook`, `/v1/config` and the gate. HSTS
  (`max-age=31536000`, no `includeSubDomains`) only on https requests for the domain while
  it is on. `berth-panel --reset-panel-domain` (panel stopped) deletes the setting when a
  wrong value locks the admin out. After a switch the GitHub App's webhook URL is updated
  through GitHub's API (`PATCH /app/hook/config`, "Update webhook address" in the GitHub App
  section); its Setup and Callback URLs have no API, so the UI shows the new values to paste on
  GitHub and records when the admin confirms.
- Hostnames without a custom domain: `<service>-<env>.<org>.<base domain>` if a base domain is
  configured, else `<service>-<env>-<org>.<ip>.sslip.io`.
- **Placement-aware generated hostnames** (`internal/panel/hostdns`, `--placement-dns`). The
  organization wildcard `*.<org>.<base domain>` lists every ingress node, so a service that
  runs on one node is reached through the others two times in three, each such request
  crossing regions over the mesh. For the organizations `--placement-dns` selects (slugs or ids,
  `*` for all; empty: off), the panel gives each generated hostname its own A records through
  the platform default DNS provider (`certs.PlatformHostRecords`, TTL 60): the first public IPv4
  address (`public_address`, then `public_ip`) of the serving, in-service ingress nodes that run a healthy, routed instance of the hostname's service in that
  environment; without one, the ingress nodes in those instances' regions. A node serves while
  it is online or inside its reconnect window (`presence.Clock.Serving`, the rule the route
  tables use): a control stream that drops says nothing about the node's public address, and
  taking its records away at once would move a single-region service's name to the wildcard,
  onto the ingress nodes that reach it across the link that just failed. With neither (no
  instance, or every instance far from every ingress) the name has no record of its own and the
  wildcard answers, as before. An exact name always wins over the wildcard, so nothing else
  changes. The set is recomputed every 15 s and 2 s after every route push (a deploy, a scale,
  a move, a node leaving), and new addresses are added before old ones are removed. DNS lag is
  harmless: every ingress keeps routing every hostname, so a stale answer is slower, never
  broken (blue-green handoffs and readiness checks are untouched). Only names this publisher
  created are changed or removed (`system_settings` key `generated_host_dns`, written before the
  first record of a name): a name with A records someone else made is left alone and logged
  once, even when they match, so it is never deleted later. A failed write is retried on the
  next pass. Tenant rows are read through each selected organization's scoped store. At most
  25 writes and 50 lookups per pass; every 10 min owned records are compared with the provider
  in a sweep spread over passes within that budget. A name outside the base domain (after the
  base domain changed) is forgotten with one warning and has to be removed at the provider by
  hand. A failure (no DNS provider) is logged once and hourly while it lasts. Deselecting an organization removes its
  records. A records only: a selected name has no AAAA, so IPv6 clients use IPv4. The domains
  API reports the outcome (`routing`, API.md "Domains") and the service page warns when a
  generated hostname still resolves to ingress nodes in other regions.
- Preview hostnames: `<service>-<env name>.<org slug>.preview.<base domain>` (env name
  `pr-<n>` or `pr-<n>-<repo>`; one label under the per-org wildcard), else the sslip.io form. Hostnames of sleeping or starting previews route to
  the panel's wake page, which redeploys the env's last live images.
- Certificate selection is isolated three ways (`core.SelectCertificate`): a platform
  certificate (`OrgID == ""`) is only offered for domains `UsesPlatformCertificate` admits; an
  organization certificate (`OrgID != "" && ProjectID == ""`) only for domains of the same
  `OrgID`; a certificate carried over from before org-scoped DNS Providers (`ProjectID != ""`)
  only for domains of the same `ProjectID`. One organization's domain can never pick another
  organization's (or platform's) certificate, even with overlapping SANs.

### Response headers and error codes

Every response the ingress answers, or forwards from an app, carries:

- `Server: Berth`.
- `X-Berth-Id: <nodeTag>::<deploymentId>` (`::<requestId>` from the edge). `nodeTag` is the
  first 8 hex characters of SHA-256 of the id of the ingress node that answered
  (`printf %s <node id> | sha256sum | cut -c1-8`), so no node name or address leaks.
- `Server-Timing` from the edge (`internal/agent/edge/timing.go`): `berth-ingress;desc="<nodeTag>"`
  on every edge response, and on a response fetched from the app
  `berth-upstream;desc="<nodeTag of the instance's node>";dur=<ms>`: from the first attempt to
  the instance's response headers, so it includes the mesh hop when the instance runs on
  another node and failed dials to other backends. A request that a far ingress forwards shows
  a large `berth-upstream` and different tags. The app's own `Server-Timing` values pass
  through; `berth-*` values the app sends are dropped, and none is stored in the edge cache
  (a hit carries only `berth-ingress`). Routes Traefik sends straight to the app (no edge) carry
  `X-Berth-Id` only.
- `X-Robots-Tag: noindex` on generated and preview domains only, never on production custom
  domains.
- `X-Berth-Error: <CODE>` on platform errors only. Tenant routes blank it, and the edge strips
  every `X-Berth-*` header an app sends, so an app cannot pass off its own 502 as a platform one.

Every one of those routers (tenant hosts, their `-read` GET/HEAD variant, edge-fronted hosts,
platform pages and the panel itself) also carries `berth-compress` (Traefik's `compress`
middleware: `zstd`/`gzip`, 1 KiB minimum response size). Traefik excludes only `application/grpc`
by itself, so the list names `text/event-stream` and every already compressed media type (images,
fonts, video, audio, archives, PDF). It compresses on every request, which is most of what a
response costs, so the edge compresses once wherever it can (static bundles, and `br` copies in
its response cache, EDGE-CACHE.md) and Traefik passes those through; `br` is left out of
Traefik's list because its level is not configurable and costs several times gzip's CPU. It is
ordered after the headers middleware and
before `retry`, so it compresses the one response retry settles on rather than running again per
retried attempt, and still runs on a substituted platform error page. It is unconditionally on;
there is no platform setting for it. It is never attached to the ACME challenge
router or the bare HTTP→HTTPS redirect (neither has a body), and it never reaches past Traefik:
it rewrites only the Traefik→client leg, so the agent's loopback hop to the edge proxy or the
application, where WAF inspects the plain body, is unaffected.

Platform error pages live under `/_berth/error/` on the panel, for any Host. Traefik uses them
for 502 and 504 (its `errors` middleware) and for the routes that have nothing to serve; the
edge answers with the same pages. A page is one self-contained HTML document (inline CSS, no
external requests, light and dark by `prefers-color-scheme`), or JSON when the client asks for
`application/json`.

| Code | Status | When |
|---|---|---|
| `NOT_FOUND` | 404 | No route for the host |
| `DEPLOYMENT_NOT_READY` | 503 | No healthy instance yet |
| `SERVICE_PAUSED` | 503 | The service was paused by a member ("Pausing a service") |
| `PREVIEW_SLEEPING` | 503 | Preview paused or starting (wake page) |
| `PREVIEW_PROTECTED` | 401 | Protected preview without a sign-in or share link |
| `EDGE_UNAVAILABLE` | 503 | Protected host on a node whose edge proxy is not running |
| `UPSTREAM_ERROR` | 502 | The app did not answer |
| `UPSTREAM_TIMEOUT` | 504 | The app took too long to answer |

## 7. Logs and metrics

- Containers use Docker's `json-file` driver over 3 files capped together at the node cleanup
  log size (default 30 MB per container; older agents keep `max-size=10m,max-file=5`). Docker
  enforces the size; node cleanup enforces the age and trims containers started under a larger
  cap (see Node cleanup). The agent reads logs through the Docker API (`ContainerLogs`, follow + since/tail),
  redacts, and streams them to the panel on demand (`StreamLogs` command, `LogChunk`
  messages). The panel fans them out to browsers over SSE.
  The log viewer copies the current filtered buffer with timestamps, instance IDs and stream
  names. Starting a text selection pauses incoming display updates and automatic scrolling;
  the bounded pending buffer resumes through the existing Continue/Auto-scroll controls.
- Deployment logs (build output, pull progress, start-up output; §3) are streamed the same way
  and also persisted by the panel (last 1 MB per deployment) in SQLite, subject to deployment
  log retention (§3).
- **Runtime log history** (`internal/panel/runtimelogs`): the panel follows every live instance
  (starting, healthy, draining, with a container) with the same `StreamLogs{follow, since}`
  command as the live tail, so the agent redacts each line before it leaves the node (hard rule
  5) and the agent protocol is unchanged. Lines are cleaned (cut at 16 KiB on a rune boundary,
  invalid UTF-8 replaced) and batched (1 s or 2,000 lines) into SQLite in one transaction per
  flush for all orgs (`SystemStore.WriteRuntimeLogs`), each org's part applied in its own scope,
  writing only lines whose service and environment are the org's. A checkpoint per instance
  (`runtime_log_cursors`, migration 0070) survives log expiry and panel restarts and is kept
  even with history off: a stream resumes at the newest collected time (stored or dropped), and
  lines at or before it (nodes apply `since` per second) are dropped; without a checkpoint a
  stream starts at most a minute back. Streams that end without output back off up to a minute.
  Each service and environment may feed 256 KB/s (4 MB bursts) into history and drains, the
  whole panel 4 MB/s (16 MB bursts), and at most 64 MB wait for the writer; the excess is
  dropped and leaves one `[berth] N log lines were dropped` line (`system`, at the last lost
  line's time, never moving a checkpoint) per flush. Retention runs every minute in
  transactions of at most 5,000 lines: lines received more than 7 days ago go, then lines of
  deleted services and environments (migration 0071 removed those cascades so a delete request
  never removes a whole budget), then the oldest lines of every service over 64 MB and every
  org over 512 MB (line bytes plus 128 bytes of metadata, not SQLite pages), found from running
  totals per service and environment (`runtime_log_usage`, kept by appends and deletes) rather
  than by aggregating the table. Panel flags change the defaults; 0 days turns history off
  while drains keep receiving. Search runs SQL keyset pages over
  `(org, service, environment, at, id)` and matches text in Go (Unicode case folding without
  per-line allocation, or RE2, which is linear time), examining at most 20,000 lines, 32 MB or
  2 s per request before handing back a cursor; each user runs at most 2 searches at once and
  60 a minute. SQLite was chosen over DuckDB: DuckDB in Berth is an application protocol
  (`duckdb.writer`), not panel storage, and the edge log history already established this
  receipt-time TTL plus byte budget pattern on the panel's single writer. Search reads the same
  org-scoped store as every other tenant query. History is in `berth.db`, so it is part of
  control-plane recovery snapshots up to these budgets.
- **Log drains** (`internal/panel/logdrains`): org-level OTLP/HTTP (protobuf, gzip) or OTLP/gRPC
  exports, optionally per project and optionally with deployment logs. Export runs on the panel,
  fed by the collector above and by the orchestrator's deployment log (`SetBuildLogHook`, after
  the panel's own redaction), so only redacted lines leave and header credentials stay on the
  panel, sealed with the org DEK (`log-drain-headers` purpose). Each drain has a bounded queue
  (10,000 records; full means drop and count), batches of up to 512 records or 2 s, and retries
  OTLP-retryable failures up to 6 times with full-jitter exponential backoff (0.5–30 s,
  `Retry-After` honored). Endpoints are https only and checked at save time and on every dial
  (dialer `Control` after DNS) against loopback, private, CGNAT/mesh, link-local/metadata, ULA,
  multicast, reserved and NAT64 ranges and the panel host's own addresses; no environment proxy
  and no redirects. Kept header values cannot follow an endpoint to another origin. Counters
  are in memory; the last success, last error time and class are persisted (throttled to one
  write per 30 s unless the class changes).
- Ingress agents scrape Traefik's Prometheus endpoint (`--traefik-metrics`, Traefik flags
  `--metrics.prometheus=true --metrics.prometheus.addrouterslabels=true` on a loopback
  entrypoint) and report cumulative `traefik_router_requests_total` per router in
  `Heartbeat.router_requests`; the panel turns increases into preview `last_active`.
- HTTP monitoring reuses that scrape, with independent `router_http` status counters and a
  successful scrape timestamp/process-start marker. The original preview map remains 2xx/3xx
  only. No MoeJS hook or extra monitoring process runs per request. The agent caps scrape
  input at 16 MiB, 20,000 routers and 100,000 router/status pairs; a truncated scrape is discarded.
  The panel differences per node/router/code, discards baselines after failed scrapes,
  detected process/counter resets or >30-second gaps, and expires disconnected-node baselines after one minute.
  It keeps minute accumulators on the panel receipt clock, sealing flushed minutes so node
  clock skew cannot overwrite history (failed writes retry for at most five minutes), resolves
  domain ownership from the route catalog, accepts only ingress-node data and writes through
  `OrgStore.PutHTTPMetrics` in separate service/environment batches so concurrent deletion
  cannot discard other services' statistics. SQLite migration 0056 stores one compact status-count map per
  service/environment/node/router/minute and cascades service/environment/org deletion.
  `PruneMetrics` includes these rows in the existing seven-day hourly cleanup. SQL aggregates
  nodes/routers before returning points, bounding response memory independently of replica
  count; long-range downsampling also runs in SQLite before maps are allocated in Go. The service Monitoring tab shows observed QPS, requests, 5xx rate and exact status
  distribution only for non-database services with public HTTP domains in the selected
  environment; TCP database access does not enable this section. Resource metrics remain
  available for internal services and databases. The API identifies stale data. See API §Logs and
  metrics for missing-sample and ingress coverage semantics. Panel and ingress agents must
  both support the new heartbeat fields; older agents leave HTTP monitoring unavailable.
- Heartbeat carries node metrics and per-container CPU/mem/net from `ContainerStats`. The panel
  keeps 7 days at 1-minute resolution.
- Heartbeat `memory` (`MemoryBreakdown`) splits the node's used memory by owner: service
  containers (summed from `ContainerStats`), buildkitd (`berth.buildkit`), Traefik, east-west
  proxies and the registry (`berth.system`), the mesh's Headscale (`berth.headscale` or
  `berth.panel-move`, else by container name and image), and the agent's own VmRSS. The panel averages it per
  node and minute into `node_metrics` (same 7-day pruning), adds its own resident set to the node
  it runs on (`isControlNode`), and leaves the remainder as OS and other processes. Agents that
  send no breakdown get totals only; a node that reports no Headscale has none (NULL), not 0.

## 8. Data directories

- Panel: `--data-dir` (default `./.berth/panel`): `berth.db` (platform settings such as the
  panel domain in its `system_settings` table), `master.key`, `ca/`,
  `agent-binaries/` (served at `/downloads/` unless `--agent-binaries` names another directory),
  `plugins/bundled/<version>/` (the WAF plugins of the release archive) and
  `plugins/<name>/<version>/` (signed optional plugin binaries staged by the panel for `waf`,
  `moe`, and `otel`; `berth-waf` is served at `/downloads/plugins/<version>/berth-waf-linux-<arch>`,
  while `berth-moe` and `berth-otel` are served at `/downloads/<name>/<version>/<binary>`),
  `otel/<org-slug>/{traces.db,metrics.db}` (lazy-created, physically isolated per-org
  OpenTelemetry SQLite stores with 90-day / 100 MB default FIFO eviction; excluded from
  `berth.db` and `.bdr` control-plane recovery archives, removed when the org is deleted),
  `updates/` (`pending.json`, `last-result.json`, the staged release, `agents-prev/`; §19) and
  `backups/pre-<tag>-<ts>.db` (the newest 3 pre-upgrade database copies) and `imports/<org>/`
  (staged database dumps, 0700/0600, deleted when the import ends; `--import-dir` moves them;
  not part of the recovery archive).
- Agent: `--data-dir` (default `./.berth/agent`): `node.json` (id, cert, key, ca; 0600),
  `traefik/dynamic/` (0700, files 0600), `traefik/routes-state.json` (last applied version),
  `envproxies-state.json` (last applied `ApplyEnvProxies`, restored at start; 0600),
  `edge-table.json` and `panel-relay.json` (restored before their loopback listeners open; 0600),
  `external-allowlist.json` (allowlists set by `SetExternalAllowlist` since a database
  container was created, by container id; 0600; §14), `otel.key` (0600 HMAC key for
  deterministic per-instance `botel_` OTLP bridge tokens), `otel-plugin.json` and
  `otel-state.json` (bounded 4 MiB persisted OTel uplink queue across disconnects/restarts),
  `ingress-stopped.json` and `stopped-containers.json` (containers an operator stopped, by
  container id; 0600; §3 "Engine restarts and stops by hand"),
  `jobs/` (0700, per-run receipts and permanent removal tombstones, files 0600; §21).
- Panel `gate/` (0700): `signing.key` (Ed25519 seed of the preview gate key, 0600) and
  `previous.pub` (the key before the last rotation). Agents persist the edge table atomically
  before acknowledging routes and restore it before serving protected hosts.

The panel opens every SQLite connection in WAL mode with `synchronous=FULL`. A successful
commit synchronizes the local WAL before the panel discards an agent's execution evidence.
This adds fsync latency to writes, including logs; it is a local persistence contract under
the filesystem/storage's fsync guarantees, without replication or protection from losing the
disk or node.

**Control-plane recovery** (`internal/panel/disaster`, operator CLI): an encrypted `.bdr`
archive combines a consistent SQLite snapshot with an allowlist of recovery material, including
`master.key`, the CA, and existing gate/ACME/registry metadata. An independent recovery key stays
outside the data directory and archive. Restore verifies the manifest and file hashes, database
integrity, CA key pair, optional gate/registry key material, and that the restored master key can unwrap every organization key,
then publishes a new data directory without overwriting a live one. Scheduled S3 backups are
optional. These archives exclude agent receipts, service volumes, project Valkey data and
registry image blobs; those need their own backups. See [Recovery](RECOVERY.md) for commands,
coverage, retention and restore drills. Pre-upgrade SQLite copies alone are not these recovery
archives.

## 9. Phases

- **P0**: single node (panel + agent on one host), orgs/projects/envs/services, git (public or
  token) + Dockerfile/Railpack + image sources, zero-downtime deploys with rollback, Traefik +
  certificates, variables, logs, deployment history, gVisor when available.
- **P1**: multi-node (enrollment, Headscale mesh, scheduler placement, registry, cross-node load
  balancing, offline-node failover; §10), GitHub App (webhooks, installation tokens, PR previews, fork approval, PR
  comments), rolling + canary, preview wildcard certs, preview sleep/wake.
  **GitHub App setup (`internal/panel/github`, manifest.go, install.go, oauth.go, states.go).**
  No flags needed: a platform admin creates the app from the UI with GitHub's App Manifest flow
  (the panel serves a page that posts the manifest to `github.com/settings/apps/new` or
  `/organizations/<org>/settings/apps/new`; GitHub redirects back with a code the panel converts
  through `POST /app-manifests/{code}/conversions`). The app id, slug, OAuth client and owner are
  stored in `system_settings` (`github_app`), the private key, webhook secret and client secret
  sealed with the master key (`secrets.Box.SealCertKey`, AAD `system:github-app|<field>`), and
  swapped into the running `github.App` (`SetCredentials`, an atomic pointer that also drops the
  token, repository and installation caches): webhooks, clone tokens and feedback use the new
  app at once, no restart. Removing it swaps in "no app". Flags (`--github-app-id`, key, webhook
  secret, optional `--github-client-id`/secret) win when `--github-app-id` is set, so headless
  installs stay deterministic; the UI shows them read only. `--github-api-url` and
  `--github-url` point the panel at GitHub Enterprise or an emulator. Requested permissions:
  contents read, metadata read, pull_requests write (the preview comment, and the production comment on open
  same-repository pull requests from a production branch, via the issue comments API), statuses write; events push and pull_request (installation events come to every app).
  Orgs connect accounts with the install flow: install page → Setup URL → GitHub user
  authorization → OAuth callback, where the installation is bound only if it appears in that
  user's `GET /user/installations` (the user token is used once and revoked, never stored), it
  belongs to this app, and no other org holds it (`github_installations.installation_id` is
  unique; another org gets the same "cannot connect" whoever holds it). Each round trip has its
  own state: 256 random bits in memory, bound to the user, the session cookie and the flow,
  single use, 30 min (authorize 10 min); redirect targets are panel paths of the org only. An
  org may hold several installations (personal account and organizations); unlinking one keeps
  it installed on GitHub and disconnects the org's services of its repositories. Installations
  GitHub no longer knows (uninstalled, or of a replaced app) show as "missing" and are skipped
  when listing repositories. Tests run against `githubtest`, a fake that also plays GitHub's
  browser pages (the devserver serves it under `/__github` with `--fake-github`, used by
  `pnpm e2e:real`); `emulate_test.go` (tag `emulate`) checks the app JWT, token scoping and signed
  webhook delivery against vercel-labs/emulate, which lacks the manifest, user-installation and
  repository-listing endpoints.
  **GitLab and Gitea connections (`internal/panel/gitconn`, `gitlab`, `gitea`,
  `gitprovider`).** An org connects an instance with its https URL and an access token (no app
  registration; OAuth is not implemented). The token and a Berth-generated webhook secret are
  sealed with the org's key; the API shows the last four characters. `gitprovider` holds the
  provider-neutral events (`PushEvent`, `PullRequestEvent`, aliased by `github`) and a small
  `Client` interface; `gitlab` and `gitea` implement it and parse their webhooks
  (`X-Gitlab-Token` compared in constant time; Gitea's HMAC `X-Gitea-Signature`). Repositories
  are `core.RepoRef{Connection, ID}`: GitHub's are global (empty connection), a provider's ids
  are unique only per instance, so `services.git_connection_id`/`git_repo_id`,
  `environments.pr_connection_id`, `preview_links.connection_id` and `git_push_heads` carry the
  connection. `POST /api/v1/git/webhook/{connection}` finds the org from the connection id
  (`SystemStore.GitConnectionOrg` returns the org id only; the row is then read through that
  org's `OrgStore`), checks that a push is still the branch head on the instance (no push time
  in GitLab or Gitea payloads), and
  hands events to the same `previews.Manager` as GitHub's webhook (replay protection by
  connection-prefixed delivery id and body hash, stale pushes, fork approval, preview limit).
  `gitconn.Clones` wraps `github.GitTokens` as the orchestrator's clone source: a connection
  service clones the instance's clone URL for its repository id (same host as the connection)
  with the connection's token; `Build.fetch_ref` names the pull/merge request ref that holds a
  fork's head, and `Build.allow_private_host` the one trusted host the agent may reach on a
  private address. Commit statuses and the preview comment go through the GitHub feedback
  outbox, which routes connection services to `gitconn.Manager` (`github.Forge`). Up to 8
  organizations report at once, each its own tasks in order, so an instance that does not answer
  delays only its organization; a report that keeps failing is dropped after 200 attempts (about
  two days). The panel
  reaches instances with a guarded client (public addresses only, no redirects); platform
  admins list trusted hosts (`system_settings` `git.trusted_hosts`) that may resolve to private
  addresses. GitLab builds get a read-only project deploy token minted per deployment
  (`deploy.GitBuildCredentials`, revoked when the build returns, 3-hour expiry as a backstop;
  `Build.git_user` carries its username). Gitea has no such credential, so its builds (and
  GitLab builds whose token may not mint one) receive the connection token. OAuth sign-in to an
  instance is not implemented: an access token of a bot user works for internal instances
  without registering an application, and is not tied to a person.
  Webhook replay protection: a delivery is claimed (`github_deliveries`, 24 h) by its id and by
  the SHA-256 of the signed body, marked done after processing and forgotten when processing
  fails (GitHub's redelivery then runs it again; a claim left `processing` by a restart expires
  after the processing timeout + 1 min). Pushes older than the latest processed push of the
  branch (`repository.pushed_at`, `github_push_heads`) and pushes of the commit a service already
  runs or is deploying are ignored; one repository's pushes are processed one at a time, so two
  delivered together cannot queue the older commit last. Events of a pull request older than the
  latest processed one (by its `updated_at`, kept in the same table) are ignored too, so a late
  `synchronize` brings back neither an older commit nor the preview of a pull request that was
  closed since. A delivery that arrives while the same delivery (id or body)
  is still processing gets 503 with `Retry-After`, so GitHub retries it instead of dropping it
  if the first copy fails. A pull request `synchronize` whose head is already stored is a
  duplicate only when every service of the pull request's repository has a deployment of that
  commit (or the preview waits for approval): the head is stored before the deployments are
  queued, so a redelivery of an event that failed half way queues them. On shutdown the panel
  waits (30 s at most) for accepted events before it closes the store; deliveries that arrive
  once it waits get 503 with `Retry-After` before they are claimed. The preview limit
  (`max_previews`, else the panel's `--max-previews`, default 10; pending and sleeping count) is
  checked before a preview is created or revived, under a per-org lock held until the creation
  it allows (events run concurrently, so two pull requests opened at once cannot both take the
  last slot); over it the pull request gets one comment and nothing is created or put to
  sleep. An event writes the preview row with a CAS on the status and head it read
  (`UpdateEnvironmentIf`), re-reading and deciding again on a conflict, so a `synchronize`
  racing a `closed` never brings the closed preview back (a close that won the race stands).
  The same number caps awake (active and pending) previews: waking
  or approving one past it puts the least recently active ones to sleep. Preview status changes
  are CAS (`UpdateEnvironmentStatus`; approve also checks the head it approves), and traffic
  accounting writes only `last_active`, so none of them undoes another.
- **P2**: roles/quotas/audit UI, compose (compose-go) and templates, project databases with S3
  backups, notifications.

## 10. Multi-node (P1)

Packages: `internal/panel/mesh` (Headscale client, join flow, ACL policy),
`internal/panel/registry`, `internal/panel/install`, `internal/agent/mesh` and the agent's
`meshnode.go`. Everything is optional; with no Headscale and no registry configured the panel
behaves exactly as in P0 (nodes publish on their `--backend-ip`, LAN mode).

Joining the mesh changes the address of new containers only. A container created while the
node published on 127.0.0.1 keeps that address in its instance row and in Docker until it is
recreated. Such an instance serves its own node's ingress and nothing else: other ingress nodes
leave it out of their routes (§6, backend reachability), the east-west proxies skip it, and the
promotion view of a new ingress lists its hostnames as blocked with `loopback_on_node`. The
operator recreates it with the migrate-backend action, per service, when convenient. The panel
never restarts containers because a node joined.

**Resource capacity and team quotas**: `internal/panel/capacity` shares the scheduler's worker
eligibility (online, connected, not excluded for removal or mesh readiness). The panel wires
the same service into the API and preview quota checker. CPU/memory defaults are reported
eligible worker capacity minus a per-node 10% planning reserve, rounded up; explicit platform
and org limits take precedence and are never rewritten by node changes. CPU requests enforce this reserve during placement; memory reservations are a planning budget. No eligible known capacity means zero inherited resource quota.
The API returns the resolved limits and the org's configured footprint, so the web client
does not duplicate quota defaults. Service/preview count defaults remain policy limits.
The inherited budget follows `summary.planning`: in-service workers whatever their connection
state, minus nodes being removed only. Mesh readiness holds back placement, not the budget
(`capacity.Service.Removing`), so a panel start does not momentarily make it zero.

Node resource details are platform-admin-only; org members see aggregate hardware and the
planning budget without other tenants' allocations. Admin allocations sum CPU and memory
reservations for starting/healthy/draining instances, including rollout overlap and
previews, not real-time usage. New instances use immutable deployment-time resource snapshots;
legacy instances fall back to their current service configuration. Available means remaining estimated planning capacity. An
offline, pending, non-worker, excluded, or unreported node contributes no available capacity;
its last known hardware and report time stay visible. Unknown values are null. Hello updates
`capacity_reported_at`; heartbeats update `last_seen` without making the hardware report appear
fresh. See API.md "Quotas" and "Nodes" for the endpoint contract and units.

- **Install**: `GET /install.sh` is a POSIX sh script. Only the panel's own configuration is
  baked in (panel URL, pinned Traefik image, registry address, whether a mesh is required,
  whether http is allowed, and the SHA-256 of each agent binary, computed when the script is
  served from the file on disk), each validated and single-quoted; every per-node value is a
  flag, validated against a strict character set and always quoted (`--data-dir` must be a
  normalized absolute path and not a system directory such as `/`, `/etc`, `/usr`, `/var`,
  `/home`, `/root`). The body is one `main` function called on the last line, so a truncated
  download runs nothing. The panel URL (the effective one, read per request: a switched panel domain counts, §6) must be https unless its host is loopback; with plain
  http elsewhere the installer answers 503 unless the panel runs with `--insecure-http`, and
  then the script prints a warning. It checks root, Docker, `/dev/net/tun` (required with a
  mesh) and `tailscale` (with a mesh), downloads `GET /downloads/berth-agent-linux-<arch>`,
  verifies it against the checksum baked into the script (not one fetched from the same
  origin; `<file>.sha256` is still served for manual checks), installs `/usr/local/bin/berth-agent`
  (and `/usr/local/bin/berth-builder` when served by the panel, verified against its baked-in
  checksum), enrolls (token
  through `BERTH_JOIN_TOKEN`, not argv), writes the registry CA into
  `/etc/docker/certs.d/<registry>/ca.crt` (`berth-agent trust-registry`), starts Traefik on
  `--ingress` nodes (pinned image, host network, :80/:443, API on 127.0.0.1:8082, file provider
  on `<data dir>/traefik/dynamic` mounted at the same path) and installs
  `berth-agent.service`. Join command:
  `curl -fsSL <panel>/install.sh | sh -s -- --panel <grpc> --token <t> --ca-sha256 <fp> [--ingress]`.
  It also sets up gVisor unless `--no-gvisor` (`--gvisor-only` does just that on an installed
  node): runsc from gVisor's signed apt repository, else the release tarball checked against
  its `.sha512`; a `runsc do` probe first (a kernel that cannot run it leaves Docker alone);
  `berth-agent setup-runtime` merges the runtime into `/etc/docker/daemon.json` (backup kept);
  Docker reloads first; if a restart is needed, it requires no running containers, live-restore,
  or operator confirmation (`--yes`). Two runsc containers on a temporary custom bridge must
  resolve the service alias through Docker DNS and exchange HTTP, including on installer
  reruns. A runtime failing this probe is removed; image-download failures remain unverified. gVisor problems only warn: containers then use runc. The shell code is
  `internal/panel/install/gvisor.sh`, shared verbatim with the control-node installer.
- **Control-node install** (`scripts/install.sh`, attached to every release and listed in the
  signed `SHA256SUMS`): one POSIX sh script installs the panel, the local agent (first ingress +
  worker, enrolled with `bootstrap-join.env`), Traefik (same flags as above) and gVisor using
  public versioned R2 release assets or `--from-dir`; no GitHub download token is required.
  It verifies the signature when `minisign` is present and every sha256 before running
  anything it downloaded. Layout: `/opt/berth/berth-panel` in a directory owned by the `berth`
  user (the self-update swaps it in place, §19), `/usr/local/bin/berth-agent` and
  `/usr/local/bin/berth-builder` (root), data in
  `/var/lib/berth/{panel,agent}`, flags in `/etc/berth/{panel,agent}.env` (0600), units with
  `Restart=always` and `StartLimitIntervalSec=0` (the update guard needs restarts). The panel
  runs unprivileged under a systemd sandbox (write access to its data and binary directories
  only; no Docker unless `--registry`); the agent runs as root (Docker, iptables, tailscale).
  Before a domain is bound the panel listens on `0.0.0.0:7000` with no `--panel-url`, and
  `--advertise-grpc <public IP>:7001`; binding a panel domain (§6) moves it to HTTPS.
  Reruns are idempotent (settings kept in `/etc/berth/install.env`, unchanged services not
  restarted, a DB copy before a version change, no silent downgrade); `--uninstall [--purge]`.
- **Container runtimes**: `berth-agent setup-runtime --name runsc --path <bin> [--daemon-json
  FILE] [--remove] [--dry-run]` merges or removes a runtime entry in Docker's daemon.json —
  decode into `map[string]json.RawMessage`, touch only the named entry under `"runtimes"`,
  write atomically (temp file, fsync, rename, fsync the directory) with a `.bak` of the
  previous content, keep the file's mode and owner — so every other daemon.json key and every
  other runtime round-trips untouched. For runsc, merge `--network=host` into runtimeArgs,
  preserving other options. This selects gVisor hostinet **inside Docker's OCI network
  namespace**, not Docker host networking: each environment retains its bridge, firewall and
  published-port restrictions. Network syscalls use the host kernel instead of gVisor's
  netstack; process and filesystem isolation still use gVisor. This tradeoff makes Docker's
  embedded DNS (127.0.0.11) reachable. `--check` verifies both registration and the effective
  network argument loaded in `Info().Runtimes`; an old registration without it is repaired.
  The tagged Docker regression checks DNS, same-environment HTTP, distinct namespaces and
  blocked cross-environment DNS/IP access.
- **Known gVisor behaviours** (investigated 2026-12-09 on Docker nodes with runsc `--network=host`
  and Podman nodes with netstack; labels: *measured* on a real node, *source* read in the
  gVisor, Jellyfin or .NET source, *open* not explained). None needs a platform change, and no
  runsc flag, annotation or mount hint changes any of them.
  - *Memory-mapped files on a volume are charged in full.* A volume is a gofer mount with
    directfs. For a file mapping the sentry asks for the whole mapped range at first touch
    (`Translate` in `fsimpl/gofer/regular_file.go`; the narrower
    `limit_host_fd_translation` option exists but only code inside the sentry can set it, so no
    runsc setting reaches it). *Measured, high confidence:* one touched page of a mapping on a
    volume makes `/proc/meminfo` `Cached` grow by the whole map length (shared or private,
    read-only or not, even beyond EOF; 100 GiB maps tested) until `munmap`; the container
    filesystem and `/tmp` do not do this. The inflation alone never killed a container, and the
    cgroup files inside the sandbox are stubs the sentry does not enforce. What kills is the host
    cgroup OOM killer at the container's limit (the engine reports `OOMKilled`, the panel raises
    `container.oom`): *measured, high confidence* for Meilisearch v1.60.0 (LMDB) on a volume,
    which dies within seconds at a 1 GiB limit and runs at 1.5 GiB and above (3 GiB for ten
    minutes; the panel's memory metric shows 1.4 to 1.9 GB real host memory there). *Open:* which
    host memory that charge corresponds to is not explained. It matches the sentry's first
    1352 MiB, but synthetic mappings of any size reproduce the inflated figures without
    residency or a kill, so it may come from the application's own access pattern. It needs
    `memory.stat` of the container's cgroup on the node. Consequences: storage engines that
    map large files need a larger memory limit than on a plain Docker host and show inflated
    memory figures inside the container. LMDB (Meilisearch, and apps that bundle it) is the
    only case seen to be fatal. Idle, Meilisearch runs at 1.5 GiB; under indexing load (50,000
    documents of about 4 KB in batches of 5,000) it was killed at 2 GiB, also with
    `MEILI_MAX_INDEXING_MEMORY=512MiB`, and ran at 3 GiB (panel samples peaked at 2.1 to 2.4
    GB): *measured*. Give it 3 GiB. Qdrant with `on_disk: true` and
    ClickHouse show wildly inflated figures but were not killed; Prometheus is unaffected.
    Without a volume (container filesystem) Meilisearch needs about 336 MiB.
  - *Netlink route sockets cannot subscribe on Docker nodes.* With hostinet, binding a
    `NETLINK_ROUTE` socket to any multicast group fails with `ENOTSUP` (errno 95); dumps
    (`RTM_GETLINK`) work. *Source and measured, high confidence:* gVisor's hostinet stack does
    not implement interface events (`pkg/sentry/socket/netlink/socket.go`, `checkMcastSupport`),
    and Podman nodes (netstack) accept every group. Berth uses hostinet on Docker so the
    embedded DNS stays reachable; switching to netstack would break service-to-service DNS.
    .NET's `NetworkChange` (event handlers on `NetworkAddressChanged`) needs that
    subscription and throws `NetworkInformationException (95)` at start-up; dotnet/runtime has
    no switch to avoid it. Jellyfin has its own: `JELLYFIN_DetectNetworkChange=false` (*measured*:
    12.4 healthy on Docker and Podman nodes; first-run setup and media libraries were not
    tested). Other .NET apps need an equivalent option or cannot run on Docker nodes.
  - *OpenSearch logs `FSService IoStats Or DeviceStats are Missing` every few seconds* (WARN with
    a `ValidationException` stack trace from its disk usage tracker): the sandbox has no
    `/proc/diskstats`. Harmless; Berth has no setting to hide it. *Measured* in the template
    verification.
  - *OpenSearch and Elasticsearch on a volume* should set `node.store.allow_mmap=false`: they
    map index files, which gVisor charges in full (first item above). The setting is a dotted
    environment name, which variables accept since dots and dashes became valid.
  - *ClickHouse 26.3* exits at start-up (code 246, executable checksum check) under gVisor;
    `skip_binary_checksum_checks` starts it (*measured* in the template verification).
- **ACL policy** (rendered from the node list, pushed only when it changes, every 30 s and on
  node changes): one host alias per node with a verified tailnet IP; ingress nodes may reach
  workers' published port range (Docker's ephemeral range, `32768-60999`, configurable);
  workers may reach other workers' published range (east-west proxies, §11); every
  node may reach the control node's gRPC (and registry) port; ingress nodes may reach the
  panel HTTP port when it listens beyond loopback. Configured standby origins with a literal
  tailnet address (IPv4 in 100.64.0.0/10 or IPv6 in fd7a:115c:a1e0::/48) also open their port
  to ingress nodes only (explicit port, or 80/443 for HTTP/HTTPS); hostname origins and
  addresses outside the tailnet need separately managed reachability. A standby origin is
  plain http only toward a literal loopback, private (RFC 1918, fc00::/7), link-local or
  tailnet address; a hostname or public address must be https (the setting is refused
  otherwise, and the relay refuses such a list on its own).
  Setting changes reach the policy on its next sync. Rules use host aliases, not
  tags, so a removed node loses access at the next push even if deleting it from Headscale
  failed. The control node is the Headscale node owning one of the panel host's addresses.
- **Registry**: one credential pair generated by the panel (password sealed with the master
  key in `<data dir>/registry/credentials.json`; htpasswd bcrypt), TLS certificate from the
  panel CA for the registry IP (`CA.IssueServerCert`, not persisted with the gRPC cert), auth
  and TLS files copied into the container (no bind mounts), storage in a named volume, port
  published on the backend IP only. The container is recreated when the address or material
  changes. Agents write the panel CA (pinned at enrollment) to Docker's certs.d before every
  pull or push with registry credentials. Builds produce the image locally and the agent pushes
  it through dockerd (BuildKit runs in its own container and does not see certs.d).
  The credential is shared by every org, so `RunContainer`/`PullImage` carry `RegistryAuth`
  only for `<registry>/<this org>/<this service>:<deployment>` where that deployment is of this
  service and recorded exactly that image (its build, or the source of a rollback or move).
  The API refuses user images (service create/patch, compose and template imports) whose
  registry host is the panel registry's, or that start with the local-build prefix `berth/`
  (also `docker.io/berth/`), with 422; the orchestrator also fails a deployment whose image
  source starts with `berth/`. Follow-up: per-org pull credentials (a token-auth server in
  front of `registry:2`, scoped to `<org>/*`); htpasswd has no per-repository ACL.
- **Failover**: disconnect triggers a route refresh and east-west sync. The node's backends
  stay in them for the disconnect grace (`--offline-grace`, default 2 min; `presence.Clock`,
  one rule and one clock for HTTP routing and east-west): its containers keep running through
  an agent self-update restart or a network blip, and Traefik's health checks cover the ones
  that are really dead. A one-shot re-render at the end of the grace takes the backends out
  if the node is still away. A node disconnected longer than `--offline-grace` gets a redeploy
  queued per movable service/environment, preserving its live image. Startup grants a fresh
  offline grace to persisted online/offline nodes while agents reconnect; it does not count
  panel downtime against them. For 90 seconds HTTP/east-west routing retains backends last
  seen in the preceding 15 minutes, until reconnect. After that window, or the grace,
  disconnected backends are removed. Store/placement failures retry with bounded
  backoff. Successful enqueue keeps a follow-through timer until healthy replacements are
  live elsewhere; at most three consecutive failed replacements after the loss are queued,
  while an in-progress one is not duplicated. A reconnect cancels pending work and restores
  withdrawn routes. Stateful data is never replaced with empty volumes just
  because a node is unreachable. Moving such data requires the source to reconnect or an
  operator-managed restore. Existing healthy replicas continue serving. Ingress DNS and
  database-primary election are separate; a dead ingress IP still needs an external load
  balancer or DNS health management. GET/HEAD tenant routes have a two-attempt retry and a
  three-second backend dial timeout; other methods are not automatically replayed.
- **Removal**: `DELETE /nodes/{id}` also deletes the node from Headscale and drops it from the
  policy. Before its certificate is revoked the orchestrator (`NodeRemoved`) stops its containers
  while it is still connected, marks every instance on it `stopped` (whether or not it answered:
  nothing waits for a node that is gone, so routes, external port holds and a stateful service's
  single-copy guard release), drops its cleanup queue, and queues one redeploy per service that
  ran there (closed or sleeping previews and deleted services excepted). Volumes on the machine
  are not touched (the data may be wanted; the operator removes it); `DeleteNode` unpins external
  access and the next deployment of a service with volumes releases its volume pin with a
  warning and starts on new, empty volumes.
- **Multi-ingress routing**: routing renders one document per ingress node. The control node's
  (the node whose backend IP is one of the panel host's addresses; loopback on a single host)
  differs from the other ingress nodes' in two places, the panel backend and the passthrough
  routes, and every document differs in which backends it lists:
  - *Backend reachability* (`routing.ReachableFrom`, `Options.NodeID`): an instance published
    on a loopback address (`core.LoopbackBackend`) is reachable only from the node that runs
    it. The document of any other node leaves it out, in the Traefik servers and in the edge
    backend table alike. A hostname whose every backend is left out gets no router on that
    node, so the catch-all answers 404 rather than a 503 from a server the node cannot dial.
    Containers get a loopback address when they were created before their node had a mesh
    (or LAN) backend address, and keep it until they are recreated: agents never re-publish a
    running container. The migrate-backend action (`POST
    /orgs/{org}/services/{service}/migrate-backend`, `deploy/migrate.go`) queues a deployment
    with trigger `migrate` that reuses the live image and recreates only those instances, on
    their own node: one at a time for a service that may run several copies (the new copy is
    routed before the old one leaves, the others keep serving, a failure leaves the old copy
    routed), through recreate for a stateful single-copy service (it stops once, the API asks
    for `confirm: true`), through the cluster procedure for a clustered database (whose proxies published on loopback
    are replaced too, by every deployment, even with a current configuration). Instances
    on a mesh address are never touched. Nothing migrates on its own when a node joins the
    mesh. Several replicas of a service do not imply several nodes.
  - *Panel backend* (UI, wake page, ACME HTTP-01 answers), from `--http`:
    `127.0.0.1:7000` (default) → every Traefik uses loopback, which only works on the control
    node (a warning is logged per other ingress node); `<control mesh IP>:7000` → every Traefik
    uses the mesh address (the recommended multi-ingress setting; the ACL opens the port to
    ingress nodes); `0.0.0.0:7000` → loopback on the control node, `<control mesh IP>:7000` on
    the others (keep the port firewalled from the internet). Upgraded ingress agents put a
    readiness-probed local relay in front of that origin plus configured standbys; legacy
    variants use the origins directly with active health checks (see the relay section below).
    The panel trusts the mesh address of every online, connected ingress node as a forwarding
    proxy (the set is refreshed within 10 s of a node connecting or leaving), so
    `X-Forwarded-For` from an ingress node names the client for login limits and device
    cookies instead of lumping every user behind that node together; `--trusted-proxy` adds
    other proxies and `--trusted-proxy none` trusts nothing, ingress nodes included.
  - *Headscale and DERP* (`--headscale-public-host mesh.<domain>`, `--derp-host derp.<domain>`,
    `--headscale-tls-backend host:port`, default the host:port of `--headscale-url`): TCP
    routers `HostSNI(<host>)` with `tls.passthrough: true` on `websecure`. In the control
    node's variant they lead to Headscale (it, its DERP and the STUN port all live there, so
    these names should resolve to the control node). In every other ingress node's variant
    the same names lead to the control node's ingress (`<its public IP>:443`), so a name whose
    record still points at another ingress node (the old panel's machine after a panel move)
    reaches Headscale too; STUN, being UDP, does not. Agent endpoints of the form `name:443`
    are passed through the same way, to the panel's gRPC listener
    (docs/CONTROL-PLANE-OVER-MESH.md "A third path"). Without a control node that is an
    ingress node with a known public IP the other nodes get no such router. Traefik checks TCP routers before HTTP routers on the same
    entrypoint, so they share :443 with every HTTP route. Passthrough for the control endpoint
    too, not an HTTP router: Headscale terminates TLS itself on one listener for both the
    Noise control protocol (`POST /ts2021` with `Upgrade: tailscale-control-protocol`) and
    DERP (`Upgrade: DERP`); Traefik's Go reverse proxy would forward those upgrades, but
    passthrough leaves nothing to get wrong (no HTTP/2 or header rewriting between client and
    Headscale, DERP keeps its certificate-embedded fast start) and needs no second plaintext
    listener. Headscale needs a certificate for both names; with Let's Encrypt use
    `tls_letsencrypt_challenge_type: TLS-ALPN-01`, which works through the passthrough
    (HTTP-01 on :80 belongs to the panel's ACME route).

### Node roles, drain and moving the panel

Columns `nodes.builder`, `nodes.cordoned`, `nodes.arch` and `deployments.image_arch`
(migration 0043). Roles are admin-owned (`PATCH /nodes/{node}`, `SetNodeScheduling`): `UpsertNode`
and `UpdateNodeIfSerial` never write `worker`, `builder` or `cordoned`.

- **Schedulable** = worker, not cordoned, online. A cordoned node is still a placement candidate
  when listed in `only` (volume pin, external-access pin, an image that exists only there), so
  stateful services keep running on it until their data moves.
- **Build node**: online, not cordoned, worker or builder; builders first, then the node with
  fewer builds of this panel under way (`BuildOpts.InFlight`), then most free memory.
  Without a registry the image stays on the build node, so only workers qualify
  (`BuildOpts.NeedWorker`). The queue's "no worker" check and offline failover also need a worker.
- **Architecture**: Hello reports `GOARCH`. With a registry and one worker architecture that
  differs from the builder's (an arm64 Mac mini building for amd64 servers) the panel sends
  `Build.platform` and BuildKit cross-builds (binfmt/QEMU on the build host). The agent echoes
  `BuildResult.platform`; a mismatch fails the build ("update its agent") instead of shipping a
  wrong-arch image. On mixed clusters the build is native and placement is restricted to workers
  of `deployments.image_arch` (`ArchNodes`; nil = no restriction). Rollbacks and failover moves
  carry the arch. GitHub Actions builds use `linux/arm64` when every worker is arm64, else amd64.
- **Drain** (`POST /nodes/{node}/drain`): cordon, then `queueMoves` for every stateless service
  with an instance there; services with volumes or a reserved external port stay and are
  reported. Nothing is stopped by the drain itself: the move deployment replaces the old
  instances like any rollout.
- **DNS and placement** (`internal/panel/dnscheck`). Every ingress node reaches every backend
  over the mesh, so a hostname that points to any ingress works. With deployment regions a
  service may run on one node only, and a hostname that points to an ingress in another region
  is then served across regions on every request. `dnscheck` is the one place that relates DNS
  to placement: `Ingresses` (the ingress nodes and their public addresses), `PlacementOf` (the
  nodes and regions a service's serving instances are on), `Relation` (an ingress is `local`,
  in the `region`, or `remote` to the service), `Assess` (which ingress nodes a hostname's
  answers point to, whether that crosses regions, and the nearest ingress nodes to point to
  instead) and `Classify` (an answer against one expected address). A crossing is reported
  only when an ingress near the service exists, and never blocks anything. Regions are optional on
  a node: where neither side has one nothing is called far, so a cluster that does not use
  regions gets no findings. An ingress whose public address is a DNS name is not judged. It is used by: the
  ingress upgrade's records (`placement`, `runs_on` per hostname, and its DNS check), the
  placement plan of a region list, saved or being checked (`dns`, warning `dns_cross_region`),
  a service move's node list (`dns_cross_region`, `dns_recommended` per target node), and a
  domain's DNS targets (`region`, `placement`, nearest first). The answers are those of each
  domain's last DNS check; none of these looks a name up again.
  The checks that do look names up share the rest: `NodeHosts` and `Resolve` (a node's public
  addresses, an override that is a DNS name counted as what it resolves to) and `Compare`
  (answers split into ingress addresses and others, and whether the others are all a
  recognized proxy's). A custom domain's check before its certificate (`certs.DomainDNSChecker`),
  the panel and storage domains (`paneldomain.CheckDNS`) and a database's external hostname
  (`dns-check` of external access) enumerate and compare through them. Each keeps its own
  verdicts on top: the HTTP-01 probe and CNAME rules, online ingress nodes only, the
  database's own node as the target.
- **Move one service** (`POST /orgs/{org}/services/{service}/node-migrations`, migration 0076,
  `deploy/service_migrate.go`): a platform admin moves one service with volumes to a node they
  choose, through the same `moveStateful` as a take-offline (stop the writers, copy and verify
  every volume, then commit the volume pin and the destination's deployment in one
  transaction; the same rollback rules). What differs is in `moveSpec`: the destination is the
  chosen node (an online, in-service, uncordoned worker with room for every replica of the
  service at once: the CPU reservations of the whole group through `ReservePlace`, since a
  volume keeps all copies on its node; a take-offline picks its destination the same way,
  `roomFor`; and of the image's architecture when both the live deployment's `image_arch` and
  the node's `arch` are known, `core.ArchMismatch`, which a take-offline also applies to its
  candidates; checked when requested
  and again once the service's deployments are held), nothing touches the node's offline state,
  and the commit also adds the destination's region to a region-limited service's
  `deployment_regions` (a volume node outside them never deploys); a rollback after the commit
  restores the list. The service is down from the stop until the destination is healthy:
  volumes are node-local and never have two writers. The row in `service_migrations` records
  the step reached, so a panel restart settles a running move from the volume pin: still on
  the source, no destination was ever started and the service is deployed there again; on the
  destination, its queued deployment starts it and the source volumes are kept. One service and
  environment has one running move (a unique index), a take-offline leaves a service that is
  being moved to its move, and a node being taken offline is no source. After a done move the
  source volumes stay for `MigrationRetention` (72 h) and are then removed by
  `sweepMigrationSources`, under the lock a new move needs to start and only while the volume
  pin is elsewhere: the names are the same on every node, so after a move back they are the
  live data. A move back within the retention first removes the kept copy on its destination,
  because an import refuses a volume that exists.
- **Take offline** (`POST /nodes/{node}/offline`, migration 0048): an administrator confirms
  the exact node name. The last connected in-service ingress cannot be taken offline; another
  ingress must be configured and DNS moved separately. Command jobs refuse cordoned or
  administratively offline nodes both when prepared and when dispatched. The node is cordoned
  and its persisted state becomes `moving`; progress
  is reported per service/environment. Healthy source instances continue serving until their
  replacement is ready or a stateful copy must stop its writers. Volume transfer streams a tar
  through dedicated mTLS RPCs, bound to source/target identities and a random transfer token; SHA256
  and byte counts must agree. A transfer has no total time limit: `MoveVolume` ends one in
  which no chunk moved for `volumeStallLimit` (10 min; from the source or on to the target,
  also while the agents attach and while they verify after the last chunk) with
  `core.ErrVolumeStalled`, and the caller's context cancels it. The bytes that reached the
  target are reported through `core.WithVolumeProgress`: a migration writes them to its row
  (`copied_bytes`, every `ProgressInterval`, 5 s), a take-offline to its report item; the
  total is not known before the copy ends, because the archive is streamed, not measured. The agent uses an unstarted helper container
  with a named volume, never a host bind mount or shell command. Source volumes remain intact;
  every preexisting target is refused, including empty volumes. Volume pins, single-member
  database member pins and external-port reservations move with the service. Destination pins
  and its queued deployment commit together after copying; safe source recovery commits its
  pins, failed-node state and queued deployment together. Port moves retain the latest saved
  allowlist and enabled state. Replicated
  databases and managed object storage require their own replication migration and are
  reported as blocked. Unsupported/failed items prevent a successful `offline` state.
  Before a destination has started, a failed copy can restore the stopped source. Once a
  destination instance exists, it may have newer writes: its data and pins remain authoritative,
  and the source stays stopped for explicit recovery. Each service whose data moves is recorded
  in a `service_migrations` row like a single move (step, destination, volumes, `dormant`: the
  service ran nothing when the move began; `created_by` empty, no `source_cleanup_at`: what a
  take-offline leaves on the node is kept), which is what a restart reads. A panel stop is
  treated like a crash: `moveStateful` neither reports nor rolls back once the run context
  has ended, so the store holds the last committed step. On the next start
  `RecoverNodeOffline` continues every node still `moving` (`resumeOffline`): it waits for the
  node and a destination to reconnect (`OfflineResumeWait`, 5 min), closes the interrupted
  rows and plans again from the store. That makes continuing safe to repeat: a service whose
  pin has switched is no longer on the node and is not moved again (its queued deployment
  starts it), one still on the node is moved from the beginning (the copy restarts; what the
  interrupted copy left on a destination is removed before the next import, `clearKeptCopies`),
  and one that runs nothing because a move stopped it and never finished is started on its
  destination (`wasStoppedByMove`: its newest move left this node, failed before the switch,
  was not dormant, and no deployment went live since), while a sleeping one stays asleep. The
  node stays `moving` until then, so a second take-offline, bringing it online and a single
  move from it are refused; `RecoverServiceMigrations` leaves those rows to it. When the node
  or a destination does not come back in time the node becomes `failed` and the stopped
  services are deployed on it again (the failed state allows a start where the volumes are);
  taking it offline again retries. Per-item reports are in memory and are rebuilt by the plan.
  A Git or Worker service whose image was built on the node without a registry is rebuilt on
  another worker at the same commit (the old instances serve until the replacement is live,
  as in a drain). A replicated Postgres, MySQL, Redis, MongoDB or libSQL (D2) is evacuated by a
  redeploy that treats the node as outside its regions (see "Deployment regions"). A database's members, not the service's bootstrap volume pin,
  say whether it still has data on the node.
  **A single copy moves by replication too, while it runs.** A Postgres, MySQL, Redis or MongoDB
  with one member (`replicas` 1: what a default database is) that is healthy on the node does not
  stop for a volume copy, whose outage grows with the data (measured: Postgres with 120 MB 13–22 s,
  MySQL with 100 MB about 59 s). `moveStateful` (`replicatesSingleCopy`) queues the same evacuation
  redeploy as for several members: a second member starts on another eligible worker and copies
  the primary through the engine's join path, the primary is switched over (proxies hold queries
  for Postgres and MySQL, `FAILOVER` for Redis, a step-up for MongoDB), and the member on the
  node is removed, ending with one member on the new node and the saved `replicas` unchanged.
  Clients wait only for the switchover. The old member's volume stays on the node, as in a
  scale-down. A member that ends with ordinal 1 is a valid single member (the "member
  reconciliation" blocker applies only to one that does not run); the service's volume pin follows
  the remaining member (`followVolumePin`), so neither the node left behind nor the placement
  evaluator reads a stale pin, and `planOffline` lets the members, not the pin, decide for every
  database that has any. The volume copy remains for: a copy that does not run (stopped, failed,
  asleep: nothing to replicate from), a database that is not replicated (a one-member project
  Valkey, a D2 without replicas, other engines), a single container that never ran as a member
  (it becomes member 0 by a restart in place, which a node being taken offline refuses: one
  deployment makes it member 0), a database whose external-access port is reserved on the node
  (replication does not move the reservation), a service migration (the node is not being taken
  offline) and a redeploy that fails before it changed anything (no capacity for a second member,
  the primary published on loopback, ...): then the volume is copied and the item's reason says
  why. A redeploy that fails after it changed something (a member was added) fails the item
  without copying: the old member keeps serving, and taking the node offline again continues
  from the members that exist (several members, so the multi-member path). PITR archiving follows
  the primary through its tick, as for any switchover. The stop step tolerates instances the rolling
  replace already retired. Bringing the node online restores the cordon the administrator had
  before the take-offline; a retry keeps what the first attempt recorded (after a panel
  restart, unknown, which leaves the node uncordoned), so a failed attempt's own cordon is
  never restored.
  Bringing a node online clears its state and cordon; workloads already moved stay where they are.
- **Panel endpoints** (system setting `agent_endpoints`): addresses agents dial before `--panel`.
  The panel pushes `SetPanelEndpoints` on change and on Hello when the agent's list differs
  (pushes to one agent are serialized and re-read the setting, so the last one wins); the agent
  persists `panel-endpoints.json` (0600), applies it on the next dial, rotates through the list
  on short sessions and keeps `--panel` last, so a bad list never strands a node. Before each
  stream the agent takes every listed address's connection out of gRPC's reconnect backoff
  and dials them together, opening its one stream on the first that completes the TLS
  handshake within the dial budget (10 s); a dead or blackholed address never delays a live
  one, and a panel back on its old address is reached within about two budgets, not after
  gRPC's backoff (up to 2 min) with its stale "connection refused". Endpoint hosts
  are added to the listener certificate's SANs. The CA must be the same on both panels (it is
  in the `.bdr` backup), which is what makes a new address trustworthy to existing agents.
  Planned move: restore the backup on the new machine and start it with `--standby` (it takes
  no request and no agent), add its address, wait until every node reports it, stop the old
  panel, restart the new one without `--standby`; agents fail over within one reconnect.
  RECOVERY.md has the runbook.

### Deployment regions

A node's `region` (`PATCH /nodes/{node}`, admin-owned, also used by geographic routing) is the
only region data. A service carries `deployment_regions` (migration 0075, JSON array column
`services.deployment_regions`, default `[]`), an ordered allow-list of node regions. `[]` is
**Auto**: placement is exactly what it was before regions existed (no filtering, no
region-aware spreading). A non-empty list is a hard constraint added to every other one
(architecture, cordon/maintenance/offline state, isolation, image availability, volume and
external-access pins, CPU reservation, database member rules); it never adds replicas.
Validation: each entry matches `core.ValidRegion` and is non-empty, duplicates are dropped
keeping the first spelling, at most 16, and a region not already saved must be the label of
at least one current node. Already-saved regions whose nodes were relabelled stay valid (they
simply have no node). Every environment of the service, previews included, uses the same list.

**One enforcement point.** The scheduler reads the constraint from the context
(`scheduler.WithRegions`, plus `scheduler.WithExisting` for copies already placed by the same
operation). `run.execute` sets it from the freshly loaded service before anything is built or
placed, so every placement inside a deployment inherits it: first deploy and redeploy,
scale up/down, every strategy's batches, predeploy jobs, rollbacks and promotes (they load the
current service, so the current list applies), config redeploys queued by drain, node loss
(failover), node removal and admin moves, previews, and database member placement. The
node-offline destination choice (`offlineTarget`) sets it from the service it moves and only
considers in-region destinations: with none the item fails (reason names the regions) before
anything is stopped or copied, so the service stays on the node with its data. A rolling
migrate-backend recreates instances on their own nodes, so an instance on a node outside the
list fails it before anything starts, with a hint to deploy normally (restart mode places
through the normal path). Inside
the scheduler the constraint filters `candidates` (so `Place` and `ReservePlace` with CPU
holds), `WorkerArchs` (cross-build platform), and `BuildNode` only when the image must stay on
the build node (`NeedWorker`, no registry). A node listed in `only` (volume pin, external pin,
image present only there) is still removed when it is outside the list: pins never override
regions; the run then fails with the reason instead of silently running elsewhere.

**Spreading** (only with a non-empty list): each replica goes to the selected region with the
fewest copies of this placement (counting `Existing`), ties to the region listed first; inside
the region to the node with the fewest copies, then most free memory, then id. Nodes that do
not fit (memory estimate for `Spread`, CPU budget for `ReservePlace`) are skipped, so capacity
can concentrate replicas in some regions; when nothing fits the existing rules apply within
the selected regions only (memory: least-loaded node still takes it; CPU: the placement
fails). Rolling batches pass the nodes of earlier batches as `Existing` so a deployment with
two replicas and two regions ends with one per region even with one-replica batches.

**Errors** are deployment errors (shown with the deployment) wrapping `scheduler.ErrNoNode`:
`scheduler.ErrRegionUnavailable` (no online, schedulable worker in any selected region),
`scheduler.ErrRegionCapacity` (in-region workers exist but none has CPU room), and
`scheduler.ErrOutsideRegions` (every pinned candidate is outside the list). The deploy layer
adds the pin context: volumes on node X in region R (data migration required), the external
access port on node X, the image present only on node X (redeploy from source or configure a
registry). Without a registry a Git build must run on an in-region worker; a service with
volumes must build on its volume node, so an out-of-region volume node fails before the build.

**Existing workloads.** Saving a list never stops or moves anything; placement changes apply
at the next deployment. `internal/panel/placement` evaluates a service against a list (saved
or proposed) for the API: the instances and region distribution of an environment, the volume
node and region, database members, external-access pins, warnings, and one requirement over
all environments:

- `none`: everything already runs inside the list (or the list is Auto).
- `redeploy`: stateless instances run outside; the next deployment replaces them in-region.
- `replication`: a replicated PostgreSQL, MySQL, Redis/Valkey (more than one member for the
  platform Valkey), MongoDB or libSQL (D2 with replicas) has members outside. The next deployment moves them through replication
  (below). Saved.
- `data_migration_required` (PATCH answers 409, nothing saved): a node-local volume of a
  non-replicated service (stateful apps, `volume_overlap` apps, single-copy databases such as
  one-member project Valkey or D2, local DuckDB), an external-access port, members of a
  or the volumes of a database with no member and no running copy
  (a stopped or failed single copy: replication has nothing to copy from, so member 0 would
  start on an empty volume) are on a node outside the list. A volume pin that was never
  recorded is judged by the newest copy that did not fail, as the deploy path pins it. Berth has no per-service volume
  move; the node-offline move (§10 "Node roles") is the only volume transfer and it is
  node-wide. A region change therefore never releases a volume pin and never starts a
  service on an empty volume.

Multi-region selection on a non-replicated service with volumes is allowed but every copy runs
on the volume node (warning `volume_single_region`); fewer replicas than selected regions warns
`replicas_below_regions`; a selected region without a schedulable worker warns
`region_unschedulable`. A node whose region label changes is handled the same way: running
instances stay, the evaluator reports them as outside, the next deployment (or failover)
places in-region.

**Replicated databases.** Members are placed through the same constraint, region-first
counting the members that stay (`scheduler.WithExisting` with the in-region members' nodes;
the free-node and mesh-address preferences still apply inside the regions). A deployment
whose members are partly outside the list (the `replication` requirement) counts only
in-region members against `replicas` and runs: in-region scale-down beyond `replicas` (never
the primary), replace in-region replicas, add in-region members until there are `replicas` of
them (each copies the primary, so total members temporarily reach in-region + outside, at most
five), switch the primary over to an in-region replica on this version when the primary is
outside (one switchover, as in every replicated deployment: PgBouncer/ProxySQL hold queries,
the agent forwarder makes clients reconnect), then remove the outside members (`leaving`,
stop, delete the member row); their volumes stay on their nodes, like scale-down. Outside
members are never recreated and no proxy is created or recreated on their nodes; proxies left
there are retired after the members (drain period, then stopped: their clients reconnect once
through the remaining proxies). A replicated Redis in forwarder mode (§11) is decided again once
the outside members are gone, over the members that remain; the dataplane of a node outside the
list never reserves or serves its external TLS port (an outside primary's node included), which
the in-region primary's node serves after the evacuation. Before changing anything the deployment fails when the total
would exceed five members, when the selected regions cannot run the members to add now (the
scheduler's region error), when the external-access port is reserved on a node outside the
list (the API's `external_access` conflict), and when an outside primary is published on
loopback (it could only be republished by a restart in place). Any failure before the
switchover leaves the outside primary serving and the new members as replicas, so a retry
continues; without an in-region replica of this version to switch to the outside primary is
never restarted in place. The one exception to "never on an outside node" is bringing the
serving primary back on its own node and volume, which is not a new placement: a stopped
primary recovered at the start of a deployment, the old primary after an aborted Postgres
switchover, and a single-copy database becoming member 0 on its own node (then moved as
above). Automatic promotion after a node loss (Redis/Valkey, libSQL) always takes the most advanced
replica, inside or outside the list (a lagging in-region replica would drop writes the others
already have, and they resync from it); the regions only break a tie, the preferred region
(below) first, then any listed region, then the lowest ordinal. The next deployment
moves an outside primary into the regions by a switchover, which loses nothing. **Preferred primary region.** The first entry of `deployment_regions` is the region the
primary belongs in; there is no separate setting, the list's order already decides which region
a new member goes to first. Every deployment of a replicated database replaces the primary by a
switchover, and the target is chosen as follows (`cluster.switchTarget`): a replica of the new
version that streams from the primary (status `replica`, ready) **in the preferred region**,
lowest ordinal first; without one, any such replica, lowest ordinal first (a database whose
list is `[]` picks by ordinal only, as before). Preference never overrides readiness: a replica
that is not ready is never the target, whatever its region. After the rolling update
(`cluster.returnToPreferred`) a primary that is in the list but not in the preferred region is
moved back by a second planned switchover as soon as a ready replica of the new version runs
there, so a database with a single member in the preferred region (two members in two regions)
also ends every deployment with its primary there (two short switchovers per deployment instead
of a primary that flips between the regions on every deployment). When no replica in the
preferred region is ready the primary stays where it is and the deployment says so; a later
deployment moves it. The move back is optional: if its switchover fails and the primary stays
where it was, the deployment still goes live with an event saying so, and the next deployment
tries again (a failure after the primary changed is an error as before). A database with two
members in the preferred region ends the deployment after one switchover. Changing the order of the list and deploying moves the primary the same
way (a planned switchover, nothing is lost), and so does the next deployment after a failover
that promoted a replica elsewhere. All engines use the same selection (PostgreSQL, MySQL, Redis/Valkey,
MongoDB through `replSetStepUp` on the chosen member, libSQL); MongoDB elections after a crash
are not biased, they are corrected by the next deployment. A primary outside the list is
evacuated as before. Nothing here changes automatic failover: it takes the most advanced replica
and the regions only break ties.

A MongoDB replica set is evacuated like the SQL engines
(§16b "MongoDB elections" has the replica-set rules the flow keeps), and so is a replicated libSQL (D2)
(see "D2 replicas" for what its members do). The deployment a libSQL failover queues (the recorded
primary still runs as a replica) is the exception: it restarts the members where they are, even when the
move would be refused (the member limit, no capacity in the regions), so the failover
completes first and the next deployment moves them.

### Panel HTTP relay and agent listener handover

On upgraded ingress agents, Traefik's panel service points at the node-local relay
(`${BERTH_PANEL_RELAY_URL}`, `--panel-relay` defaults to `127.0.0.1:18091`; `off` disables it).
`ApplyRoutes.panel_relay` supplies the
node's primary HTTP origin plus up to eight configured standbys (`panel_http_backends`). Only
origins whose `/api/v1/healthz` returns 200 are eligible. The first healthy origin wins in
configured order (primary, then standbys). An origin leaves rotation at once on an explicit
non-200 readiness answer (draining, standby) and only after three consecutive failures to
reach it (request dials and unanswered probes count together): one refused or timed-out dial
is network noise, and moving a request on it would hand a write to the next panel, another
SQLite writer. This preference is still not writer fencing; `--standby` below is. New requests
wait during a bounded gap with no healthy panel; queue exhaustion, cancellation and timeout
return errors. Catchall error-page requests fail fast rather than taking panel queue slots;
protected sleeping-preview wake requests use the relay too. A request
that might have reached an upstream is never replayed; only a proven dial failure can select
another backend. Forwarded metadata and Host survive the extra hop. Keep-alive reuse to the
upstream is disabled. Older agents receive a direct backend pool with active health checks.

SIGTERM marks panel readiness 503 before a two-second drain window. Runtime dependencies stay
alive until HTTP has drained. The relay's backend list and the preview edge table persist in
private agent state files. On supported Unix systems agent self-update duplicates loopback
listeners before shutdown and passes the sockets into an in-place exec, so new connections
can wait in the kernel accept queue while the agent restarts. Listener names in
`BERTH_LISTEN_FDS` accept listening sockets only; the forwarder's listeners, established
sessions and DNS sockets travel as named bundles whose state is in a sealed anonymous memfd
(`BERTH_HANDOVER_STATE`, Linux only), between dataplane binaries and, once, from the in-agent
forwarder to the dataplane or back (§11 "Dataplane process"). The descriptors are made
inheritable only for the exec, under `syscall.ForkLock` (no helper process forked meanwhile
inherits them), and only for a binary that knows the variable (its name is in the binary): an
older binary would inherit sockets it never closes, so they are closed instead. Existing upgraded WebSocket/SSE
connections may still disconnect and require client reconnect; bounded queues do not create
replication or make an arbitrarily long outage seamless. Before it hands a listener over, a
server closes its idle keep-alive connections for up to 300 ms (`internal/agent/handover`), or
Traefik would write a request to a connection that is about to go. `install.sh` upgrades a
running agent the same way: it sends SIGUSR2 when both binaries know it and falls back to
`systemctl restart`. For the restarts that remain (a changed unit, a crash), routes whose
service is the node's edge or panel relay end with the middleware `berth-restart-wait`, which
redials for about 10 seconds. The independent operator-managed
handoff proxy remains available for an explicit pause/drain/final-snapshot workflow.

A panel migration remains single-writer: never run the old and new SQLite panels concurrently.
The copies of a moved or restored panel share a CA, so every node trusts each of them; three
mechanisms keep one writer (`internal/panel/disaster/fence.go`, `agentsrv/epoch.go`):

- **Lock.** A writing panel holds `<data>/panel.lock` (flock, dropped when the process ends):
  one process per data directory. A standby does not take it.
- **Retirement.** `berth-panel backup --final` writes `<data>/retired.json` before its
  snapshot. The running panel sees it within seconds and stops; the archive is made once the
  lock is free, so nothing is written after it. A retired directory's panel only answers 503
  `retired` (before it opens the database), whatever starts it: a reboot, systemd's restart.
  The marker is not in a backup; a failed final backup removes it; `berth-panel retire --undo`
  gives up a move whose new panel was never promoted.
- **Epoch.** The system setting `panel_epoch` (1 when unset) is raised by every `restore`.
  `HelloAck.panel_epoch` carries it with the CA key's signature; an agent keeps the highest in
  `panel-epoch.json` and presents it in `Hello.panel_epoch`. A panel that meets a proof of a
  higher epoch refuses the node before saving or sending anything, adopts no node from then
  on and retires its own data directory. The signature is what a node cannot make up: only
  panels hold the CA key. An agent also leaves a panel whose acknowledged epoch is lower than
  the one it follows. Agents from before epochs present none and are protected by the lock and
  the retirement only.

A restored panel does not know which nodes are down and which have not found it yet. From its
first start it holds for `--restore-grace` (30 min; `panel_restore_hold`): `ResumeFailovers`
arms no failover before the hold ends and `presence.RestoreHold` keeps those nodes' backends in
the routes and east-west proxies, whatever their last-seen time in the snapshot. A failover of
a node that still runs would start second copies and promote replicas next to their primaries.

The node page drives a move with these mechanisms (`internal/panel/panelmove`, the system
setting `panel_move`, `/api/v1/nodes/panel-move`): prepare (push the new panel's mesh address
to the nodes' endpoint lists and its origin to the relays, take a preparatory snapshot, show a
token once), wait until every node saved the address and supports epochs and the standby
answers, switch (store the state, retire), and finish on the new panel. The retired panel
takes the final snapshot under the directory lock and serves it at
`/api/v1/panel-move/final`, ahead of every other handler; `berth-panel move-in` on the target
fetches and restores it. The token derives the bearer and the snapshot key; the old panel
stores a hash of the bearer and the key, never the token. See RECOVERY.md §4a.
Move details that matter without a mesh: a specific `--http` address is rewritten to the
target's backend IP (only the wildcard is kept), and the target fetches the final snapshot
only from the old panel's private origin (its `--http` address, or its node's backend IP for
a wildcard); the public URL is not used there, because the ingress relay holds the request for
an origin that no longer exists. A panel with no private origin gets a blocker that refuses
the switch, and so does a panel that stores its state in PostgreSQL; both show in the move
status before a target is chosen. The bundle names each agent binary the panel serves
(`/downloads/`, agent upgrades) with its SHA-256; the target downloads and verifies them
from the old panel and installs them where the new panel serves agents from. The move-in
grants search permission (`o+x`) on the parents of the data directory, which the node
installer leaves 0700 root. A node that kept the data directory of a panel it gave away is a
valid target: the move-in sets that directory aside as `panel.retired-<time>` (kept for
recovery) when it carries the retirement marker, and still refuses one without it.

The panel's image registry keeps its images in a Docker volume on the panel's machine, outside
the data directory, so the snapshots carry only its credential. A move copies the images
through the registry API: the old panel (running or retired) serves a read-only view of its
registry at `/api/v1/panel-move/registry/v2/...` under the move's bearer, adding the
registry's credential itself; `move-in` starts the registry on the target's mesh address
(same container and volume names as the panel's own, a certificate from the restored CA) and
pushes what it lacks (`panelmove.SyncRegistry`: tags compared by manifest digest, blobs
streamed from one registry into the other and verified by the receiving one). Everything is
copied while the standby waits, and the switch waits for it; what is built until the switch
is copied after the new panel started, so the panel's downtime does not grow with the
registry. The restored deployments name their images by the old registry's address;
`panelmove.RewriteImages` renames them to the new one before the panel starts, and
`--registry-addr` on the target names its mesh address.

`berth-panel --standby` (env `BERTH_STANDBY=1`) keeps the panel being prepared on the new
machine from writing (it constrains that process only; the mechanisms above cover the other
one): the panel validates the master key and the CA, opens its database (a bad restore fails there), binds
`--http` and answers readiness `503 standby` and every other request 503 (`{"code":
"standby"}`), binds no gRPC port (agents' dials move on to the active panel), joins no mesh and
runs no orchestrator, certificate, cron, update or backup loop, so it cannot write. Relays and
Traefik health checks never select it. Promotion is a restart without the flag, after the old
panel is stopped.
Keep both ingress paths forwarding until DNS caches expire.

Headscale moves with the panel when it runs next to it as the container the deployment guide
describes (`--headscale-container`, default `berth-headscale`): the old machine may be shut
down after a move, and a mesh without its control plane takes no node back. Berth does not
install Headscale, so the move reproduces the container: its image (`docker save` on the old
machine, served at `/api/v1/panel-move/headscale-image`, `docker load` on the target; never
pulled), how it runs, and the host directories it mounts (configuration, TLS material,
database, noise and DERP keys). Reading those and stopping the container needs root, which
the panel is not: the agent on the panel's own machine runs the panel program's
`move-headscale` (`PanelMoveHeadscale`, after checking the program's digest), and `move-in`
does the target's part. That root process trusts the agent's caller as `PanelMoveIn` does (the
panel names the program's digest), but not the panel user's data directory: it follows no
symbolic link there, seals the mounts Docker reports rather than what a file there says, and
serializes stop and start with a file lock. The order of the switch is fixed: the old panel stores the switching
state, Headscale is stopped (its restart policy cleared first) and its directories are sealed
with a key from the move's token, the panel retires, the final snapshot is taken, the target
restores it, writes Headscale's directories from the sealed copy, starts the container and
waits for it to answer, and only then starts the panel. The sealed copy exists only after
the old Headscale stopped and is served only after the switch, so two Headscales never serve
the mesh. Nothing on the old machine is changed besides the stop; a failure before the
retirement starts Headscale again; the stop does not end with the request that asked for the
switch, and a panel that died between the stop and its retirement starts Headscale again
when it comes back, as does one whose rollback could not start it because this machine's
agent was away (`Manager.RecoverSwitch`, retried in the background until it works; the node
page shows it as an alarm). Every way back restores the container's recorded restart policy. A Headscale that does not answer `/health` on
the target fails `move-in` before the panel is started, which keeps the way back open:
`berth-panel retire --undo` starts the old Headscale again only after it found nothing
answering for the mesh's names at the target (or was told so with `--start-headscale`), and
cancelling the move has the target's agent remove the copy it created before the old one is
started. The invariant is one Headscale: the old one runs, or the new one runs and the old
one is stopped.

What the nodes dial does not change: the login server must be a DNS name (an address blocks
the switch), and pointing it at the new machine is the operator's. Until then a name that is
passed through an ingress (`--headscale-public-host`, `--derp-host`) keeps working: every
ingress node other than the control node passes these names on to the control node's
ingress on its public address (`routing.Refresher.relayedPassthrough`), which passes them to
its loopback Headscale. The target of such a move must therefore be an ingress node with a
public IP the panel knows. The names are passed on only to a control node whose Traefik
confirmed routes from a panel on that machine; which node that is is kept in the store
(`mesh_relay_control`), so a panel that restarts keeps the other nodes' routes as they are.
Only a control node that never confirmed has to first: right after a move its Traefik still
holds the old panel's routes (the names passed on to the old machine), and telling the old
machine first would make the two pass a connection back and forth. STUN (UDP) is not relayed. The node page lists where
each name points before and after the move, read from public DNS and never from the host's
resolver (the hosts file of Headscale's machine maps the name to loopback); a name that
cannot be read counts as still pointing at the old machine, which may be shut down only once
nothing is listed.

A Headscale that cannot be moved this way (another machine, a Docker volume, a systemd
service) stays, and the move only decides how the new panel reaches it
(`panelmove.MeshControl.Plan`): an address other machines reach is kept; a loopback
`--headscale-url` becomes the nodes' login server (the API key travels in the sealed
configuration, and the target probes the address before the switch); with neither, the new
panel cannot manage the mesh. When it runs on the panel's machine this blocks the switch,
since that machine could then never be shut down.

### Managed Headscale

`internal/panel/meshadmin` watches the Headscale the panel uses (health, version, certificates,
API key, Tailscale versions of the nodes) and, once a platform admin hands the container over,
operates it: upgrade, rollback, restart, certificate, API key, and the one-click set-up on a
platform without a mesh. API: "Mesh" in [API.md](API.md).

- **Who does what.** The panel is unprivileged, so it decides and shows progress, and root does
  the work. The agent command `PanelHeadscale` runs `berth-panel headscale` (after checking the
  program's digest, as `move-headscale`) in the transient unit `berth-headscale-op`. That unit
  outlives a restart of the panel and of the agent. It keeps a journal in
  `/var/lib/berth/headscale-ops`, judges the result itself and goes back by itself; the panel
  only follows the journal. An operation cut off by a crash or a reboot is taken up again by the
  agent when it starts, and by the panel while it sees one that is interrupted.
- **Handing over** stores a record (`mesh_managed`: container, fingerprint of how it was
  created, Headscale's public key, who renews the certificate). It does not touch the container.
  Before every operation root compares the fingerprint: a container that was changed by hand is
  `drift`, and nothing runs until an admin accepts it. Only the images pinned in
  `internal/core/headscale.go` are operated.
- **Upgrade.** Pull, stop-free backup (`/var/lib/berth/headscale-backups`, the last three), a
  trial of the new version on a copy without network, then the switch: the old container is
  stopped and renamed to `<name>-prev`, the new one gets its settings. Root waits for health,
  the same public key and the nodes that were online. Otherwise the old container is started
  again. Going back waits for Docker (up to 10 minutes) and stays `running` in the journal until
  it worked; it is tried again for at least an hour before the operation ends as `failed`. The
  backup of the database is restored only when the old version exits by itself twice; the journal
  says so before the first file changes, so an interrupted restore is finished, not skipped. The
  previous container stays for 7 days for a manual rollback.
- **Certificate.** With `cert_mode: berth` the certificate manager issues it (HTTP-01 through the
  ingress, or DNS-01) and root installs it. A file that is neither the one Berth installed last
  nor the new one means that another tool writes there: Berth stops and says so.
- **API key.** Kept sealed under its own purpose in `system_settings`; 90 days, replaced 30 days
  before the end. The new key is tried before it is stored, and the old one expires afterwards.
  A key Headscale refuses is replaced through root.
- **Set-up.** The panel restarts once in between, because what depends on a mesh is built at its
  start. The stored operation continues after it; if the machine does not join within 10
  minutes, what was installed is removed and the panel restarts without a mesh. Flags always win
  over the stored settings.
- **One maintenance at a time.** `internal/panel/maintenance` is held by a panel upgrade, an
  agent rollout, a panel move and a Headscale operation, so no two of them overlap.
- Headscale's data is not in the panel's backup.

See [RECOVERY.md](RECOVERY.md) and [HANDOFF.md](HANDOFF.md).

## 11. East-west traffic and isolation

Environment networks are per-node bridges, so a service's slug resolves only to containers on
the same node. Packages: `internal/panel/eastwest` (computation, pushes, orchestrator hooks)
and `internal/agent/eastwest` (proxies, iptables).

- **Control plane over the mesh** (`docs/CONTROL-PLANE-OVER-MESH.md`): the control stream
  moves from the public entrance to the panel host's own tailnet address once the node joined.
  The mesh manager already finds that address (`ControlIP`: the Headscale node owning one of
  the panel host's interface addresses, never an ingress); agentsrv polls it, reissues the
  listener certificate with it as a SAN *before* storing it (system setting
  `agent_mesh_control`, so a restart serves the SAN before the first sync) and pushes it in
  `SetPanelEndpoints.mesh_control_addr` to agents that report `mesh_control_supported`. A
  panel host that is not a mesh member has no such address: nothing is pushed and the nodes
  page says so. The policy's existing rule (every node → control node on the gRPC port) is
  what lets the flow through. The agent stores the address next to the pushed list, dials it
  with a **strict** TLS config (chain to the pinned CA and `VerifyHostname` of the mesh IP;
  public addresses keep the chain-only check) and, while its stream is not on it, probes:
  mesh joined, tailscaled Running with the control address in Self (a colocated panel/agent)
  or an online peer, TCP + strict TLS within 5 s (a timeout
  reads as "no route or the ACL denies it"), gRPC READY; then it opens a second stream, sends
  Hello and waits for the panel's `HelloAck` on it. The registry replaces the node's
  connection on the new Hello and cancels the old stream, which is why no offline mark and no
  OnDisconnect happen; commands in flight are resent with their request id and deduplicated by
  the agent's result cache, so a deployment across the switch runs once. Interactive
  terminals and log streams, which belong to a stream, end as on any reconnect. After a
  switch the mesh address leads the dial order with a 3 s head start over public addresses;
  a failed probe or takeover, and the second short mesh session in a row, hold it out of the
  order for a backoff (30 s doubling to 10 min) that is released when nothing else answers,
  so a public entrance that was closed does not strand a node. The node page shows the path
  the panel sees on the live stream: `mesh` when the peer address is inside the tailnet
  ranges (100.64.0.0/10, fd7a:115c:a1e0::/48), else `public`, with the peer address, the
  address the agent dialed and its last switch error.
- **What the panel computes** (`eastwest.Compute`, from the live route table, every instance
  and service loaded through `Org(instance.org)`): for every connected node and every
  environment with a live instance (starting, healthy or draining) on that node, the services
  of *that environment* that have routed instances (healthy, weight > 0) on other nodes and
  none on this one, with their container port and those instances' backend addresses (mesh
  IP:published port). Grouping is by (org, environment); a service of another org or an
  environment that would span two projects is never listed. A service with a routed local
  instance is left to Docker DNS (a proxy alias next to it would split traffic), and a node
  whose agent has the forwarder gets it under `EnvProxy.local_services` instead (its routed
  local instances as backends; forwarder only, never a HAProxy proxy; see "Name resolution");
  loopback backends (single host) are skipped. A database member alias may also carry extra ports
  (`ProxiedService.extra_ports`, e.g. D2's replication port 5001) with their own published
  backends; each gets its own HAProxy frontend in the service's proxy. Extra-port
  servers carry no active `check` (a TCP probe of a TLS listener only logs handshake errors);
  retries and redispatch still cover a failed connect. A node whose agent lacks
  `Hello.extra_ports` (rolled back) is sent its set without extra ports, with one warning per
  node (naming every service that declares extra ports, not only D2 and storage members),
  instead of a set it would misread. A storage cluster member (below, "Storage clusters")
  is its own service, so its slug alias carries the Raft port 9001 the same way
  (`core.StorageClusterMember`: a storage service whose command ends in
  `core.StorageClusterArg`). Any other service's slug alias carries only the ports the service
  declares in `Service.ExtraPorts` (for example a compose `expose`), so a peer on another node
  reaches them. An address the instance publishes without the service declaring the port (a
  public TCP port in `ExtraBackends`) is not forwarded. An agent without `Hello.extra_ports`
  gets none of them.
- **Instance aliases**: services with `instance_addressing` (`duckdb.PeerAddressed`; lease
  writers forward to the holder) are reachable one instance at a time. Each container carries
  the alias `<slug>--i<id>` (`duckdb.InstanceAlias`) and Berth sets `BERTH_INSTANCE_HOST` to
  it; every other
  node of the environment lists that alias (`ProxiedService.instance`, one backend: the mesh
  address) while the instance is starting, healthy or draining. The agent gives each instance
  alias a container of its own like every other service (`berth-envproxy-<envid>-<alias>`), so
  instance churn never recreates another service's proxy. A node whose agent lacks `Hello.instance_proxies` gets its set
  without instance aliases (one warning per node). A sync is also triggered after every
  `RunContainer`, so a starting holder is reachable before it is healthy.
- **When**: `ApplyEnvProxies` (the node's full set, version `%016d-<hash>`, monotonic across
  nodes) is sent to every connected node whose set changed or was not acknowledged, after every
  route refresh (switch, drain, rollback, stop: the `eastwest.Router` wrapper), after a
  container stop/remove, and synchronously (bounded 20 s) before every `RunContainer` (the
  `eastwest.Agents` wrapper; the instance row exists by then, so a new instance can reach a
  database on another node from its first second), on node connect/disconnect/removal/mesh-IP
  change, and every 30 s. Triggers are debounced (250 ms); a node that reconnects is sent its
  set again. The `Router` wrapper asks for the sync before the route refresh as well as after
  it, since the table is computed from stored weights: a service that just turned live has its
  name on its way to the other nodes while its routes are still being rendered. "Live" does not
  wait for the push; the pre-start sync (`SyncNode`) is what makes a *new* instance see its
  peers. A lost trigger cannot be lost for good: `Trigger` holds one buffered token, node
  connects trigger, and the 30 s resync is the backstop.
- **Rounds** (`Manager.sync`). Planning is serialized (`planning`): load the table, hash each
  node's set, assign the next version. Callers that arrive while a computation runs share the
  next one (`reqSeq`/`buildCache`: a computation that started after a request arrived answers
  it), so the 20 `RunContainer` syncs of a mass deployment cost two computations, not twenty.
  The computation loads 2 + (environments with live instances) + (services with live
  instances) rows (+ the replicated Redis lookups); a batch-by-id store query would cut that
  to a constant but needs both SQL stores and cross-tenant tests, so it is not done. Pushes run
  per node, outside the planning lock. The periodic loop does not wait for them: each node has
  a worker with one push in flight and one pending, which a later round replaces (versions
  only grow per node; the agent refuses an older one), so a node that is slow or away holds up
  neither the other nodes nor the next round and collects no goroutines. Each push has its own
  timeout (`PushTimeout`, 2 min) and takes a slot of `MaxParallelPushes` (16). `Sync` and
  `SyncNode` still wait for the nodes they push to, because their callers rely on the result.
  Observability: one `east-west sync` line per round (`kind`, `queued_ms` from the oldest
  trigger incl. debounce, `plan_wait_ms` behind the previous planner, `compute_ms`,
  `reused_compute`, `instances`, `environments`, `services`, `nodes_pushed`, `total_ms`) and one
  `east-west push` line per node (`waited_ms` for its previous push and a slot, `push_ms` the
  agent's answer, `ok`). Both are Debug, and Info when any wait or push exceeds
  `Config.SlowRound` (3 s); a failed push is a Warn naming the node. The panel has no metrics
  registry, so these log fields are the surface.
- **Proxies** (agent; with `db_forwarder` only for environments with legacy containers, see
  "Agent forwarder" below): per (environment, node, **service**) one system container
  `berth-envproxy-<envid>-<alias>` on `berth-<envid>` with network aliases = the service's slug
  and its stable service/environment hostnames (all its ports share the one container). Both
  names share one listener. One container per service, never shared, because network aliases
  and the container's address are fixed at create time and a recreated container gets a new
  address: with shared containers (earlier versions packed services into
  `berth-envproxy-<envid>[-<n>]` first-fit by port) any service joining, leaving or renaming
  recreated its neighbours' proxy, and clients (a Redis HAProxy re-resolving `rdc--m2`, a
  client writing every second) saw refused connections and a new address on every change of
  an unrelated service. The container name, aliases and key now depend on that service alone;
  there is no assignment to keep stable, no repacking, and an agent
  restart changes nothing. A service moving between nodes, or a database member added or
  removed on another node, creates or removes only that member's own proxy.
  Image: pinned `haproxy:3.4.7-alpine@sha256:…` (66 MB). TCP mode, round robin,
  no client or server timeout (idleness never closes a session) with TCP keepalive on both
  sides (`clitcpka`/`srvtcpka`, 30 s/10 s/3),
  `timeout connect 2s`, `retries 2` with `option redispatch 1` (a failed connect goes to the
  next backend), active TCP checks every 3 s (down after 2 failures, up after 1 success).
  HAProxy rather than Traefik: Traefik's TCP load balancer does not retry a failed dial on
  another server, and its entrypoints (ports) are static configuration, so a port change would
  mean a restart anyway; HAProxy reloads its whole config in place (`SIGUSR2` to the
  master-worker, existing connections stay on the old worker). Rule 6 needs no exception: the
  config is copied into the container through the Docker archive API (as for the registry),
  there is no bind mount, no published port, no capability (`CapDrop: ALL`; low ports through
  the namespaced `net.ipv4.ip_unprivileged_port_start=0` sysctl), `no-new-privileges`, 128 MB,
  256 pids, `unless-stopped`. Labels: `berth.system=envproxy`, `berth.org`, `berth.project`,
  `berth.env`, slot, aliases and a key over image + network + aliases. Never `berth.instance`,
  so no user-container code path (stop, remove, logs, reconciliation) touches them. A changed
  backend list (a database member added or removed, a service moving) is a reload in place:
  the config is copied in and `SIGUSR2` reloads the master-worker, so the container keeps its
  address and established connections, and only that service's proxy is touched. Only a
  change of the service's own names (slug or hostname, image) needs another container: it
  starts before the old one (renamed `_replaced`, a marker no alias can produce, so it never
  collides with a service whose slug ends in `-replaced`), which keeps running for `ReplaceGrace`
  and then goes (the log line `env proxy started` carries the `reason`: `new service`, or the
  aliases added and removed). Network connect/disconnect with new aliases was not used to
  avoid the recreation: it tears down the endpoint, dropping every established connection of
  the container and not guaranteeing the address on every engine. Services no longer
  listed, and environments no longer listed, lose their proxies. An upgrade from the shared
  `berth-envproxy-<envid>[-<n>]` containers creates the per-service ones first and then
  removes the old ones (one address change per service, once); the allowlist rules are written
  after each new proxy starts, so no proxy is in DNS while its backends are still dropped.
  **Container count:** one proxy per service that has backends in each listed environment, so a
  node with `--forwarder off` (or a Podman node whose forwarder could not start; with the
  forwarder on only environments with legacy containers keep proxies) runs as many extra containers as it has proxied services, plus
  one more per service for `ReplaceGrace` while a rename is in flight. Each is capped at 128 MB
  (a container limit, not a reservation; measured use is lower) and 256 pids, so
  `proxied services x 128 MB` bounds the memory they can take on the node. The agent
  validates everything (env id, network = `berth-<envid>`, aliases are DNS labels, backends are
  IP:port, only the three labels), restores its last set from `envproxies-state.json` at start
  and re-reconciles every 30 s.
- **Isolation** (agent, needs root; `internal/agent/eastwest/iptables.go`): two chains the
  agent owns and rewrites whole with `iptables-restore --noflush` (argv only, the document on
  stdin; declaring a chain flushes it, other chains are untouched), for IPv4 and IPv6, jumped to
  from the top of `DOCKER-USER` (`BERTH-ISOLATION`) and `INPUT` (`BERTH-ISOLATION-INPUT`).
  They match traffic from Berth bridges only: every network the agent creates gets a bridge
  named `bth-<11 hex of sha256(name)>` (`com.docker.network.bridge.name`), covered by one
  `bth-+` rule even before the next rewrite; older `berth-*` networks (and the per-org buildkitd
  networks, which run tenant build steps) are listed by interface. Forwarded traffic, matched
  on the conntrack original destination so Docker's DNAT of published ports cannot route
  around it: into a Berth bridge from any other interface, a new connection that Docker did not
  DNAT (a host next to the node routing a container subnet via the node and dialing a container
  address directly; Docker before 28 forwards it) → drop, whatever the source (published ports,
  traffic within the bridge, replies and the host's own processes, which use OUTPUT, are
  unaffected); established/related → allowed; each proxy container (source IP **and** its
  bridge, so another bridge cannot spoof it) → exactly its listed backend IP:port pairs →
  allowed; → mesh ranges (`100.64.0.0/10`, `fd7a:115c:a1e0::/48`) → drop; DNS (original destination port 53) → allowed;
  → any of the host's own addresses, link-local (`169.254.0.0/16`, `fe80::/10`) or the cloud
  metadata endpoints outside it (Azure's WireServer `168.63.129.16`, AWS's IPv6 IMDS
  `fd00:ec2::254`; DNS to them stays allowed by the rule above) → drop;
  anything else (the internet) → allowed. To the host itself: established/related, DNS and
  TCP 80/443 on non-mesh addresses (the public ingress, reachable from the internet anyway; it
  lets a service call another's public hostname on an ingress node) → allowed, TCP to the
  container's own bridge gateway on the config port (§18), the KV proxy port (§20; `-i
  <bridge> -d <gateway>`, never another bridge's gateway), the shared preview database gateway
  ports and the S3 gateway port (§ "Object storage gateway") → allowed, everything
  else (dockerd, SSH, the agent, the bridge gateway) → drop. Separate environments were already
  separate bridges, which Docker isolates from each other.
  Without root (or without `DOCKER-USER`, or when `iptables-restore` fails) the agent logs a
  warning, keeps running proxies and user containers, and reports `isolation=false` with the
  reason in Hello, every Heartbeat and `EnvProxiesResult`; the panel shows it in
  `Node.warnings`. An IPv6 failure counts only when a Berth network has IPv6 enabled.
  Placement fails closed: the scheduler places no instance, job or build on a node whose agent
  does not currently report `isolation=true` (`scheduler.ErrNotIsolated`, wrapping
  `ErrNoNode`; the deployment waits with the nodes and their reasons named). Containers already
  running there are left alone.
- **Mesh ACL**: worker ↔ worker on the published range is what lets a proxy on one node dial an
  instance on another. It does not weaken tenant isolation: the ACL is node to node, and on each
  node the isolation chain lets only an environment's own proxy container reach the backend
  pairs the panel listed for that environment, which are instances of the same environment;
  user containers, other environments' proxies and the host's other processes on other bridges
  get nothing new. Without the isolation rules any container on a worker could reach any
  published port on other workers, which is why such a node gets no new user code.
- **Published ports** stay bound to the backend address only (mesh IP, or loopback on one
  host; `createOptions` sets `HostIP`), never `0.0.0.0`. The one exception is a database's
  opt-in external port (§14), on every address and filtered by its own chain.
- **Proven** by `internal/agent/eastwest/eastwest_docker_test.go` (two `docker:dind` nodes on a
  test network whose subnet stands in for the mesh range; iptables run inside node A's network
  namespace, never the host's): env X reaches env X's db on node B by slug through the proxy
  (with a dead first backend, so every request also exercises the retry); a user container of
  env X cannot reach the backend directly, node A's dockerd on its mesh or gateway address, and
  env Y (another org) on the same node can neither resolve the slug nor reach the proxy or the
  backend; a container off Berth's bridges is unaffected; a reload, a second service's proxy and
  removal work. `internal/panel/mesh/mesh_docker_test.go` shows the ACL with a real Headscale.

### Agent forwarder (`Hello.db_forwarder`)

Agents that advertise `Hello.db_forwarder` forward east-west traffic and replicated Redis
themselves; no HAProxy container is needed for either once nothing depends on one, and agents
that also advertise `Hello.db_forwarder_external_tls` serve a replicated Redis's external TLS port
too (§14). Packages: `internal/agent/netfwd` (the forwarder, the Redis master tracker, TLS routes,
the socket handoff), `internal/agent/vip` (the dummy interface via rtnetlink, the address
allocator), `internal/agent/vipdns` (the per-bridge DNS responder), `internal/agent/dataplane`
(the separate process that runs all three's sockets, its control channel and supervision), wired
by `internal/agent/eastwest` (`routes.go`, `forwarder.go`: routes, isolation, legacy containers,
external listeners) and `internal/agent/forwarder.go`. Flags: `--forwarder on|off` (default on;
off is the rollback), `--vip-range` (default `198.18.0.0/15`; an invalid range is a start-up
error), `--dataplane auto|systemd|spawn` (how the dataplane process runs, below). The forwarder
runs only as root, with the `berth-vip` interface up, the dataplane answering within 20 s of the
agent's start and able to serve port 53 (it checks by listening on `127.0.0.2:53`, which a
wildcard `:53` resolver such as dnsmasq would hold); otherwise it is off, the reason is logged
and the node behaves exactly as before (`db_forwarder` false). One failure of that check passes
on its own: `EADDRNOTAVAIL`, a loopback that a node still booting has not configured yet. The
dataplane then repeats the check every 2 s and turns ready without a restart (`Hello.retrying`
meanwhile); the agent's 20 s wait covers it, and an agent that started without the forwarder
because of it restarts in place, as for a self-update, once the dataplane is ready. A port 53
that is taken is not rechecked.

```
 app (env E, bridge bth-E)          node agent (host netns)                    member / instance
  getaddrinfo("redis")
   127.0.0.11 (Docker DNS) ─miss─▶ vipdns on <gw E>:53: "redis" → 198.18.x.y
  connect 198.18.x.y:6379 ──INPUT (-i bth-E -d vip --dport 6379)──▶ netfwd listener
                                    (bound to bth-E) ── cached master ──TCP──▶ mesh IP:published port
                                                                              (local: container IP:port)
```

- **Names.** Containers the agent creates on an environment network (RunContainer, RunJob and
  recovered jobs; gVisor containers too) get `HostConfig.DNS = [<their bridge gateway>, <host
  resolvers that are not loopback>]` (on Podman the network's own DNS address, see "Podman nodes" below), search domain `agent.berth.internal`, `ndots:15` and the
  label `berth.resolver=agent-search` (a label of that name sent by the panel is dropped).
  System resolver lookups of slugs and service FQDNs first append that search domain. Docker
  forwards those candidates to the agent, which strips the suffix and answers only names in
  that environment. This selects the stable VIP even while a local HAProxy alias still exists.
  Docker's alias answers have TTL 600 s, so answering them first let long-lived clients cache
  a proxy IP beyond its 15-second retirement grace. Unknown search candidates get authoritative
  NXDOMAIN locally, allowing the original name to resolve through Docker for local containers
  or through upstream DNS for public names. Search candidates never reach public resolvers.
  A service the panel lists under `EnvProxy.local_services` (a routed copy runs on this node)
  is registered under the full name `<alias>.agent.berth.internal` only, and the table is
  consulted for the full name first, so that form is answered with the route's virtual IP and
  the bare name still falls through to the engine.
  The agent's DNS listens on the gateway (its UDP and TCP sockets bound to the bridge,
  `SO_BINDTODEVICE`, so it does not depend on the isolation rules; a bridge removed and
  created again under the same name gets a new interface index, which each apply notices by
  reading the sockets' binding back and binds them to again, in place, with no field on the
  wire), which answers the names the
  panel listed for *that bridge's* environment in `ApplyEnvProxies` (slug, stable `<svc>.<env>.berth.internal`
  and short names, member and instance aliases) with the route's virtual IP (TTL 5 s; AAAA and
  other types: an empty answer) and forwards everything else to the host's resolvers (loopback
  ones included: the dataplane runs in the host namespace). Only a `QUERY` with exactly one
  question is answered or relayed (another opcode: `NOTIMP`, another count: `FORMERR`, neither
  reaches the host's resolvers), and relayed queries are bounded per environment (64 at a time)
  inside the node's pool (512, or 64 per applied environment if that is more, up to 2048), so
  one tenant flooding its gateway cannot starve the others. The listener knows its network,
  not the organization that owns it, so the pool grows with the number of networks rather than
  being shared out per organization. A TCP query connection lives at most 10 s and each
  answer has 2 s to leave, so a client that sends queries and never reads cannot hold one of
  the 64 connection slots; a failed write ends the connection.
  Host resolver options retain their non-`ndots` values, then use `ndots:15` so both short and
  dotted service names search the agent first. Resolver-relative diagnostics use `nslookup db`.
  An explicit absolute DNS query such as `db.` bypasses search and can be sent directly to the
  bridge gateway. Existing fully-qualified service names remain available there. When the dataplane is down the
  gateway refuses the query (ICMP) and Docker moves on to the fallback resolvers: public names
  keep resolving, Berth names fail until it is back (an agent restart changes nothing). With no
  IPv4 gateway or no DNS listener on it, a container is created as before (and counts as
  legacy); a failure to list Docker's networks is retried and a network already served keeps its
  known gateway, since such a container would stay legacy for good. A new network that reuses a
  gone network's gateway address drops that network's names at once.
- **Podman nodes.** Podman's resolver is aardvark-dns, which owns `<gateway>:53` on every
  environment network (the compat network-create API always enables its DNS) and answers
  network aliases and container names; there is no `127.0.0.11`. The agent's DNS therefore
  cannot listen on the gateways, and sits behind aardvark-dns instead
  (`eastwest.Forward.EngineDNS`, set from `engine.Kind.EmbeddedDNS()`; Docker is unchanged):
  - *One DNS address per environment network.* Allocator key `|dns|<network>` (a service's key
    starts with its environment id, so none can equal it), from the same range on `berth-vip`
    and persisted in `vips.json`, so an agent restart gives the network the address its
    containers were created with. It goes with the network (the allocator keeps only listed
    keys, and the sweep that removes unwanted addresses from `berth-vip` leaves wanted ones). The
    dataplane's DNS listens on its port 53, UDP and TCP, **bound to `berth-vip`**
    (`SO_BINDTODEVICE`): aardvark-dns asks from the host, and a host process's packet to a local
    address arrives on the interface that owns the address, so the socket takes aardvark-dns's
    queries and no bridge's or LAN host's. The destination address tells the networks apart;
    each one answers only its own environment's names. An address that cannot be added to the
    interface, or a network without an IPv4 gateway, gives a container created as before
    (legacy).
  - *The container's resolver.* The same `withResolver` as on Docker (runc and runsc, jobs and
    recovered jobs, the runsc API service included): `HostConfig.DNS = [<the network's DNS
    address>, <host resolvers>]`, search domain `agent.berth.internal`, `ndots:15`, label
    `berth.resolver=agent-search`. Podman keeps aardvark-dns, at the gateway, as the container's
    only resolver and hands it the container's `--dns` list as its upstream: aardvark-dns
    answers aliases itself and forwards every other query, from the host, to those servers in
    order. So the search candidate `redis.agent.berth.internal` reaches the agent's DNS (virtual
    IP, or NXDOMAIN for a name it does not list), the plain name of a local container then
    resolves through aardvark-dns, and a public name is relayed by the agent's DNS to the host's
    resolvers. While the dataplane is down the address refuses (ICMP) and aardvark-dns moves on
    to the host resolvers, as Docker's resolver does.
  - *Rules.* No rule opens a DNS address to a bridge: the drop of the whole VIP range (above)
    keeps every container away from every network's address, its own included; only
    aardvark-dns on the host uses it. The gateways are ACCEPT from the gateway's own bridge and
    DROP from every other one, for **every** environment network's gateway (not only those the
    agent's DNS serves, as on Docker): aardvark-dns answers there whether or not the forwarder
    does, and a host firewall that drops bridge traffic to the host (ufw, firewalld) must not
    drop it. The VIP routes (bridge-bound listeners, `BERTH-VIP-DNAT` in the nat table,
    `BERTH-ISO-IN`) are engine-independent; the forwarded-traffic chains are in `mangle` as
    always on Podman.
  - *Capability.* `Hello.db_forwarder` is true on a Podman node whenever the forwarder starts
    (root, `berth-vip`, the dataplane serving). The panel needs nothing engine-specific:
    replicated Redis runs in forwarder mode on mixed and all-Podman environments, with the
    read-route lag threshold, nearest-backend ordering and the external port in the dataplane.
    Containers created before the agent update have the engine's DNS only and count as legacy,
    exactly as on a Docker node at the forwarder's introduction; their environments keep
    HAProxy proxies until they are recreated. When the forwarder cannot start (not root, a
    `--vip-range` that overlaps a host network, a dataplane that cannot serve) a Podman node
    behaves as before: HAProxy envproxies, and database ingress listeners through the dataplane
    alone (§14).
- **Virtual IPs.** One IPv4 address per (environment, alias) on the dummy interface
  `berth-vip`, allocated from the VIP range (RFC 2544, never routed) by hashing the key with
  linear probing, persisted in `<data dir>/vips.json`, so a restarted agent gives every name the
  address clients cached. Unused addresses stay reserved for a week, or until less than 10 % of
  the range is free (environment ids are never reused, so a deleted environment's addresses go). Clients keep the service's own port (6379 for Redis), which is why the address, not the
  port, differs per service. Addresses are added before their routes and removed only after;
  `berth-vip` is the forwarder's alone, so an address outside the range (a changed
  `--vip-range`) is removed too, and a range that overlaps the mesh or a network of the host is
  refused at start. The default range is not: a host network in it (a TUN proxy's fake-IP
  `198.18.0.1/16`, say) turns the forwarder off with that reason, so a self-updated agent still
  starts. A transient netlink failure keeps the service's routes as they were.
- **Routes.** Every (environment, alias, port) is one listener on the VIP, bound to the
  environment's bridge (`SO_BINDTODEVICE`), so a connection from another bridge to the same
  address finds no socket even if a rule let it through. The binding is to the bridge's
  interface index: a network removed and created again under the same bridge name gets a new
  index, which the agent sends with the route, and the listener is reopened on it. The listener
  does not bind the service
  port: VIPs are local addresses, and on Linux a listener on a specific address and one on the
  wildcard address of the same port exclude each other in either order. A tenant's service on
  443 would otherwise stop Traefik from starting again on that node (22: sshd, 7001: the
  panel), and a host service or another tenant's external port on the wildcard address would
  keep the route from listening. The listener binds a port of its own in 32768-60999 (a hash
  of the route key, past ports a host service holds on the wildcard address and ports already
  taken on the same VIP; a route keeps the port its listener has). The nat chain
  `BERTH-VIP-DNAT`, jumped to first from `PREROUTING` (ahead of Docker's `DOCKER` jump, whose
  DNAT of a port published on every address would otherwise take the traffic), moves `-i
  <bridge> -d <vip> --dport <service port>` there. Without a nat table (dockerd with
  `--iptables=false`) listeners bind the service port as before. An untranslated listener
  handed over by the in-agent forwarder keeps its port until it is replaced. `BERTH-ISO-IN`
  (after the config, KV and database-gateway RETURNs) accepts (`-j ACCEPT`, so a host firewall
  that drops bridge traffic to the host, ufw's default, does not drop it afterwards) exactly
  `-i <bridge> -d <vip> -p tcp --dport <listener port> -m conntrack --ctorigdstport <service
  port>`, then drops the whole VIP range, and accepts port 53 (UDP and TCP) on a
  forwarder DNS gateway only from its own bridge, all ahead of the generic DNS and 80/443
  exceptions. With the
  forwarder off the rules are byte-identical to before. Ordinary services forward round robin
  over the listed backends; a failed dial (2 s) moves on to the next and that backend is tried
  last for 3 s (HAProxy's retries and redispatch, without active checks). **Nearest first:** the
  panel lists the backends in the region of the node it computes the route for as
  `near_backends` (`ProxiedService`, `ProxiedPort`; computed from the nodes' region labels,
  sent only when the preference separates the backends: some but not all are near and the node
  has a region). The forwarder dials the near backends first, round robin among them, then the
  others, then the backends marked down (near first); a client's own node needs no entry, since a
  service with a routed instance on the node is not proxied there. `backends` stays the full
  sorted list, so agents and HAProxy envproxies that predate the field balance over all of them.
  Nearest-first is applied only by the forwarder and the database ingress listener: HAProxy
  envproxies (nodes with `--forwarder off`) ignore `near_backends` and balance over all
  backends, so there east-west traffic does not prefer the client's region.
  The database multi-ingress listener of a PostgreSQL does the same with `DBIngressListener.near_backends`
  (§14 "Multi-ingress"): the proxies in the region of the ingress node are dialled first. A
  node's region label change re-pushes the set; sessions already open stay where they are. A backend on this node
  is dialled at its container's bridge address instead of the published port (from the
  containers' port bindings, rebuilt on every reconcile and right after a container start, stop
  or death), so there is no NAT or docker-proxy hop. Extra ports (D2 replication) are listeners
  of their own on the same VIP.
- **Replicated Redis/Valkey** (`ProxiedService.redis`): the panel lists it on every node with
  `db_forwarder` where its environment is present, local proxies or members included, with every
  live member the node can dial (a loopback address only on its own node), the recorded primary
  first; `backends` keep the legacy computation for HAProxy envproxies and may be empty (a
  replicated Redis's members never carry the slug there: an envproxy would balance over replicas
  once the proxies retired). Each node
  keeps one persistent probe connection per member and sends `ROLE` every 250 ms as the ACL user
  `berth-probe` (`-@all +role +ping`; password `core.RedisProbePassword` of the database
  password; not derived while the database's `REDIS_PASSWORD` changed after its members started,
  since they still use the old one: the route then carries none and the dataplane keeps the
  credentials it has). The Redis member script and the Valkey start script create the user (only its
  SHA-256 is written); running members get it live (`DatabaseControl` op `probe_user`, the
  Valkey reconcile's `ACL SETUSER` + `ACL SAVE`). A new connection goes to the cached master:
  nothing is probed or resolved on accept. A member stops being the master at once on a `ROLE`
  reply other than `master` and after two failed probes; its client sessions are closed then
  (HAProxy's `on-marked-down shutdown-sessions`) and the other members are probed at once, so a
  FAILOVER closes the old primary's sessions within about one probe interval (measured median
  97 ms, against HAProxy's 372 ms) and no new connection lands on the demoted member. With no
  master a new connection waits up to 5 s for one and is then closed. Until the recorded primary
  has answered a probe itself (start-up, credentials not pushed yet) it stands in, and sessions
  it received are closed if it turns out not to be the master. Whenever new connections stop
  going to a member (another master comes first after a reorder, a member that came back still
  claiming master, a stand-in overtaken while its own probe cannot authenticate, a removed
  member), the sessions sent to it are closed, so clients never write to two masters. A dial
  that fails at once waits for a change of master instead of redialling. Probe credentials travel only in
  `ApplyEnvProxies` over the mTLS stream and are stripped from `envproxies-state.json`; the
  panel's set hash includes them, its version string does not. The routes themselves are kept in
  that file beside the request, not in it: an agent from before the forwarder reads the request
  strictly and would drop the whole set over that field (an agent-only downgrade).
- **Connections.** No idle deadline exists anywhere on the path, so an idle `SUBSCRIBE` or
  `BLPOP k 0` stays open indefinitely. Both legs get TCP keepalive (idle 30 s, interval 10 s,
  3 probes) and `TCP_USER_TIMEOUT` 60 s: a peer that vanished without a FIN is reclaimed within
  about 60 s when idle and about 80 s with data in flight (the kernel gives up at the first
  retransmission after the user timeout), and the other leg is closed, so Redis drops the dead
  subscriber. Bytes move with `io.Copy` between the two `*net.TCPConn` (splice), `TCP_NODELAY`
  on both legs, kernel buffer autotuning, two goroutines and about 12 KiB of memory per
  connection, about 6 descriptors (two sockets, a splice pipe per direction). A FIN is passed on
  (`CloseWrite`) and the other direction may continue while it moves data at least every 30 s.
  At most 20 000 open connections per route. Measurements (same host, medians of 5 runs,
  `tools/fwdbench/results.md`): same node, PING p50 19 µs (HAProxy 18 µs), SET/GET -P 1
  147k/162k ops/s against 39k/40k for the deployed, CPU-limited Redis proxy (167k/176k
  unlimited: the forwarder uses about 10 % more CPU per request than an unlimited HAProxy, most
  of it Go scheduler wake-ups); cross node, PING p50 19 µs against 33 µs and 169k/169k against
  35k/37k, one hop instead of two.
- **Agent restarts.** Nothing of the data plane lives in the agent (below, "Dataplane process"):
  a crash, `systemctl restart berth-agent`, a self-update or a stop of the agent leaves every
  listener, forwarded session and DNS socket where it is. While the agent is away, routes keep
  forwarding to the backends and Redis masters they know; nothing changes until it is back
  (a new instance elsewhere, a moved member), and the panel shows nothing unusual beyond the
  node being offline. VIPs, bridges and rules stay in place.
- **Cross-project access is unchanged.** Routes only ever carry services of the bridge's own
  environment. Another project reaches a database only through the database gateway of
  "Shared preview databases" and "Org-shared databases" (`EnvConfig.databases`, explicit shares
  only, connections closed when a share is revoked). For a replicated Redis with no healthy
  proxy the entry lists every member in `redis_members` with `redis_probe` and the gateway
  follows the master with the same tracker (one per consumer environment and port); `backends`
  keep the recorded primary only, so an agent that predates either never dials a replica (it
  follows no failover, though, until the panel records the new primary); the project KV proxy, `/v1/kv` and
  the queue pool do the same for a Valkey with several members (`EnvKV.members`,
  `EnvQueues.members`; `backend` is then the recorded primary, and the entry counts as available
  before one is recorded). A lost member's gateway and KV sessions are closed and its pooled
  queue connections dropped; reordering the same members or rotating the probe password closes
  nothing. Both legs get the forwarder's keepalive, user timeout, `TCP_NODELAY` and splice.
- **Legacy containers.** A running or restarting container with `berth.managed=1` and a
  `berth.instance` or `berth.job` label, without `berth.resolver=agent-search` and not a system or
  build container, makes its environment legacy on the node: it still resolves other nodes'
  services through envproxy aliases and replicated Redis through its HAProxy proxies.
  The earlier `berth.resolver=agent` also counts as legacy because it could cache Docker proxy
  aliases. Redeploying installs the search policy before the application's first lookup. The agent
  keeps the environment's HAProxy envproxies (now with TCP keepalive 30 s/10 s/3 and no client or
  server timeout, so they no longer cut idle sessions; `haproxy -c` warns about the missing
  timeouts) while such a container runs, removes them 15 s after the last one goes, keeps them
  for every environment when Docker cannot be listed, and reports legacy containers in every
  `Heartbeat.legacy_resolvers` (`legacy_resolvers_unknown` when it could not list them: the
  panel then treats the node as not reported, never as "no legacy containers"). A redis-only
  service (no `backends`) is never rendered into HAProxy.
- **Forwarder mode (panel).** A replicated Redis/Valkey runs without HAProxy proxies when every
  node with a live instance of its environment, and every member node, is connected with
  `db_forwarder`, probe secrets are configured, and no node reports a legacy container in that
  environment that may dial it by name: the database's own instances never count, and neither
  do the members and proxies of the environment's other managed databases (a database container
  never dials another database, and a PgBouncer/ProxySQL proxy is kept across deployments while
  its configuration is current, so counting it held every replicated Redis next to a replicated
  PostgreSQL on HAProxy after an upgrade, and two replicated Redis held each other there). A node
  with no heartbeat yet counts as unknown; a deployment that finds the decision pending waits up
  to 25 s (re-checking every 2 s) before it falls back to proxies. Whenever a deployment starts
  or keeps proxies it says why in one event: the node, the legacy containers (service names,
  job run ids from `LegacyResolverEnv.job_ids`, instances the panel does not know) or the agent's
  own reason for not forwarding (`Hello.db_forwarder_off_reason`). At a deployment the panel runs `probe_user` on every running
  Redis member and syncs the east-west sets of the environment's nodes (30 s bound; a failure
  keeps the proxies with a warning event), then starts no proxy and retires the existing ones
  (drain, `Hooks.DatabaseBackendsChanged` re-pushes gateways and KV entries, waited for, then
  the drain period but at least 5 s so the asynchronous gateway push lands, stop): each client
  reconnects once. In this mode a switchover re-pushes those member lists (waited for the same
  way) before the target becomes the master, since the agents probe only listed members, and a
  region evacuation pushes them again once the outside members are removed. A background pass (every 30 s, holding the database's
  deployment slot) retires leftover proxies when the condition holds, and in the other
  direction (a node lost `db_forwarder`, a legacy container appeared) queues one redeploy with
  trigger `config` (once no deployment of it is queued or running, whatever the last one ended
  as; at most once per 10 minutes and 3 times in a row without the proxies back) so proxies come
  back. That redeploy keeps the members where they are: the deployment regions neither refuse
  nor move anything in it, and the proxies start on the members' nodes; the next ordinary
  deployment moves the members. A Redis with external access needs `db_forwarder_external_tls` on the external-port node
  (on every node while it is not placed yet): the dataplane there serves the TLS port (§14
  "External TLS in the dataplane"), so no HAProxy proxy is left at all. A node whose dataplane does
  not answer (`Heartbeat.dataplane.up` false) makes the decision wait (pending: nothing is retired
  or restored). Proxies an earlier panel kept for the external port only (recognised by a configuration
  version ending in ` external`; they had the alias `<slug>--ext`) are retired like the others and do not count as carrying
  the slug.
- **Pinned images without the registry.** Berth's proxy images (`core.HAProxyImage`,
  `core.PgBouncerImage`, `core.ProxySQLImage`) are public and pinned by digest. An agent takes
  them from the node's store without asking the registry (`docker.findPinned`): under their own
  reference, under another name with the same repo digest (pulled through a mirror), or with one
  of the content ids of the pinned index (`core.PinnedIndexID`, and `core.PinnedImageIDs`: the
  linux/amd64 and linux/arm64 manifests and configs of each of the three images; `docker load`
  keeps no repo digest). A tag or a name without the digest never counts, and every candidate
  must be built for the node's platform (its config's OS and architecture, checked through
  `ImageInspect`): a copy pulled with another `--platform`, or a partial index without the node's
  platform, is left to the registry. Node cleanup keeps every such copy, under any name, although
  no container uses it (`docker.pinnedLocal`). Docker itself resolves
  a digest reference against the registry even when the image is present, which turned a node
  without Docker Hub into a failed Redis deployment. The pre-pull reports "present on this node",
  RunContainer creates the container from the local id and records the requested reference in
  `berth.image`, and the envproxy manager does the same. Tenant images keep the pull ledger's
  rule (a cached copy is never a substitute). A proxy whose image still cannot be pulled on one
  node does not fail a deployment while a path exists: the proxy already running there is kept
  with its configuration (not a PgBouncer whose configuration, which carries the owner's
  pooling mode, must change: that fails the deployment, as an unverifiable mode does), or with none there (and not the external-port node) that node's
  clients use the other nodes' proxies; a warning event names the node and the error. With no
  proxy left at all the deployment fails as before.
- **Legacy poolers and members.** A database proxy created before the agent resolver resolves
  the members on other nodes through its node's HAProxy envproxy and so keeps it running. The
  agent's `DatabaseControl` op `proxy_runtime` reports the container's image reference and
  `legacy_resolver` (no `berth.resolver=agent-search` while a container created now on its network
  would get it). The panel replaces such a proxy once at the database's next deployment
  (`proxyOutdated`), starting the new one first and, for PgBouncer (transaction pooling) and
  ProxySQL, pausing the old one with the switchover's own `proxy_pause` so running queries finish
  before it stops. The new container has the resolver, so nothing is replaced again; with
  `--forwarder off` nothing is legacy and an older agent refuses the op, so a rollback replaces
  nothing. Members are recreated by every deployment anyway (replicas first, the primary by
  switchover). Once an environment's last legacy container is gone, each node retires its
  envproxy after `ReplaceGrace` (15 s): in normal operation no node needs the HAProxy image.
- **Migration.** Upgrade the panel, then the agents (its rollout self-updates them to its own
  version). A new panel gates every forwarder feature on the agent's `Hello`, so older agents
  keep HAProxy until they are upgraded. Running application containers remain legacy until
  explicitly redeployed. Hidden platform-managed storage and Valkey cannot be redeployed through
  service CRUD: the 30-second forwarder pass queues their resolver migration once their running
  nodes advertise the forwarder, have a known legacy-container report and an answering dataplane.
  It reuses the live image and the normal deployment path's persistent volumes, commands and
  member placement. No service configuration or credentials change. At most one managed service
  per environment is queued in a pass; deployment/recovery slots serialize each service, and a
  transaction requires its newest deployment to still be the live one. A queued, running, failed
  or cancelled migration is not automatically repeated, including after a panel restart. An
  unknown heartbeat, offline node, stale instance snapshot or deleting/archived environment is
  left alone. Business services and job runs still require their normal deployment or completion.
  The upgraded HAProxy templates change the proxy version, so
  each existing Redis proxy is replaced once at its database's next deployment. A consumer moves
  to the agent resolver when it is redeployed (or migrated); a database is in forwarder mode from
  the first deployment or background pass after its last legacy consumer went, and the HAProxy
  containers retire themselves, the one publishing the external TLS port included (its clients
  reconnect once, to the same port, host and certificate). An agent that forwarded in-process
  (the first forwarder version) hands its listeners and sessions to the dataplane on the
  self-update that introduces it ("Dataplane process", migration).
- **Rollback.** `--forwarder off` (or an older agent binary) stops advertising
  `db_forwarder`: the agent runs HAProxy envproxies for every listed environment again (with the
  keepalive configuration), which Docker DNS answers before the agent resolver, so containers of
  both kinds resolve through them, and `legacy_resolvers` is empty; the panel's background pass
  queues a redeploy of each replicated Redis in an affected environment, which starts its proxies
  again (one of them publishing the external TLS port). Addresses left on `berth-vip` are inert.
  With `--forwarder off` the agent empties a running dataplane (its forwarded connections close,
  as the in-agent forwarder's did when it was turned off) and leaves the process idle. Going back
  to the in-agent forwarder binary is handled by the self-update ("Dataplane process", rollback);
  a binary installed by hand needs `systemctl disable --now berth-dataplane`, the unit file
  removed and `systemctl daemon-reload` first: an idle dataplane would otherwise keep its sockets,
  and the agent unit's `Wants=` would start it again at boot with a binary that has no dataplane.
  A panel older than the forwarder (v0.1.12) has no background pass and never restarts stopped
  proxies: rolling the panel back first leaves every replicated Redis in forwarder mode without a
  route or name until it is redeployed. Roll back in this order: `--forwarder off` on every
  agent, wait until each replicated Redis runs its HAProxy proxies again (the new panel's pass
  redeploys them), stop and remove `berth-dataplane` on each node, then downgrade the panel, then
  the agents (DEPLOYMENT §11).

### Dataplane process

The forwarder's data plane runs in a long-lived process of its own, `berth-agent dataplane`
(`internal/agent/dataplane`), so that an agent crash, `systemctl restart berth-agent` or an agent
self-update drops no forwarded connection. It owns the sockets: every route's listener and its
established sessions (`netfwd`), the DNS sockets on bridge gateways (`vipdns`) and the TLS
listeners of database external ports. The agent keeps everything else: the `berth-vip` interface
and its addresses (it adds them before routes need them and removes them only when no route uses
them, from the same state it restores at start, so an agent restart changes none), the iptables
chains, the VIP allocation, the local backend map and the computation of routes from
`ApplyEnvProxies`. Nothing in the dataplane parses tenant traffic beyond the TLS handshake of an
external port; it answers DNS for the names it was given and forwards bytes otherwise.

- **Process model.** Under systemd (`--dataplane auto` when `INVOCATION_ID` is set,
  `/run/systemd/system` exists and `systemctl` is on the path, or `systemd`) the dataplane is its own unit, `berth-dataplane.service`: `Restart=always`,
  `RestartSec=1`, no `PartOf=`/`BindsTo=` on `berth-agent.service` (the agent unit only `Wants=`
  it), so restarting or stopping the agent never touches it. The installers write and start it
  (never restart it); an agent that finds the unit missing (it self-updated from a version
  without it) writes the same unit for its own binary and data directory and runs `systemctl
  daemon-reload` and `systemctl enable --now` (argv only). Without systemd (`spawn`, e.g. a node
  that is itself a container) the agent starts it as a detached process in a session of its own,
  logging to `<data dir>/dataplane.log`; it outlives the agent and a later agent finds it on the
  socket. A child of the agent's unit with `KillMode=process` was rejected: systemd counts the
  leftover as part of the agent's unit (a `systemctl stop berth-agent` would leave an untracked
  process, the next start a second one), it shares the agent's cgroup limits and accounting, and
  its restarts after a crash would depend on the agent being up to restart it.
- **Control channel.** A Unix stream socket, `<data dir>/dataplane.sock`: mode 0600 in the 0700
  data directory, and both ends check the peer's `SO_PEERCRED` (the same effective user, root);
  no TCP. Messages are a 4-byte length and a JSON document; descriptors (a handover) follow a
  message as single bytes carrying `SCM_RIGHTS`, 250 per byte. Operations: `hello` (protocol,
  version, pid, whether it can serve and why not, whether its binary on disk changed), `apply`,
  `status`, `adopt`, `upgrade`, `release`. Secrets (Redis probe passwords, external TLS keys)
  cross it in memory only: the dataplane writes no file, its answers, status and errors never
  carry them (a bad key is "invalid TLS certificate or key" for the route), and the agent's
  `envproxies-state.json` still strips them.
- **State and reconcile.** The agent's client keeps the configuration it applied, section by
  section (routes, external routes, DNS networks, the local backend map), and on every
  (re)connection pushes all of it; while connected each change goes out as it happens. Applies
  carry a generation (the client's start time in nanoseconds, then one per change; a client
  whose clock is behind the generation the dataplane applied last, a clock stepped back, starts
  2^40 past it on its first connection), and the dataplane ignores one older than the last it
  applied, so an old agent process cannot undo a newer one. Apply is idempotent: an unchanged route keeps its listener and sessions, a changed
  backend list or member list keeps the listener, and a new route opens one (there is one
  listener per address, so nothing is ever listened on twice). A route pushed without its probe
  password or certificate (an agent restarted from its state file) keeps the ones the dataplane
  has; the panel's next push brings them anyway. While the agent is down, the dataplane forwards
  with what it has; the client notices a dataplane that went away within a second (a status
  request every second) and reconnects, starting it when it does not answer.
- **Upgrades.** The dataplane runs the agent's binary (`berth-agent dataplane`). After a
  self-update (or a binary replaced by hand) the agent finds the dataplane `stale` (the inode at
  its path differs from `/proc/self/exe`) and asks it to `upgrade`: it stops answering, hands its
  listeners, established sessions and DNS sockets to the binary on disk with the memfd handover
  (`handover.Stash`/`Exec`, the mechanism the agent's own self-update used for the in-agent
  forwarder: sessions paused between reads, nothing lost or repeated, half-close state kept, at
  most 50 000 sessions, a peer that stops reading for 5 s closed) and re-executes in place (same
  PID, so systemd keeps tracking it). TLS sessions of external ports cannot move (their keys live
  in the process): they are closed and their clients reconnect once; their listener moves, so
  new connections wait in the accept queue and the new process serves them once the certificate
  comes again (keys are not handed over): at once from a running agent, which pushes everything
  it holds after the upgrade, or with the panel's next push when the agent itself just restarted
  (the upgrade after a self-update; about a second in the lifecycle test). Probes resume when the
  credentials come back the same way; until then each Redis route uses the master it used before.
- **Migration.** The self-update from the in-agent forwarder hands its bundles (`netfwd`,
  `vipdns`) to the next binary as before; that binary starts the dataplane, passes them over the
  socket (`adopt`, the descriptors by `SCM_RIGHTS`), and only then pushes its configuration, which
  finds every route already served. No connection is dropped.
- **Rollback.** Before a self-update to a binary without the dataplane (`<new> dataplane
  --protocol` fails), the agent asks the dataplane to `release`: it hands its east-west listeners,
  sessions and DNS sockets back over the socket and closes the external TLS routes; the agent
  stashes them under the names the older binary takes, stops the dataplane for good (`systemctl
  disable --now berth-dataplane` and the unit file removed, so the agent unit's `Wants=` does not
  start it at boot; or SIGTERM to the spawned process) and executes the old binary,
  which resumes them in-process. Its node no longer advertises `db_forwarder_external_tls`, so a
  replicated Redis with external access there leaves forwarder mode: the background pass queues a
  redeploy that starts its HAProxy proxies again, one of them publishing the external TLS port.
- **Dataplane crash.** The one case that drops forwarded connections: a dataplane that dies (a
  bug, `kill -9`, `systemctl restart berth-dataplane`) closes everything it carried; clients
  reconnect. systemd restarts it after 1 s (without systemd the agent starts it on its next
  attempt); the agent pushes the whole configuration as soon as it answers. Measured in the
  lifecycle test (`internal/e2e/upgrade/dataplane_docker_test.go`, spawn mode, where the agent
  restarts it): new east-west connections and the external TLS port work again 2.7 s after a
  `kill -9` (two runs); every forwarded connection reconnects once. Under systemd the restart is
  `RestartSec=1` plus the agent's push. To
  keep this case rare the process is small: no Docker client, no panel stream, no build or log
  code; a stop (`SIGTERM`) closes everything too, which is why the installers never restart it.
- **Health.** `Hello.dataplane` and every `Heartbeat.dataplane` report whether it answers, its
  version, pid, start time, routes, external routes, open forwarded connections, the last apply's
  errors and whether an upgrade is due. The panel shows a node whose dataplane does not answer
  with a warning (`Node.warnings`) and holds forwarder-mode decisions for its databases until it
  is back; connections it carried may well still be open.
- **Proven by** `internal/agent/dataplane` (socket mode, agent gone and a new agent's stripped
  push keeping probes authenticated, stale generations ignored, a restarted dataplane getting
  everything back, adopt and release of real sockets, not-ready refusal, no secrets in answers),
  `internal/panel/agentsrv` (the dataplane warning), the installer tests, and
  `TestDataplaneLifecycle`: one real node, a 3-member replicated Redis, an app with an idle
  `SUBSCRIBE` and a writer (`INCR` every 200 ms) through the forwarder and a TLS subscriber on the
  external port: migration from the in-agent forwarder by self-update, `kill -9` of the agent and
  an agent restart (0 disconnects, later `PUBLISH` received over both paths), an agent
  self-update with the dataplane upgrade and a dataplane binary upgrade alone (0 east-west
  disconnects; the TLS session reconnects once), certificate rotation and failover over TLS,
  `kill -9` of the dataplane, and the rollback by self-update.

## 12. Hardening notes (from the 2026-10-26 security review)

- **Built images carry `berth.org`** in their config (set by the builder, overriding any
  Dockerfile `LABEL`). The agent refuses to run an image under `berth/` or with a `berth.org`
  label that differs from the container's org; `berth/` images are never pulled. Images built
  before this change have no label, so rolling back to them is refused until a rebuild.
- **Registry images are per-project on a shared node.** Image ids (`sha256:<hex>`, a bare hex
  prefix) are refused by the panel and the agent, which would otherwise resolve them against
  everything in the node's store; digests are accepted only as `name@sha256:<64 hex>`. The
  agent records in `<data dir>/image-pulls.json` which principal obtained each image id from a
  registry: a project (`berth.org` + `berth.project` labels) that pulled it with its own
  `RegistryAuth`, or "anyone" after an anonymous pull. Before project X's container is created
  from an image X has not obtained (cached by another project or org, by a panel pre-pull, which
  carries no org, or by an older agent, whose entries were per org), the agent pulls it again
  with X's credentials or anonymously, and a failed pull refuses the run. A pull always
  asks the registry for the manifest, so the registry's access control decides. Check, pull and
  create hold a per-image-name lock so another org's pull cannot move the tag in between.
  Images that are no longer pullable (deleted from the registry) cannot be rolled back to.
  A request without a project label never records or reuses private provenance, including
  legacy per-org ledger entries; anonymous pull provenance remains reusable.
- **buildkitd** networks use `bth-…` bridge names so the isolation chain covers them from the
  first build; the agent refreshes isolation before starting a buildkitd. Default limits: 4096
  pids, min(4 GiB, half the host's memory), min(2, host/2) CPUs (`--buildkit-*` flags). The
  limits are recorded in the `berth.buildkit.limits` label; a daemon created with other limits
  is recreated (cache volume kept) on its next use with no build in flight.
- **Git checkouts** resolve every symlink through the others and reject any that leave the
  checkout: 40 hops per lookup, 10,000 links, targets of at most 4 KiB and 256 components, and
  1,000,000 path components resolved per tree in total (a trie of link paths, each link resolved
  once and reused, O(1) per component, context checked while resolving). Railpack path settings
  (`RAILPACK_*_FILE|_PATH|_DIR|_ROOT`, config file, shell script, static root) must stay inside
  the source. Railpack/mise messages reach users only as bounded first lines.
- **Railpack reads the checkout on the host** through `filepath.Join(source, name)` (its
  `app.App` has no pluggable filesystem, so planning cannot run on an `os.Root` view). Globs
  go through `os.DirFS` and stay inside; names taken from repository files do not. In v0.43.0
  that is the Rust provider's workspace `members`/`default-members` (it reads
  `<member>/Cargo.toml`), so before planning the agent parses the root `Cargo.toml` and each
  listed member's, and refuses members, excludes, `package.workspace` and every `path` entry
  (path dependencies, `[patch]`, `[lib]`, `[[bin]]`) that leaves the source, lexically or
  through a symlink. Go workspaces are found by globbing `go.mod` (go.work `use` lines are not
  read) and Node workspaces by globbing `package.json`; every other provider reads fixed
  names. A Railpack upgrade must re-audit the providers.
- **Host-side dials** (git clone, S3 backups) go through `internal/agent/netguard`: loopback,
  link-local, multicast, reserved, metadata and the host's own addresses are always refused;
  RFC 1918, CGNAT/mesh and ULA need `--allow-private-dials`. Even then, the node's Docker bridge
  subnets (`berth-*` and `bth-*` networks, buildkitd networks, `docker0`) are refused on every
  port, and the published-port range (Docker's ephemeral range, at least `32768-60999`) is
  refused on the mesh ranges and the LAN backend ranges, so a clone or backup cannot reach
  another org's container directly. The deny list is read from Docker on demand (at most 2 s
  old); when Docker cannot be asked and no list from the last minute exists, private addresses
  are refused. The panel applies the same address rules to backup targets
  (`--backup-allow-private` for development) and stricter ones to uptime probes (see "Alerts and
  uptime monitors").
- **LAN mode isolation**: without a mesh, user containers are also kept off the backend range
  (`--backend-cidr`; default the prefix of the host interface that carries a private backend
  IP, or its /24 or /64 when no interface has it; `off` disables). A public or unknown backend
  IP makes the node report isolation as "partial", and so does a default range narrower than
  the network it probably belongs to (a cloud VPC: narrower than /16 in 10/8 or 172.16/12,
  /24 in 192.168/16, /56 for IPv6), because other nodes in other subnets stay reachable until
  `--backend-cidr` names the VPC range. Partial isolation reports `isolation=false`, so such a
  node gets no new work until `--backend-cidr` is set (§11 Isolation: placement fails closed).
  The forward chain's DNS exception matches the conntrack
  original destination port 53 (`--ctorigdstport`), not the post-DNAT port, so a published port
  mapped to a container's port 53 is not an exception. It cannot be narrowed to the Docker
  resolver's address: the embedded DNS server forwards from the container's namespace to the
  host's upstream resolvers, which can be anywhere.
- **Enrollment pinning**: a pinned CA must sign the presented leaf, and a pinned leaf must be the
  leaf; a chain that merely contains the CA certificate is refused.
- **Login limiting** (`internal/panel/auth/ratelimit.go`, numbers in API.md "Login limits") keys
  clients by address block, IPv4 /32 and IPv6 /64, so rotating addresses inside one allocation
  buys nothing; IPv4 /24 and IPv6 /48 have a secondary cap. A (client, email) pair backs off
  exponentially. The per-email cap applies to every client, including ones never seen before:
  once an email had 100 attempts in its 15-minute window, each client waits 30 s before its
  first attempt and doubles from there. The wait is fixed when the client is first refused, so
  the owner on a fresh browser gets in within 30 s however hard the account is attacked. A
  browser that logged in before carries a known-device cookie (`berth_device`, 90 days,
  HMAC-SHA256 over user id, email and expiry with `auth.DeviceKey(master key)`) and skips the
  per-email cap, never its pair backoff. Limits live in this process only (one panel). The pair
  table holds 50,000 entries; an attacker able to churn more than a tenth of it between the
  owner's first refusal and retry could make the owner start the 30 s wait again.
- **Trusted proxies**: the client IP comes from `X-Forwarded-For` only when the peer is a trusted
  proxy. Loopback (Traefik on the panel host) is always trusted; `--trusted-proxy` adds CIDRs or
  addresses to it (`auth.ParseTrustedProxies`), and only `--trusted-proxy=none` removes loopback
  too. IPv4-mapped prefixes (`::ffff:10.0.0.0/104`) are stored as IPv4, which is how peers are
  compared. The right-most entry that is not itself a trusted proxy is the client.
- **Preview deployments are pinned** to a commit at enqueue time; runs re-check that the
  environment is not pending approval or deleted before building and before starting.

Round 2 (orchestrator and previews):

- **No stale full-row writes.** Instances are written field by field (`UpdateInstanceAddr`,
  `UpdateInstanceRouting` with a CAS on the state), environments too
  (`UpdateEnvironmentLastActive`, `UpdateEnvironmentStatus` with a CAS on the status and, for
  approvals, the head). An agent reconnect, a route switch, a sweep, a sleep, a wake and an
  approval no longer undo each other.
- **Restart mid rolling update** keeps the new instances that already serve and pass a health
  check, and never leaves zero routed while a healthy instance exists (§3).
- **One unconfirming ingress cannot stall deployments**: confirmation waits are bounded
  (`ConfirmTimeout`, then old instances are kept and stopped later by a reconciler), never hold
  a worker slot, route pushes do not hold the refresher lock across agent calls and respect the
  caller's context, and a node that keeps not confirming is degraded (node warning) and stops
  counting after a grace period (§3).
- **The deploy journal** is fsynced (file and directory); a corrupt one is moved aside instead
  of blocking startup.
- **Webhook redeliveries** are never silently dropped: 503 while the first copy is still
  processing, and a redelivered `synchronize` re-queues a commit whose deployments were never
  queued. Shutdown waits for accepted events.
- **`--max-previews`** is the default creation limit (it was ignored in favour of the built-in
  10); sleeping and pending previews count.

## 13. In-browser terminal

Browser ⇄ panel (WebSocket, `internal/panel/api/terminal.go`) ⇄ agent (the Connect stream:
`ExecStart`/`ExecInput`/`ExecResize`/`ExecClose` down, `ExecOutput` up, stream id = the
`ExecStart` request id; `internal/panel/agentsrv/exec.go`, `internal/agent/exec.go`) ⇄ Docker
exec with a TTY (`internal/agent/docker/exec.go`). API contract in API.md "Terminal".

- **Who**: owners, members when the org sets `terminal_for_members` (migration 0007, default
  off), never viewers. The instance is loaded through `Org(org)` (another org's id is 404 before
  the handshake), must be `starting|healthy|draining` with a container on a node whose row is
  online and whose agent is connected (`Registry.OpenTerminal` does not wait for a reconnect).
- **Handshake CSRF**: session cookie, `Origin` equal to the panel origin or the request host, and
  the `berth_csrf` value as `?csrf=` (constant-time compare). The origin check is the
  panel's, so the WebSocket library's own check is turned off.
- **Agent side**: argv only. The panel maps `?shell=` through a fixed table (`/bin/sh`,
  `/bin/bash`, `/bin/ash`); an empty argv makes the agent stat (`ContainerStatPath`, no exec)
  `/bin/sh`, `/bin/bash`, `/bin/ash`, `/bin/busybox` in that order and run the first (`busybox
  sh` for the last). `Env` adds only `TERM=xterm-256color`. The container must carry
  `berth.instance` equal to the request's instance id and no `berth.system` label, so env proxies,
  buildkitd, Traefik, the registry and other instances are "not found". Under `runsc` the exec
  runs inside the sandbox through the same API (not exercised by the tests: the development host
  has no gVisor; see "Ending a session" for the one difference).
- **Limits**: 16 sessions per node (agent `Config.MaxExecSessions`, mirrored on the panel so it
  refuses with `node_session_limit` before relaying), at most 8 of them for one org
  (`node_share_limit`), 3 per user and 10 per org per panel process, 15 minutes without input,
  1 hour per session, 64 KiB per input message, 256 queued input messages per session on the
  agent. Input is paced by a token bucket in the panel (256 KiB/s, 64 KiB burst); while it waits
  the panel does not read the socket, so the backlog stays in the browser's TCP window. On the
  node stream, which every command for that node shares, terminal input, resize and close go
  through a bounded per-session queue (64 messages) and one writer goroutine; if the queue stays
  full or one send takes longer than 5 s, the session ends (`node_busy`) instead of holding the
  browser. (The stream's send lock itself is shared, so a stuck stream still delays other
  commands to that node until the agent is dropped by its heartbeat timeout.) Output is read in 16 KiB chunks
  through a token bucket (1 MiB/s, 256 KiB burst); waiting for tokens stops the reads, so a flood
  blocks the process's writes instead of filling memory. The panel buffers 256 output messages
  per session and ends the session (`output_overflow`) rather than block the node's stream.
  Agent output goes through the same per-session queue as everything else (256 messages), so a
  slow panel stream backs up to the PTY too.
- **Redaction (best effort)**: output passes through `redact.Stream` with the values the
  container's logs are redacted with (RunContainer redact values seen by this agent, plus the
  values of the env keys in `berth.redact-env`, read from the container). Unlike logs, a terminal
  cannot wait for a newline: the stream emits everything that can no longer be part of a match
  and holds back only a tail that is a prefix of some secret, releasing it after 30 ms of quiet.
  A value printed in pieces with pauses, or transformed (hex, reversed, split by the program,
  base64 at an odd offset), is not caught. **A terminal is a shell inside the container with the
  container's environment: anyone allowed to open one can read every variable value** (`env`
  output is masked, `env | base32` or `od -c /proc/1/environ` is not) and anything else the
  process can. That is why it is owner-only by default
  and the UI says so in a permanent warning bar. Input is never redacted, logged or audited.
- **Ending a session**: Docker cannot kill an exec process, and closing the attach connection
  does not end it (the shim keeps the PTY open; verified). On close, idle/max timeout or a
  disconnect of the panel stream, the agent signals the exec's session: it reads the exec PID
  from `ExecInspect` and sends SIGHUP to every process on the host whose session id is that PID
  **and** whose `/proc/<pid>/cgroup` names the container (so a recycled PID or a PID from another
  namespace hits nothing), then SIGKILL after 2 s, then drops the connection after 1 s more. This
  needs a root agent in the host PID namespace (the production install). A non-root agent cannot
  signal container processes; under gVisor the reported PID may not be a host PID, and the cgroup
  check then refuses it. In both cases the session still ends and frees its slot, but the process
  keeps running without a terminal until it exits on its own (a shell waiting for input does not;
  it remains until the container is replaced).
- **Panel restarts / node disconnects**: sessions belong to one agent stream; when it ends the
  agent hangs up its sessions and the panel ends the socket with `node_offline`.
- **Revocation**: access is checked when the socket opens and again on every 30 s ping: the
  login session (`SessionUser`, so expiry and logout count), the membership and its role against
  `terminal_for_members`, and the instance (same container, still starting/healthy/draining).
  A registry of open terminals keyed by (org, user) lets `DELETE`/`PATCH` of a member, an org
  PATCH that changes `terminal_for_members` and logout trigger the same check at once. A failed
  check sends `{"type":"error","code":"revoked"}` (or `not_found` for a stopped instance), closes
  with 1008, stops relaying input and output, and hangs the process up. Store errors other than
  "not found" keep the session (the next tick checks again). Session expiry has no hook: it is
  noticed within 30 s.
- **Browser**: `@wterm/react` (DOM renderer: native selection, copy/paste, find, screen-reader
  input) on the libghostty VT core (`@wterm/ghostty`, Ghostty's parser compiled to WebAssembly).
  The core and its WASM are imported only when a terminal connects (`web/src/lib/terminal-core.ts`)
  and are served as a hashed `application/wasm` asset; if they fail to load, wterm's built-in core
  stands in. Theme colours come from the `--tty-*` tokens, re-read on a light/dark switch. The CSP
  allows `'wasm-unsafe-eval'` (WebAssembly compilation only, no JavaScript eval) and
  `style-src-attr 'unsafe-inline'` (wterm colours cells with style attributes; `<style>` elements
  still need the nonce) and nothing else unsafe.
- **Proven by**: `internal/agent/exec_test.go` (fake runtime: echo, redaction across writes,
  resize, exit codes, close/idle/max/limits, SIGHUP→SIGKILL→drop, rate limit),
  `internal/agent/exec_docker_test.go` (`//go:build docker`, busybox: echo with a redacted env
  value, `stty size` before and after resize, exit code, idle timeout, refusal of system
  containers, other instances and shell-less images; as root it also checks that close kills the
  shell and its jobs), `internal/panel/agentsrv/exec_test.go` and `exec_queue_test.go` (stuck
  node stream), `internal/panel/api/terminal_test.go` (handshake, Origin, CSRF, cross-org,
  roles/setting, caps including per node, relay, audit without content),
  `internal/panel/api/terminal_revoke_test.go` (each revocation path, periodic re-check, input
  rate) and the
  real-panel browser suite (`web/e2e-real`, against the devserver's echo shell).

**Instance diagnostics (no shell needed).** The terminal answers `no_shell` for images built
from scratch or without `/bin/sh`, which are the hardest to debug. `GET
/orgs/{org}/instances/{instance}/diagnostics` shows what the engine reports instead, so it
needs nothing inside the image. The panel (`internal/panel/api/diagnostics.go`) applies the
terminal's checks (org-scoped instance, `core.CanOperateTerminal`, no database proxies, running
instance on an online node), a per-user rate limit and an `instance.diagnostics` audit entry
(who and which instance, never content), then sends the agent `DiagnoseInstance`
(`agentsrv.Registry.DiagnoseInstance`, 30 s cap) and returns `core.InstanceDiagnostics` with
`Cache-Control: no-store`. The agent (`internal/agent/docker/diagnose.go`, an optional
`InstanceDiagnoser` on the runtime like `VolumeMeasurer`; the result is never cached) refuses
containers that are not the named `berth.instance`, system or `berth.no_exec` ones as
`not_found`, then reads: container inspect (state, started/finished, restart count, exit code,
OOM flag, engine error, runtime, memory limit, mounts, published ports), image inspect (digest),
one stats sample with the engine's previous-sample option (memory like `docker stats`, CPU as a
rate), the engine's `top`, and the size of each service volume from the cached volume usage
(`VolumeUsage`; the first call may not have it). Environment values are never read into the
answer. The configured entrypoint/command, the engine's error text and the process rows go
through the redactor of the container's logs (the `RunContainer` values, the `berth.redact-env`
values and `berth.files` TLS file contents, not user `config_files`); if those cannot be loaded
the three are omitted with `command_omitted: true` and a note.
Mounts carry the target, kind (named volume, anonymous volume, tmpfs, bind), the volume's name
and read-only flag, never a host path. The wording of the exit comes from
`core.InstanceExitMessage`, shared with the deployment timeline. An old agent answers "unknown
command", which the panel maps to `agent_too_old` (501) at once, not a hang. Under gVisor
(`runsc`), `ContainerTop` is skipped because the engine lists host sandbox processes rather than
the application's; inspect, image inspect, mounts, ports and cgroup stats remain available.

**File access in gVisor containers.** Under gVisor the root filesystem lives in the sandbox,
so Podman's archive API cannot read or write a running container (and Docker's writes to
`/tmp` land beside the sandbox's own `/tmp`). The agent writes temporary files (the MongoDB
backup and import configuration) through a shared exec helper (tar run in the container as
root, like the archive API), and falls back to it where the archive API fails: shell
detection, file secrets, database control file reads and external TLS rotation. The CLI
terminal sends Ctrl-D on piped stdin EOF and waits for the shell's exit instead of closing the
socket, so piped input runs.

## 14. Database external access

An opt-in public port for a database service (Dokploy's "external credentials"). Packages:
`internal/panel/dbexternal` (rules, port reservation), `internal/panel/api/external.go`,
`internal/panel/deploy/external.go`, `internal/agent/docker/external.go` (publishing, label) and
`internal/agent/eastwest/external.go` (the allowlist chains). API contract in API.md "Database
connection and external access".

- **Scope**: database services (`source.type = database`) only, production environment only
  (previews stay internal). One setting per service: `enabled`, `requested_port` (0 = auto),
  the assigned `port`, `allow_cidrs`, and the node the port is reserved on
  (`database_external_access`, migration 0008). Each instance started with an external port
  records it (`database_external_holds`, migration 0016, written before `RunContainer`).
- **Ports**: 1024-65535, never a platform port (22, 80, 443, 3478, 7000, 7001, 8082, 8083, 8085,
  8090, 18080, 18081, 18082, 18083, 18090, 18443, 41641: SSH, the ingress, the panel, Headscale
  and STUN, Traefik's API and metrics as `install.sh` and the agent's defaults set them, the
  agent's edge proxy (`install.sh` 8090, default 18090), development ports and the tailnet; the
  panel's own `--http`/`--grpc` ports, the registry port) and never Docker's ephemeral range
  32768-60999, where backend ports are published and which the mesh ACL opens between nodes. An
  external port is bound on every address, so a loopback port of the platform would be taken
  over (the edge's, which Traefik sends every protected hostname to). The agent checks again
  with the node's real values: `RunContainer` with an external port equal to its `--edge`,
  Traefik API or metrics port, or one any host process listens on (`/proc/net/tcp{,6}`, any
  address), fails before any rule or container is created. Reserved per node: an enabled row
  placed on the node (unique index on `(node_id, port)` where `node_id <> ''`) and the hold of a
  live (starting, healthy, draining) instance on the node, which keeps a port that was turned off
  or moved reserved while its container still publishes it ("closing"); `SetExternalAccess`
  checks the holds inside its write transaction. A database not placed yet reserves nothing (so
  no org can squat a port on every node): its port is checked when a deployment places it. Auto
  picks from 20000-29999 and keeps its port while it stays free; a concurrent pick that loses
  the unique index picks again. The port check is cross-org (the system query returns port
  numbers only), and a conflict says only "used by another database on this node".
- **Placement**: the port is reserved where the database runs: the API takes the node of the
  running production instance (for a replicated database the port is published by the proxy
  instance on that node, which always reaches the primary, §16b, or, for a replicated Redis in
  forwarder mode, served by that node's dataplane; "External TLS in the dataplane" below); a database not placed yet reserves it on its first deployment
  (`RunContainer` time; auto re-picks if taken there, a custom port fails the deployment with a
  clear message). An enabled database is pinned to that node (its data volume is there too): a
  deployment while the node is offline fails instead of moving it. A pin to a node that was
  removed is not: `DeleteNode` clears `node_id` of every row placed there (migration 0016 does
  it for nodes already gone), the API drops such a pin on the next change, and a deployment
  that still finds one ignores it with a warning event and reserves the port where it lands.
- **Changes**: the toggle and the port are part of the container (Docker port bindings), so
  changing them queues a deployment with `trigger: config` (recreate: brief downtime; the API
  response and the UI say so). Until that deployment has replaced the container (it may fail,
  e.g. on an image pull), the old container still publishes the old port: the port stays
  reserved through its hold, the API reports `state: closing` with `closing_ports`, and it is
  closed at once with `SetExternalAllowlist` carrying `ExternalPort.closed` (every source
  dropped; also sent as `allow_cidrs ["0.0.0.0/32", "::/128"]`, which no client has, so an agent
  without the flag drops every source too). Turning access back on while that container holds
  the port reopens it with the current list. An allowlist-only change is pushed live:
  `SetExternalAllowlist` to the node of the running instance, which rewrites its rules without a
  restart; if the node cannot be told (offline, older agent) a redeploy is queued instead.
  The stored list becomes effective only after the agent confirms the update or a replacement
  starts successfully; an unreachable node or failed deployment leaves enforcement unconfirmed.
- **Agent, publishing**: `RunContainer.external_ports` (`{container_port, host_port,
  allow_cidrs}`, validated again: host port outside the ephemeral range, canonical prefixes,
  at most 8 ports and 50 ranges) adds a second binding of the container port with an
  unspecified host IP (Docker binds `0.0.0.0` and `::`): cloud public IPs are usually NAT'd to
  the interface address, so binding a specific public IP would not work. The backend binding
  stays as it is and `backend_addr`/reconciliation ignore the external host ports. The ports
  are recorded in the agent-owned label `berth.external` (JSON; a panel label of that name is
  dropped), which is how the rules survive agent restarts; `RunContainerResult.
  external_host_ports` says what Docker bound (an agent without the feature leaves it empty and
  the panel fails the start rather than claim a port that is not open).
- **Agent, allowlist** (in the same `iptables-restore --noflush` document as §11's chains, for
  IPv4 and IPv6): `BERTH-EXTERNAL`, jumped to from `DOCKER-USER`, per external port: `-o <the
  container's bridge> -p tcp -m conntrack --ctstate DNAT --ctorigdstport <host port>
  --ctreplsrcport <container port>` from each allowed range of that family → RETURN, else DROP.
  `BERTH-EXTERNAL-INPUT`, jumped to from `INPUT`: the same host port arriving on any interface but
  `lo` (Docker's userland proxy, e.g. IPv6 clients of an IPv4-only network) → allowed ranges
  only. An empty allowlist writes no rule (open to all; the API flags `open_to_all`); a list
  whose entries are all unreadable stays closed, as does a port set `closed` (persisted in the
  agent's override file, so it stays closed across agent restarts). Rules for a container about
  to be created are written before `RunContainer` creates it, so the port is never open in
  between. Only one container can publish a host port, and the INPUT rule matches the port
  alone, so per host port only one container's rules are written: a running container's, else
  the one about to be created, else the newest stopped one (its rules must exist before Docker
  restarts it); a stale stopped container never applies its list to the database that holds the
  port now. Containers that are gone lose their rules and overrides at the next rewrite (every
  30 s, on every apply). Direct routing to the container address (not DNAT'd, so never matched
  here) is dropped by §11's chain.
- **Tenant isolation**: the external port gives other tenants nothing: a container on any Berth
  bridge that dials a host address (including the node's own public-facing address) is dropped
  by §11's chain (matched on the conntrack original destination, before Docker's DNAT can route
  around it), and the userland-proxy path is dropped by `BERTH-ISOLATION-INPUT`. Containers of
  the database's own environment use the slug. What remains is the public internet: a tenant's
  container can still reach the port the way any internet client can, through the public IP
  when the cloud hairpins NAT (then its source is the node's public address, which the
  allowlist does not include unless added).
- **Enforcement failure**: the chains need root. Without it (or when `iptables-restore` fails,
  or the IPv6 document fails on a host with a global IPv6 address, since Docker also binds
  `::`) a nonempty allowlist prevents publication. An explicit live allowlist update failure
  disables restart and stops the affected external container where supported; panel fallback
  requests a stop on older agents. A listener the dataplane serves closes in the same case: it
  stays only while the kernel's rules hold exactly its allowlist, so a failed periodic rewrite
  does not close it. If the node is unreachable or Docker cannot stop it, closure
  remains unconfirmed. Later firewall loss during periodic reconciliation reports failure and
  retries rules, but does not automatically stop existing containers. The agent reports
  `external_allowlist=false` with the reason, and
  the API returns `allowlist_enforced: false` per database so the UI warns "白名单未生效", with
  a fixed reason (`allowlist_error_code`: `not_root`, `docker_iptables_off`, `ipv6_failed`,
  `firewall_failed`; the node's raw iptables or Docker output stays on the platform admins'
  Nodes page). An allowlist that includes the mesh ranges or a node's backend address is
  accepted with a warning (`allowlist_internal_range`): those sources are the platform's own
  nodes and containers. After a
  Docker restart (which recreates `DOCKER-USER` empty) the rules are back within 30 s, as for
  isolation.
- **External host** (`external.host`, with `host_source`), first that is set:
  1. `admin`: the node's `public_address`, an IP or DNS name a platform admin sets on the
     Nodes page (`PATCH /nodes/{node}`, migration 0011). Agents never write it (`UpsertNode`
     keeps it on conflict, `UpdateNodeIfSerial` leaves it out).
  2. `node`: the node's `public_ip` as its agent reports it in Hello and every Heartbeat: the
     agent's `--public-ip`; else the default-route IPv4 address when public; else the cloud
     metadata service's external IPv4 (link-local `169.254.169.254`, asked in parallel with
     1-3 s timeouts, no proxy, no redirects: GCP `.../access-configs/0/external-ip` with
     `Metadata-Flavor: Google`, AWS IMDSv2 token then `public-ipv4`, Azure, DigitalOcean,
     Hetzner); else a public default-route IPv6 address. Re-detected every 10 minutes (a
     failed detection keeps the last address; an empty heartbeat field never clears it). No
     third-party "what is my IP" service is called.
  3. `panel`: the panel's `--public-ip`, unless it is loopback or unspecified (the default
     `127.0.0.1` would make a broken URL).
  Otherwise `host` is `""`, no URL is built, and the UI explains how to set it. The cloud
  security group must allow the port; Berth cannot.
- **Credentials**: `GET .../connection` never carries a value: the user, database, the
  variable holding the password and a URL template with a `<password>` placeholder. Members
  and owners can reveal the current values and the full internal and external URLs with
  `POST .../connection/reveal` (§5; viewers cannot), masked in the UI until the eye or a copy
  button is pressed. External access is TLS-only: PostgreSQL, MySQL and Redis
  publish it on a TLS-only listener of the proxy that owns the external port (a second
  PgBouncer on 6432 and ProxySQL on 3307 in front of the first, an HAProxy frontend on 6380; a
  replicated Redis in forwarder mode has no proxy and the agent's dataplane terminates TLS, below),
  started by the proxy script when the certificate files are present; internal clients keep the
  plaintext listener and switchovers (PAUSE, primary rewrite, the ProxySQL monitor) are
  unchanged. MongoDB and libSQL have no TLS listener and cannot be exposed. Access saved before
  it became TLS-only is reconciled at panel start against live external-port holds, even when
  certificate metadata already says TLS. The panel queues a config redeploy to publish the TLS
  listener; unsupported engines are disabled and redeployed without publication. The legacy
  plaintext listener is never closed or stopped from startup: its container is also the one
  internal clients reach the database through, and the redeploy stops it only once it has
  checked that the replacement can start on that node (an agent that installs container
  files, a node that enforces the allowlist when one is set). Until the TLS proxy is live the
  port shows in `external.legacy_plaintext_ports` (and `closing_ports`); a replacement that
  cannot start fails its deployment with the reason and leaves the database serving in
  plaintext rather than down. Clients must switch to TLS with the downloaded CA. The proxy receives
  the certificate and key over mTLS as container files; the key is sealed in the panel store and
  never enters argv, and the proxy's `BERTH_EXTERNAL_TLS_FINGERPRINT` lets the panel replace one
  whose certificate changed. Members can download the public certificate through an audited
  no-store endpoint. Certificates are self-signed trust anchors independent of the panel CA,
  name-constrained to the public host, issued before exposure, and refreshed on configuration
  deployment when the public hostname changes or expiry is within 30 days; no periodic renewal
  runs. A changed certificate requires clients to download the new trust anchor. Connection
  metadata describes desired settings while a deployment is pending. MySQL's `?tls=berth`
  requires a registered go-sql-driver/mysql TLS configuration with the downloaded certificate
  and matching ServerName; CLI clients use `--ssl-mode=VERIFY_IDENTITY --ssl-ca=ca.pem` with the
  shown public host. The allowlist can be saved before exposure;
  an allowlist does not encrypt them. Audit: `database.external_access` with enabled, port,
  requested port, ranges and what was done (redeploy, live push), never credentials;
  `database.credentials_revealed` with the environment for every reveal, never the values.
- **Platform certificate** (`tls_issuer: "platform"`, the alternative to the self-signed trust
  anchor above, DNS-PROVIDERS-AND-DB-TLS.md §4): a publicly trusted `*.db.<base domain>`
  wildcard the platform issues and renews through its default DNS Provider when any database has
  `tls_issuer: "platform"` or a platform admin turns on the "database certificate" switch
  (`PUT /platform/https/db-certificate`); the certificate record's `Purpose: "db-external"`
  keeps it out of route rendering (it has no routing host) and visible on the unified
  certificate records page. `host` is then always `<org slug>-<service DNS label>.db.<base
  domain>`, independent of node placement (unlike the self-signed `host` above); switching to it
  needs `--base-domain`, a non-`"db"` org slug, a platform default Provider, and the wildcard
  itself already issued (`409 certificate_pending` otherwise), and it is checked whether or not
  external access is enabled yet. `certs` reconciles one A record per such host to the
  database's node's public IP (`DNSRecords.UpsertA`/`DeleteA`, Cloudflare/AliDNS/DNSPod,
  restricted to names under `*.db.<base>`) on placement change and every `Sync` round;
  `POST .../external-access/dns-check` compares the host's resolution against the database's own
  node (not an ingress node). The proxy script is told the new certificate without replacing the
  container: `agent/dbcontrol`'s `external_tls_rotate` writes the files and reloads in place
  (HAProxy `SIGUSR2`, PgBouncer `SIGHUP`, ProxySQL `PROXYSQL RELOAD TLS`; a dataplane-served
  Redis port has no proxy: the row is updated and the node's next east-west set, asked for at
  once, carries the new certificate), and
  `external_tls_config`'s fingerprint is read from the file on disk instead of the container's
  env so `ensureProxies` recognizes the hot-reloaded certificate and does not fall back to
  replacing the container. `GET .../external-access/ca.pem` is `404 publicly_trusted` for this
  issuer (there is nothing to pin); clients use their platform trust store (`sslmode=verify-full`
  with no `sslrootcert`, MySQL `?tls=true`, `rediss://`).
- **External TLS in the dataplane** (a replicated Redis in forwarder mode, §11; agents with
  `Hello.db_forwarder_external_tls`): no container publishes the port. The deployment reserves
  it and prepares the certificate exactly as for a proxy (`externalPorts`, `externalTLS`; the
  same port, host and certificate, self-signed or platform, so clients change nothing), then
  pushes the node's east-west set, whose `RedisRoute.external` (port, allowlist, closed,
  certificate, key) the panel lists while access is enabled and placed on that node, the node's
  agent serves external ports, a certificate exists and **no live container of the database
  holds the port** (a hold means an HAProxy proxy publishes it: the dataplane stands back, and
  takes over once it stopped; the pre-`RunContainer` sync removes the dataplane listener before a
  proxy that is about to publish the port binds it, so the two never compete). The key travels
  only in that node's set over the mTLS stream (the version string excludes it, the agent's
  state file strips it) and to the dataplane over its local socket, memory only.
  - *Listener*: the dataplane listens on `[::]:<port>` (dual stack; all host addresses, as
    Docker's `0.0.0.0`/`::` binding did; IPv4 only on a host booted without IPv6), not bound to a bridge, terminates TLS (TLS 1.2 or
    newer, as HAProxy's `ssl-min-ver TLSv1.2`; no client certificates; Go's default suites, TLS
    1.3 with AES-GCM or ChaCha20, X25519MLKEM768 negotiated in practice; the certificate chain
    as stored, leaf first) and forwards to the member answering `ROLE master` with the same
    tracker as the internal route (its own probes). A handshake must finish within 10 s
    (waiting for a slot included), at most 64 server flights (key exchange and signature) are
    computed at once per dataplane (the rest wait within their 10 s; a client that has not sent
    its ClientHello holds no slot), and at most 20 000 connections per port; once established there is
    no idle deadline, both legs get keepalive (30 s/10 s/3) and `TCP_USER_TIMEOUT` 60 s like
    internal connections, and the backend leg is plaintext on the node (to a local member's
    container address, or a member's mesh address). A failover closes the old master's TLS
    sessions like internal ones.
  - *Allowlist*: the agent writes the port's rules into `BERTH-EXTERNAL-INPUT` before the
    listener opens: traffic from Berth bridges continues to `BERTH-ISOLATION-INPUT` (which drops
    a container dialling a host address), allowed ranges from anywhere else are accepted (in
    `INPUT`, so a host firewall does not close a port Docker's DNAT used to route around), the
    rest of the port is dropped; an empty allowlist accepts every address. A restricted listener
    is not served while the rules are not enforced (the apply reports it), a closed one never.
    An allowlist change is pushed live with the east-west set (`api.ExternalListeners`, no
    redeploy); an established session from a source no longer allowed stops receiving
    packets and is reclaimed by the user timeout.
  - *Rotation*: a new certificate (or the same one pushed again) serves the next handshakes;
    established sessions keep theirs.
  - *No holds*: nothing is recorded in `database_external_holds` for the dataplane's listener;
    the enabled row reserves the port. Turning access off or moving it removes the listener at
    the node's next set (at once for a connected node); there is no `closing` state for it.
  - *Restarts*: an agent restart keeps the listener and its sessions; a dataplane upgrade keeps
    the listener but closes established TLS sessions (once); a dataplane crash closes both until
    it is back (§11 "Dataplane process").
  - *Measured* (`tools/fwdbench/results.md`, medians of 5 runs, a client dialling a host
    address, full handshakes): TLS handshake p50/p99 442/638 µs against 561/822 µs for the
    deployed HAProxy proxy, PING over TLS 19/25 µs against 23/31 µs, SET/GET -P 1 116k/121k
    ops/s against 28k/27k (96k/100k without its CPU limit), 13.4 against 18.2 µs CPU per request.
- **DNS enumeration** (`deploy.platformExternalAccesses`): a database is "live" for DNS and for
  certificate hot reloads when its proxy runs, or, for a replicated Redis in forwarder mode (no
  proxy instance: the node's dataplane serves the port), when any member runs. Such a Redis is
  rotated through its row and the node's east-west set. `DBRecordsWanted` therefore keeps its
  record across `certs.reconcileDBRecords`, follows `ExternalAccess.NodeID` when the pin moves,
  and drops it only when access is disabled. A hand-made `CNAME` for the same host (the workaround
  used while the record was missing) conflicts with the platform's `A` record: delete it, then the
  next `certs` sync writes the record; the provider refuses an `A` next to a `CNAME`, which is
  logged ("database DNS record reconcile").
- **Multi-ingress** (optional, off by default; `database_external_access.multi_ingress`,
  `database_external_ingress`, `nodes.database_ingress`, migration 0095; `internal/panel/dbingress`,
  `internal/agent/eastwest/ingress.go`, `internal/agent/netfwd/pgneg.go`): besides the database's
  own node, ingress nodes listen on the same external port and forward over the private network to
  the database, so a client may be sent to the nearest or any healthy ingress.
  - *Scope*: PostgreSQL and Redis, `tls_issuer: "platform"` only (one wildcard certificate covers
    every node; a self-signed one is name-constrained to one host). It adds listeners; the database
    stays pinned to its node and keeps that node's listener, so enabling or disabling it never
    redeploys or moves members or volumes. Unpinning the database from its node (dropping the
    node-local listener) is not part of it.
  - *Authorization and reservation*: a platform admin marks a node `database_ingress` (so no
    tenant can place a listener or squat a port on nodes not offered); the database selects 1-8 of
    them in preference order. The one port is reserved on every selected node against other
    databases' pins, live holds and ingress listeners (cross-org, answered only "conflict"), checked
    in the same transaction as the write (`SetExternalIngressNodes`, `SetExternalAccess`) and by
    `dbexternal.Assign`'s auto pick. The agent additionally refuses reserved ports and ports a host
    process listens on.
  - *Panel loop* (`dbingress.Manager`): every 30 s and on any change (API write, certificate
    renewal, route refresh, node authorization) it computes each eligible node's full listener
    set through the org-scoped store and pushes `ApplyDBIngress` where the set changed, was not
    acknowledged, is not what the node reports (a restarted agent lost the keys), or the node
    reconnected. Eligible: authorized, in service, connected, `Hello.db_ingress` (older agents are
    never sent a set; the view says `agent_too_old`). Backends: PostgreSQL, the healthy PgBouncer
    proxy instances' backend addresses (so connections go through the pooler, which routes to the
    primary and handles switchover as for internal clients); Redis, the forwarder route (members
    the node can dial, recorded primary, probe user), which follows `ROLE master`. No backend:
    the listener is `closed` (port kept, every source dropped), not open to a dead end. The key
    and probe password travel only over the mTLS stream and are memory-only on the agent.
  - *Agent*: a listener reuses the external-listener path of §11 (`extRoutes`/`extRules`): the
    dataplane listens on `[::]:<port>` (dual stack), terminates TLS and forwards. It needs the
    dataplane's external-TLS section and the isolator's INPUT chain, and nothing else of the
    forwarder (no virtual IPs, no DNS, no bridge-bound routes). So a node without the forwarder
    serves it too: on a **Podman** node whose forwarder is off (not root, a `--vip-range` conflict, a
    dataplane that cannot serve; with it on, the forwarder's own dataplane connection serves the
    listeners), `newIngressDataplane` (`internal/agent/forwarder.go`) still starts and
    connects the dataplane and gives the east-west manager only its external routes
    (`eastwest.Config.Ingress`; with the forwarder on, `Forward.External` is used and `Ingress`
    ignored). The dataplane is the same process and unit; the agent pushes it no routes or DNS
    there beyond one empty set when it connects, which clears what a previous Docker install of
    the data dir left in a surviving dataplane (external listeners are kept), so aardvark-dns
    and the HAProxy envproxies are untouched. The allowlist rules are the
    ones a published database port already has on Podman: `BERTH-EXTERNAL-INPUT` in the `filter`
    table's INPUT (only the forwarded-traffic chains live in `mangle` on Podman). Berth does not
    edit firewalld: the operator opens the ingress port there (and in the cloud security group),
    a firewalld drop is not overridden by Berth's ACCEPT; the allowlist is a
    rule in `BERTH-EXTERNAL-INPUT` for both families, written before the listener opens, matching
    the **client's own address**: the connection ends on this node, so nothing a downstream hop does
    can change the source, and the leg to the database is the platform's private network, never
    reachable from outside. A restricted listener is withheld while rules are not enforced; a closed
    one is never served; a removed one closes before its rule goes (DROP until closed).
    PostgreSQL listeners speak the PostgreSQL negotiation, not generic SNI: `SSLRequest` is answered
    `S` before the handshake, `GSSENCRequest` `N`, PostgreSQL 17 direct TLS (ALPN `postgresql`)
    works, a plaintext startup or cancel gets an `ErrorResponse` and is never forwarded, and bytes
    pipelined behind the `SSLRequest` fail the handshake instead of reaching the pooler.
  - *Confirmation*: every 20 s each open listener is checked from the node itself over loopback (not
    subject to the allowlist): the listener serves the certificate it was given and it has not
    expired, the protocol negotiation answers, and a connection reaches the database (Postgres:
    the connection stays open after the handshake, i.e. the proxy dialed; Redis: `PING` answered by
    the master). The result rides on every heartbeat (`Heartbeat.db_ingress`) and the apply result.
    No credentials are sent or logged.
  - *DNS*: `DBRecordsWanted` publishes the first selected node (the owner's order) whose report is
    fresh (90 s), names the set last sent, says `serving` and has done so for 20 s; none: the
    database's own node. The host keeps a single `A` record (the DNS providers write one record per
    name), so this is a preference with failover, not load balancing; a failed or unconfirmed
    ingress never produces a record. A sync (at least every 30 s) that sees a service's ready
    nodes change calls `certs.Manager.DomainsChanged`, so the record follows at once rather than
    at the certificate manager's 10-minute interval (A record TTL 60 s). Podman nodes can be
    ingress nodes: a listener needs only the dataplane, not the forwarder (see *Agent*), so a
    Podman agent whose forwarder is off still advertises `Hello.db_ingress` while `db_forwarder` is false. One that does not
    (an agent from before this, or a dataplane that cannot start: not root, or a resolver on a
    wildcard `:53`, which the dataplane's start-up check refuses for the whole process; the reason is in the agent's log) is
    `agent_too_old` here.
  - *Changes*: allowlist, port, certificate renewal, a proxy or primary move (the backends are
    recomputed from the live instances), a node going up or down and the off switch all converge
    through the same loop. Disabling external access, or withdrawing a node's authorization, closes
    the listeners at once (fail closed). Turning the mode off, or deselecting a node, removes the
    node from DNS first and keeps it listening for 3 minutes (`DrainFor`) so clients that resolved it
    earlier are not cut. A panel restart during a drain closes it immediately (the safe direction).
    The deselected row is already gone, so the manager reports the draining ports
    (`DrainingPorts`) and `dbexternal.Assign` treats them as taken on that node (`Policy.Draining`)
    until the listener has closed.
  - *The database's own node*: the API refuses it when the list is chosen, but the database can
    move onto a listed node later (offline evacuation, redeploy). The saved list is kept, and the
    manager never serves ingress on the node the database currently runs on (view reason
    `database_node`, and a listener already there is closed at once, not drained: the database
    publishes the same port there). DNS then simply skips it; if the database moves away again the
    node serves again.
  - *Reconnect boundary*: an agent or dataplane upgrade keeps listeners but closes established TLS
    sessions once (their TLS state lives in the process); a Redis master change closes the old
    master's sessions; a PgBouncer switchover is the pooler's own behaviour. No already open session
    is moved to another primary.
  - *Not done here*: several `A` records per host (needs the DNS provider interface to hold record
    sets), MySQL (ProxySQL's own handshake negotiation), unpinning the database from a node, web UI.
- **Proven by**: `internal/panel/dbexternal` (reserved ports, CIDR parsing, assignment and
  uniqueness), `internal/panel/dbingress` (listener sets, authorization, readiness, drain,
  revocation), `internal/agent/netfwd/pgneg_test.go` (SSLRequest, GSSENCRequest, direct TLS,
  plaintext refusal), `internal/agent/eastwest/ingress_test.go` (rules for both families, fail
  closed, withheld, restart, end-to-end check), `internal/panel/store/sqlite/external_ingress_test.go`
  and the cross-tenant cases, `internal/panel/deploy/dbcert_forwarder_test.go` and
  `dbcert_ingress_test.go` (DNS for a forwarder-mode Redis, node moves, only disabling removes the
  record, ingress DNS), `internal/panel/store/sqlite/external_test.go` and the cross-tenant cases,
  `internal/panel/api/external_test.go` (validation, 409 across orgs without leaking, role,
  redeploy vs live push, closing: closed push, reserved until replaced, audit, no password in
  any response), `internal/panel/api/crossorg_external_test.go` (other org's ids 404, pin to a
  removed node dropped), `internal/panel/api/reveal_source_change_test.go` (an app turned into a
  database by PATCH, or behind the API's back, reveals nothing),
  `internal/panel/deploy/external_closing_test.go` (a disable whose redeploy fails keeps the
  port reserved; pin to a removed node ignored), `internal/agent/extports_test.go` (the agent
  refuses its own and host-occupied ports), `internal/panel/api/reveal_test.go`
  (reveal: viewer 403, CSRF, cross-org 404, non-database 422, replaced values, IPv6 URL, audit
  without values, `no-store`, rate limit; node public address and host precedence),
  `internal/panel/secrets` (only the database's own credential keys decrypt),
  `internal/agent/publicip_test.go` (detection order, metadata providers against a fake
  link-local server, last-known address kept), `internal/panel/deploy/external_test.go`
  (ports only for enabled production databases, pinning, port taken at placement, old agents),
  `internal/agent/docker/external_test.go` (bindings, label, backend address), golden rule
  documents in `internal/agent/eastwest/testdata` (IPv4/IPv6, empty list, several ports; also
  checked with `iptables-restore --test`), and two `//go:build docker` tests: a real Postgres
  published on a test port and queried from the host with SCRAM over its external port
  (`internal/agent/docker/external_docker_test.go`), and the allowlist enforced inside a
  `docker:dind` node, including that tenants on the node cannot reach the port through the
  node's address (`internal/agent/eastwest/external_docker_test.go`), and that a host routing
  the container subnet via the node cannot reach the container address directly while the
  published port, the backend address (from another node and from the node itself) and the
  slug still work, on Docker 27 and 29 (`external_route_docker_test.go`,
  `BERTH_TEST_DIND_IMAGE=docker:27-dind`).

## 15. Preview protection and toolbar

Packages: `internal/gatetoken` (token format, shared), `internal/panel/gate` (authorize
endpoint, share link signing, the edge table), `internal/agent/edge` (the proxy) and
`web/toolbar` (built into `internal/agent/edge/assets`). API contract in API.md "Preview
protection and toolbar".

```
 browser ──https──▶ Traefik (ingress) ── Host(`<protected or toolbar host>`) ──▶ edge 127.0.0.1:8090 ──▶ backends
    │                    │                                                   (gate, /_berth/*, inject)   (mesh IP:port)
    │                    └── /.well-known/acme-challenge/ (web) ──▶ panel (unchanged)
    │
    │ 1. GET https://web-pr-1.acme.preview.example.com/dash   (no cookie)
    │    ◀── 302 <panel>/gate/authorize?host=…&rd=/dash&state=N   N = id ‖ S ‖ H(B)
    │        + Set-Cookie __Host-berth_bind=B (30 d, kept if present)   + __Host-berth_gate_state_<id>=S (10 min)
    │ 2. GET <panel>/gate/authorize?…  (panel session; else 302 /login?next=…, back here after login)
    │    panel: host → domain (System().AllDomains) → Org(domain.org): environment, project;
    │           membership(org, user) any role (selected_projects: a project grant); environment protected
    │    ◀── 302 https://web-pr-1…/_berth/callback?t=<gate token, nonce N>&rd=/dash
    │ 3. GET /_berth/callback   edge: signature, host, org+env, expiry, state_<id> == S, H(bind) == H(B)
    │    ◀── 302 /dash   + Set-Cookie __Host-berth_gate=<token>; Secure; HttpOnly; SameSite=Lax; Max-Age=<left>
    │        (refused: 302 rd once to restart, then 302 /_berth/signin-failed; never a page at the token URL)
    │ 4. GET /dash  (gate + bind cookie)   edge: verify token and binding, strip Berth cookies /
    │        _berth_share / X-Berth-* (also X_Berth_*), proxy, mark the response private,
    │        stream-inject <script src="/_berth/toolbar.js" defer data-berth-toolbar> before </body>
```

- **Which hostnames.** `gate.EdgeInput` (called by the route refresher on every render) takes
  every domain whose environment's project has `protection.previews|production` or
  `toolbar.previews|production` on for that environment kind (defaults: previews protected and
  with the toolbar, production neither; projects created before have the same). Their routers
  keep their names (`dom-<id>`, `wake-<id>`, so preview activity still counts) and point at the
  `berth-edge` service, whose URL is the literal `${BERTH_EDGE_URL}` that the agent replaces
  (`--edge`, default `127.0.0.1:18090`; `install.sh` passes `127.0.0.1:8090`) on nodes whose
  edge runs (see "Edge availability"). The ACME router is untouched. A (service, environment) whose every domain goes through the edge gets no
  Traefik service; the edge holds its backends (weighted like a canary, with active health
  checks on the service's health path every 10 s and passive skipping of a backend that refused
  a connection for 10 s). Backends take turns by weight; a turn passes to the backend of the same
  weight (and region choice) with the fewest open requests when the one whose turn it is has at
  least 2 more. Counts are per edge; an upgraded connection or event stream counts only until it is
  established, and a backend that answered 5xx or dropped a connection in the last 10 s takes no turns of others (failing
  fast must not look idle). Only equal weights are compared, so load does not change a canary's
  split, except an even one (50/50), where the slower version gets less. The active check uses the service's `health.timeout_seconds`
  (`EdgeHost.health_timeout_seconds`, the value Traefik's check gets; 2 s from an older panel,
  at most 60 s). One failed check keeps the backend: it is checked again after 1 s and leaves
  the pool after 3 consecutive failures, so a slow answer, a restart or a planned writer
  handoff is not an outage. A backend that is out is checked every second and returns on the
  first success, with a backoff (1 s, 2 s, 4 s, ... never longer than the interval) instead of
  every second. With every backend out the host still answers the platform 503 when the
  backends were taken out by an answer ("not ready", a refused connection): an instance that
  reports not ready may have lost its writer role, so the edge never falls back to one. When
  every backend is out only because every failed check of its streak timed out (a busy app: a
  module install, a CPU burst; one "not ready" answer in the streak keeps it out, and a connect
  that never completes counts as `connect`, not `timeout`), the edge fails open and sends the request to one of them, which answers slowly by
  itself instead of the platform page. A host the panel gave no backend still answers
  `DEPLOYMENT_NOT_READY`. A backend that joins a table starts in the pool.
  Checks do not wait for each other, and a deployment's new table keeps the state of the
  backends that stay. Each failure up to the one that removes a backend, and its return, is
  logged with the host, the backend and a reason (`connect`, `timeout`, `status` with the
  code), never the response. Sleeping or starting previews keep their wake behaviour: the edge
  host's backend is the panel (the same per-ingress panel backend as the wake router), behind
  the gate, without the toolbar.
- **Edge table** (`ApplyRoutes.edge`): per hostname org, environment, service, protected,
  toolbar, forward_user, backends, health path and the toolbar's metadata (environment,
  branch, commit, PR link, latest deployment status, panel links); the gate's public keys, the
  revoked share link ids that have not expired, the panel URL. It is part of the route hash,
  so a change produces a new route version; it is not secret and lives only in the agent's
  memory (a restarted agent gets it again with the routes pushed on Hello). The edge only
  ever dials backends listed in it.
- **Tokens** (`internal/gatetoken`): `v1.<base64url(JSON claims)>.<base64url(Ed25519 sig)>`,
  the signature over `"berth-gate-v1\0" + claims segment`. Claims `{typ: gate|share, kid, host
  (gate), org, env, sub, email (gate), iat, exp, jti, nonce (gate)}`; `kid` is the first 8 bytes
  of the public key's SHA-256. Gate tokens live 12 h and are bound to one hostname, org and
  environment; share tokens to one environment (any of its hostnames) and org, at most 7 days,
  `jti` = the share link id. Tokens are checked against every key the edge has (current and
  previous), with 60 s of clock skew on `iat`. The panel signs with the current key in
  `<data dir>/gate/signing.key`; `--rotate-gate-key` makes a new one current and keeps the old
  public key until the next rotation.
- **Cookies.** All HttpOnly, SameSite=Lax, `Path=/`, no `Domain`. Over https
  (`X-Forwarded-Proto` from the local Traefik) every name has the `__Host-` prefix (`Secure`,
  so no other hostname can set, overwrite or read it) and **only the prefixed names are read**:
  a plain `berth_gate` a sibling hostname set with `Domain=<parent>` is ignored. Over plain http
  (only local development without Traefik's TLS) the plain names are used, without that
  guarantee.
  - `berth_gate`: the gate token, Max-Age = its remaining lifetime.
  - `berth_bind`: a random browser secret (32 bytes, 30 days, kept across logins). The gate
    token's nonce carries its hash, and the edge accepts a gate cookie only with the bind
    cookie it was issued for, on every request. A token that leaks on its own (the callback
    URL, a log line) opens nothing.
  - `berth_gate_state_<id>`: one per login flow (10 min), so two tabs that both need a login do
    not overwrite each other's state; at most 4 per browser, the oldest dropped first.
  - `berth_share`: a share token from a share link opened in a browser (Max-Age = its lifetime);
    the edge then redirects to the URL without `_berth_share` (no token in history or
    `Referer`), removing only that pair from the query (the rest stays byte for byte, `&` and
    `;` both separate). Share cookies are not bound: the share token is itself the bearer
    secret, and whoever can read the cookie could read the link. A member's gate cookie wins
    over a share link opened in the same browser (the parameter is stripped, the login kept).
    Share tokens that older edges put into `berth_gate` are still accepted there.
  - `berth_gate_retry` (2 min): a refused callback restarts the login once; a second refusal
    lands on `/_berth/signin-failed?rd=` instead of looping.
  Gate tokens issued before the binding (a nonce without the bind hash) are refused after an
  upgrade, so members sign in once more.
  The app never sees Berth's cookies, `_berth_share` or client-sent `X-Berth-*` headers (also
  spelled with `_`, which CGI/WSGI/Rack servers map to the same `HTTP_X_BERTH_*`); it gets
  Traefik's `X-Forwarded-For/Proto/Host`, the original `Host`, and `X-Berth-User` (email) only
  when the project sets `protection.forward_user`. Responses on protected hostnames are made
  private for shared caches: `public` and `s-maxage` are dropped, `private` is added unless the
  response is `no-store`, and `Vary: Cookie` is added; toolbar hostnames add `Vary: Accept` to
  HTML responses (injection depends on it).
- **Trust model.** Traefik is the only peer of the edge (loopback listener, enforced at start),
  so its `X-Forwarded-*` are trusted. The panel decides who may enter (membership of the
  hostname's org, read through the org-scoped store after the platform-wide hostname lookup);
  the edge only verifies signatures and scope, so a compromised tenant app cannot mint access
  to another host, and a token for one host or environment never opens another. The nonce
  stops login CSRF (planting someone else's token): the callback needs the token's nonce to
  name a state cookie and a bind cookie that only the edge sets on that hostname, and every
  later request needs the bind cookie again. `rd` is always a same-origin path, and an invalid
  or revoked `_berth_share` is removed before it (it never reaches the panel's logs). Paths
  under `/_berth/` are Berth's on these hostnames. Signing out is `POST /_berth/logout` from
  the same origin (`Sec-Fetch-Site: same-origin`, or a matching `Origin`); `GET` only shows a
  confirmation, so a cross-site link or image cannot sign anyone out.
- **Revocation limits.** A gate token is not revoked server side: a member removed from the
  org, or a project that turned protection off and on again, keeps access to hostnames already
  opened until the cookie expires (at most 12 h); logging out of the panel does not end it
  (`POST /_berth/logout` does, per hostname, and drops the bind cookie). Share links are revoked through the deny list, which
  reaches the edges with the next route push (immediately on `DELETE`, and with every later
  route change); rotating the gate key twice invalidates every token.
- **Toolbar.** `toolbar.js` (IIFE, no dependencies, under 25 KB with its CSS) mounts one
  `<berth-toolbar>` element with a Shadow DOM, styled only by `/_berth/toolbar.css` inside the
  shadow root, so the app's CSS cannot reach it and its CSS cannot leak. It reads
  `/_berth/toolbar.json` (same origin) and makes no other request except the sign-out `POST`.
  On an unprotected hostname `toolbar.json` is public, so it is reduced to
  `{env: {kind}, status, protected: false, reduced: true}`: no commit message, branch, pull
  request (it names the repository), panel links or ids. Injection happens only for `GET`
  navigations (`Accept: text/html`) answered `200 text/html`, not for downloads
  (`Content-Disposition: attachment`) or encodings other than identity and gzip (the edge asks
  the backend for `identity`; gzip is decoded on the fly when a backend ignores that).
  **Injection streams**: bytes go out as the backend sends them (streaming SSR keeps its early
  flushes), except what follows the last `</body>` seen so far, held until the next one or the
  end (at most 64 KiB, `InjectHold`); at the end the script goes in before the last `</body>`.
  A page without one, or whose tail after it outgrew the hold, is sent unchanged (nothing is
  appended). The response becomes chunked (`Content-Length` removed) and a strong `ETag` weak.
  At most 256 pages are injected at once per edge (`MaxInjecting`); past that pages go out
  without the toolbar, so injection memory stays under about 256 × 96 KiB whatever tenants
  send. Production gets it only when
  `toolbar.production` is on. **CSP:** the script is same-origin, so `script-src 'self'` allows
  it; an app whose policy does not include `'self'` (nonces or hashes only, or
  `require-trusted-types-for` without a policy) blocks the toolbar, and the page works as
  before.
- **Edge availability.** The edge binds its port before Traefik is pointed at it. An ingress
  agent reports `Hello.edge` / `Heartbeat.edge` (`EdgeStatus{running, port, error}`), stored as
  `core.Node.EdgeProxy` and `EdgePort` (migration 0014). The refresher renders each ingress
  node's document for its own edge (`routing.Options.NoEdge`): on nodes whose edge is not
  running (`--edge off`, port busy, stopped, or an agent older than the edge, which reports
  nothing) protected hostnames route to `berth-edge-unavailable`, a service without servers
  (Traefik answers 503), toolbar-only hostnames get direct routes without the toolbar, and no
  edge table goes along. Other tenants' routes always apply. If a document still names
  `${BERTH_EDGE_URL}` on such a node (the panel has not seen the change yet), the agent writes
  it with `http://127.0.0.1:1` (fail closed, 502) instead of refusing the document. A heartbeat
  that changes the edge state re-pushes that node's routes. The node shows a warning while its
  edge is down. The edge port is never a database external port on that node (the agent
  refuses it; the panel can reserve `EdgePort`).
  - **Upgrade order**: upgrade the panel first, then the agents. Until an ingress agent
    reconnects with a version that reports its edge, the panel treats it as edge-less, so
    protected previews answer 503 there (never open) and toolbars are off; they come back on
    that node's Hello.
  - **`--tenant-https-port`** (panel): the port of Traefik's websecure entrypoint in tenant
    URLs the gate builds (login callback, share links); 0 means 443. Development uses 18443.
- **Proven by**: `internal/gatetoken` (signature, domain separation, expiry, rotation),
  `internal/agent/edge` (redirect vs 401, callback state and binding, concurrent logins,
  plain cookies ignored over https, cookies, share and revoked share, member cookie kept with a
  share link, header and cookie stripping incl. `X_Berth_*`, cache headers, query kept byte for
  byte, logout POST and origin check, reduced toolbar.json, websockets, streaming, streamed
  injection with gzip upstream, first byte before the backend finishes, bounded memory for
  concurrent large pages and the injection budget, attachment / non-HTML untouched, weighted
  balancing, a dead backend, concurrent health checks), `internal/agent` (edge port busy or
  off: reported, fail closed, routes still applied, port refused for databases),
  `internal/agent/traefik` (edge URL replaced by the closed URL without an edge),
  `internal/panel/gate` (authorize: no session, non-member, cross-org host, unprotected
  environment, open-redirect attempts, malformed input; key ring rotation; and an end-to-end
  test with the real refresher, gate and edge on loopback), `internal/panel/routing`
  (`testdata/edge*.golden`, no-edge documents, per-node variants),
  `internal/panel/api/protection_test.go` (push failures surface as `routes_warning`), and the toolbar's
  Playwright suite (`web/playwright.toolbar.config.ts`, a page served by the real edge).

## 15a. Database versions, custom images and persistence

`databases.Normalize` resolves `source.database_version` in the version catalog (`catalog.go`)
and sets the pinned image, the data mount (PostgreSQL 18 mounts `/var/lib/postgresql`, since its
image keeps PGDATA in `18/docker` below it; earlier versions mount PGDATA itself) and the member
command (Valkey runs the Redis member script with the `valkey` user and `valkey-server`).
`databases.CheckChange` refuses another version on PATCH: Berth never upgrades a data directory
in place. `TestDockerCatalogVersions` (`docker` tag, `BERTH_TEST_DB_CATALOG=1`) boots every
catalog image with its member script as a primary and, for PostgreSQL, Redis and Valkey, a
replica that copies it. A custom image (`database_custom_image`) keeps everything of its base
version and only replaces the image; it pulls through the agent's Docker client with the org's
registry credential like an image service (`deploy.loadRemoteRegistry`). A PostgreSQL database
created with the catalog records its PGDATA (`Source.DatabaseDataDir`, set by
`databases.Manager.Create`, kept by PATCH) and its members always get it; an older one keeps a
PGDATA variable under the data mount, the layout it was initialized with
(`databases.MemberDataEnv`).

Postgres member roles live in the container environment (`BERTH_ROLE`, `BERTH_RESEED`), which a
Docker restart of the same container keeps. Every member container therefore also gets a fresh
`BERTH_START_TOKEN`, which the member script records in PGDATA: a data directory that is a
primary (PG_VERSION without standby.signal) is demoted or wiped only when the token is new (a
start the panel asked for), and `BERTH_RESEED` is one-shot the same way. A restart of a member
promoted in place exits with "refusing to start as a replica" and changes nothing; the switchover
also recreates the promoted member right away, while the proxies still hold queries, so its
container says `BERTH_ROLE=primary` (`cluster.restartPromoted`; a failed start is retried once,
then the event says the recorded primary starts with the next deployment). `recoverPrimary`
recreates a member the same way when it finishes an interrupted promotion. MySQL and Redis
switchovers do not recreate the promoted member (MySQL takes about 20 s to start under gVisor,
and neither proxy can hold the writes meanwhile): the agent marks it instead (control op
`mark_promoted`: its container's start token written to `core.MySQLPromotedFile` on the data
volume, or `core.RedisPromotedFile`), and the member script starts a restart of that same
container as the primary, writable for MySQL (`--read-only=OFF --super-read-only=OFF`; a new
container has another token and drops the file). `fence` (MySQL), `follow` and `clone` remove
the mark first, so a demoted member that carried one from an earlier promotion cannot restart
writable beside the new primary. An agent without `mark_promoted` still gets the recreate, and so does
a project Valkey whose stored start command predates the mark (`databases.StartsPromotedInPlace`: its
script does not read `core.RedisPromotedFile`; a Valkey created or resized by this version does, so a
restart of the promoted member starts it as the primary instead of following the old one). On Redis a
failed `follow` of the old primary (retried once) stops the switchover step, since it may still carry a
mark from an earlier in-place promotion. After an interrupted MySQL promotion `recoverPrimary` also
resumes every member on every proxy (the target was paused). MySQL, Redis, Valkey (also the project Valkey) and MongoDB
member scripts apply `BERTH_RESEED` once per token too (`databases.ReseedGuard`; MySQL records
the token only after the image initialized its directory). A Redis replica promoted by the
orchestrator's automatic failover (`promoteRedis`, outside a deployment) still keeps its replica
container until the next deployment: a Docker restart in that window no longer wipes it but
starts it as a replica of the recorded former primary.
`TestDockerPromotedPostgresPrimarySurvivesARestart` and `TestDockerReseedIsOneShot` (MySQL,
Redis, Valkey) kill and restart such members.

Persistence: every member's data directory is a named local volume
`berth-<org>-<service>-<env>-data` (member N > 0: `-data-mN`). Restarts, redeploys (the stateful
recreate and the cluster's rolling replacement reuse the volume), agent and panel upgrades keep it.
Volumes are node-local (§3): the service stays pinned to the volume's node, drains leave it, and
only an admin node migration or the node-offline flow copies it to another node; a lost node loses
its volumes, so durability beyond one node comes from replicas on other nodes and explicitly scheduled
logical backups to the org's backup target. Panel disaster-recovery archives exclude service
volumes (§8). `Volume.size_gb` is a threshold compared with Docker's measured usage
(`VolumeUsage`, answered from a one-minute cache); it is never enforced. Volume snapshots and
alert notifications on the threshold are not implemented.

Automatic backups default to off for new databases, including template databases. The optional
panel flag `--backup-hour` supplies a daily default only when the organization has backup storage.
An explicit create request takes precedence. The API checks for storage in the same transaction
as enabling a schedule. A missing target never blocks disabling a schedule. The canvas shows
database health separately from the saved plan and storage availability. Existing schedules are
preserved across upgrades and target removal. Without a target, a saved plan cannot run.

## 16. libSQL databases

The fifth database kind (`internal/panel/databases/libsql.go`): Turso's open-source server
`sqld` on `ghcr.io/tursodatabase/libsql-server:v0.24.33`, port 8080 (Hrana over HTTP and
WebSocket), data in `/var/lib/sqld`, HTTP health check `GET /health` (no token needed).

- **Auth.** sqld has no users; it verifies EdDSA JWTs against the public key in
  `SQLD_AUTH_JWT_KEY` (raw Ed25519, base64url). Each environment gets its own key pair. The
  server and every linked service see the public key and a full-access token
  (`LIBSQL_AUTH_TOKEN`) only. The private key (the 32-byte seed) is sealed with the org DEK by
  `secrets.Box.SealOrgSecret` (purpose `database-key`, id `<service>/<environment>`, so a row
  copied to another database does not open) in `database_signing_keys` (migration 0012,
  org-scoped store, cascades with the service and the environment). It never becomes a
  variable, an env value or an API field. `databases.CredentialKeys("libsql")` is the token
  only, so the connection reveal (§5) returns the token (as `password`) and credential-free
  `http://` URLs, never the public key variable or the signing key.
- **Fail closed.** Without `SQLD_AUTH_JWT_KEY` sqld would accept every client, so
  `PrepareDeploy` restores a deleted public key (and `SQLD_NODE=standalone`, which keeps the
  unauthenticated gRPC replication port 5001 closed) from the stored key, and refuses the
  deployment when there is none. An edited, invalid key makes sqld refuse to start.
- **Backups.** The image has no dump tool, so the agent fetches `GET /dump` (a consistent SQL
  dump in one transaction) itself, from the container's backend port binding: the binding with
  a specific host IP (loopback or mesh) on port 8080, read from the inspected, Berth-managed
  container, never from the panel; external-access bindings (unspecified host IP) are skipped,
  so the dump never leaves the host. The panel mints a read-only token for each backup
  (`a: ro`, 7 h expiry) from the sealed key, so backups keep working when a user replaces
  `LIBSQL_AUTH_TOKEN` and the full token never travels for a backup. The response is
  streamed through gzip to S3 like the other kinds; a dump that does not end with `COMMIT;` is
  a failed backup. Restore is a Hrana `sequence` request (API.md).
- **Proven by**: `internal/panel/databases/libsql_test.go` (token verifies with the public key
  and not with another; no variable carries the private key in any encoding; per-environment
  keys; repair; fail closed; backup token claims), `internal/panel/store/sqlite` CRUD and
  cross-tenant cases for the key table, `internal/panel/api/libsql_test.go` (create, patch,
  connection view, external URL, backup command, no token in any response or in the database
  file, other org 404), `internal/agent/backup/libsql_test.go` (binding choice, truncated dump,
  refused token, no redirects) and two `//go:build docker` tests on the real image:
  `internal/agent/backup` (dump to MinIO, wrong token refused, no object left) and
  `internal/panel/backups/e2e_libsql_docker_test.go` (created by the manager, deployed by the
  real orchestrator onto a real agent, missing/foreign/expired/read-only tokens refused,
  Hrana write and read with the generated token, no private key in the container env, backup
  through the panel, restore into a second server).

## 16a. DuckDB embedded databases

Project-storage bindings participate in runtime variable resolution through
`objectstorage.RuntimeSecrets` before DuckDB checks its object-store configuration. The existing
`PrepareRun` path supplies scoped binding credentials, their binding ID and permission. A matching
writable HTTPS bucket binding can supply the DuckDB credential pair. Explicit external credentials
retain their behavior. `ResolveBuild` stays on the secret box and receives no runtime bindings.
Before agent dispatch, `PrepareRun` verifies the binding ID again and refreshes derived DuckDB
credentials after key rotation. Removal or replacement fails that dispatch. The original deployment
environment determines the DuckDB prefix even when preview capabilities share a bucket scope.

`internal/panel/duckdb`. DuckDB is a library, not a server: one process opens the files and
it allows a single writer. So it is not a fifth database container. It is an attachment on
the service that opens it (`core.Service.DuckDB`, migration 0035).

- **Writer protocols** (`core.DuckDB.Writer`). DuckDB allows one writer; the protocol says how a
  deploy keeps it that way. Berth knows protocols, not applications: an image opts in by listing
  them in its `dev.berth.duckdb.writer` label (comma-separated).
  - `""` (default): `duckdb.Normalize` (called from the API's service validation, and so also
    from compose and template imports) adds or reuses a volume at the mount path and forces
    `stateful`, one replica, `recreate`, and no `volume_overlap`. The old container stops before
    the new one opens the database.
  - `handoff-v1`: close-before-open on the volume. One replica, `volume_overlap`, bluegreen or
    rolling, an HTTP port, a health path and `stop_grace_seconds >= 60` (`duckdb.MinStopGrace`).
    The new instance reports healthy once it holds the database; the old one closes it first.
  - `lease-v1`: a writer lease in the application decides who writes, and DuckDB lives in
    object storage. R2 storage, no volumes, replicas >= 1, the same overlap rules. It sets
    `instance_addressing`, because non-holders forward to the holder on any node.
- **Verified by the agent.** A deployment of a service with a writer sends
  `RunContainer.required_writer`; the agent reads the image's label before creating the
  container (Berth-built and pulled images alike), checks it again on the image it creates
  from while holding the image lock (a pull in between may move a tag), refuses an image that
  does not list it, and echoes `RunContainerResult.verified_writer`. Agents advertise the check
  in `Hello.duckdb_writer_check`; the registry never sends `required_writer` to one that does
  not (`agentsrv.ErrWriterCheckUnsupported`), and a result without the echo still removes the
  instance and fails the deployment. The protocol is recorded on the deployment
  (`deployments.writer`, migration 0066) once the instance's container is recorded.
- **Legacy digests.** `duckdb/legacy.go` freezes the Evumi 0.2.10–0.2.23 digests the panel
  reviewed before images carried the label. With the analytics entrypoint they count as
  implementing their protocol (no `required_writer` is sent), and 0.2.22/0.2.23 also get their
  address in `EVUMI_HANDOFF_HOST`, the name those releases read. Migration 0066 records the
  writer on existing deployments of those digests and keeps `instance_addressing` exactly for
  the services `main` addressed by digest, so existing installations deploy as before. The
  list is never extended; delete the file once no service runs one of them.
- **Protocol changes.** An overlapping deployment runs next to the old writer only if every
  running predecessor's deployment recorded the same protocol; otherwise (another protocol,
  none, or a deployment from before migration 0066) it is forced to `recreate` and logs why.
  The same image is not enough: an image that declares a protocol may run without it (Evumi
  enables handoff with its own variable), so attaching a writer stops the old container once. So
  switching protocols, in either direction, never runs two protocols against one database. The
  protocol is not locked after deployment; `duckdb.LeaseUpgrade` additionally lets a deployed
  `""`/`handoff-v1` service move to `lease-v1` on R2 when the PATCH says `confirm_migrated`
  (the application already moved the data into the bucket), dropping its volumes.
- **Deploy-time checks.** `duckdb.ValidateWriter` re-runs the rules against the service as it
  deploys and needs `DUCKDB_STORAGE=s3` in the environment for `lease-v1`,
  so a preview without bucket credentials does not start a lease writer on a local disk.
- **Instance addressing** (`core.Service.InstanceAddressing`, any non-database service). Every
  instance gets the alias `<slug>--i<id>` (`duckdb.InstanceAlias`), reachable from every node of
  the environment (§11, "Instance aliases"), and `BERTH_INSTANCE_HOST` (`duckdb.InstanceHostKey`)
  holds it (legacy digests: also `EVUMI_HANDOFF_HOST`). A user value of that name is replaced.
- **Variables.** The deploy run merges `duckdb.Env` over the resolved variables:
  `DUCKDB_WRITER` (the protocol, when there is one: the application runs it or refuses to
  start), `DUCKDB_DATA_DIR`, `DUCKDB_STORAGE`, and for R2 `DUCKDB_S3_BUCKET`, `DUCKDB_S3_ENDPOINT`,
  `DUCKDB_S3_REGION`, `DUCKDB_S3_USE_SSL` and `DUCKDB_S3_PREFIX`. Applications read these names
  (or map them). The credentials stay ordinary encrypted service variables (§5); they are
  never platform values, never in the service row, and never in an API field.
- **Storage target per environment.** With R2 the database lives in the bucket through the
  `duckdb_object_storage` extension (SlateDB). Two writers on one prefix would corrupt it, so
  production writes `<prefix>/production` and each preview `<prefix>/preview-<env id>`. These
  sibling namespaces never contain each other, so garbage collection never overlaps. A preview
  does not inherit the credentials (rule 7). Without them it falls back to a local database in
  its own volume and the deployment log says so. Production without them fails before any
  container starts.
- **Fixed after the first deploy.** Changing the backing volume name, mount path, storage, bucket, endpoint or
  prefix (or removing `duckdb`) after any deployment would open an empty database, so the API
  refuses it (except the confirmed lease move above). A new service is the way to move the data.
- **No Berth backups.** A consistent copy needs the owning process (a file copy of a live
  database plus WAL can tear, and pausing the container was rejected as downtime). So local
  mode keeps no backups, and durability comes from R2 storage. The UI says so.
- **Not covered.** Cron jobs cannot target the service (stateful services with volumes are
  refused). Workers cannot use DuckDB. R2 prefixes of closed previews are not deleted.
- **Template.** `catalog/evumi.yaml` runs Evumi's `app` (control SQLite, public) and
  `analytics` (the DuckDB owner, internal, on the `-object-storage` image that ships the
  extensions) with a linked Redis. Analytics declares `duckdb.writer: handoff-v1`; its pinned
  0.2.12 digest predates the label and is trusted through `duckdb/legacy.go`
  (`TestTemplateAnalyticsIsLegacyTrusted`), so a bump needs an image that carries the label. The catalog's `database.replicas: 2` selects one primary plus one
  replica and the managed Redis rolling/`FAILOVER TO` flow (§16b). Catalog `rollouts` supplies
  per-Compose-service `strategy`, `volume_overlap` and optional `health_path` before import
  validation; ordinary Compose imports keep their conservative defaults. Evumi's own protocol
  settings (`EVUMI_HANDOFF*`, `INTERNAL_API_SECRET`) are ordinary project-production variables
  the template creates; Berth does not read them. Template changes affect new installs only.
  CSV/ZIP/CE imports need a volume shared by both services; Berth volumes are per service, so
  imports are unavailable. Moving an existing installation between protocols is a service
  PATCH like any other.
- **Proven by**: `internal/panel/duckdb/duckdb_test.go` (protocol rules, lease upgrade),
  `internal/panel/deploy/duckdb_test.go` (production without credentials fails, the
  environment's prefix and platform values win, writer verified and recorded, an unverifying
  agent fails the deployment, a predecessor under another protocol is stopped first),
  `internal/agent/dispatch_test.go` (`TestRunRequiredWriter`), `internal/agent/docker`
  (`TestVerifyImageWriter`, `TestCreateInstanceRequiredWriter`), `internal/panel/agentsrv`
  (`TestRequiredWriterSendRequiresCapableAgent`), `internal/panel/duckdb/legacy_test.go`,
 `internal/panel/api/duckdb_test.go` (defaults, validation, lock
  after a deployment, cross-tenant), `internal/panel/store/sqlite` (CRUD, migration 0066),
  `internal/panel/templates` (`TestEvumiDuckDB`).

## 16b. Replicated databases (zero-downtime deploys)

Postgres, MySQL, Redis and MongoDB (`databases.Clustered`) run as **members**: one primary and up
to four replicas (`service.replicas` = members, 1-5; MongoDB accepts 1 or 3-5 voting members, Redis 1, 3 or 5; strategy forced to `rolling`).
Redis members of a cluster sized three or more (by `service.replicas`, so a member promoted during
a resize has it too) run with `min-replicas-to-write` set to half the members, rounded down (1 of
3, 2 of 5; `databases.WriteQuorum`), and `min-replicas-max-lag 5` (`databases.QuorumEnv`,
panel-owned `BERTH_MIN_REPLICAS`): a primary that does not reach a majority of the members
refuses writes instead of acting as a second primary next to a promoted replica, and a minority
of replicas can still be lost. An even count adds no such quorum, which is why Redis takes odd counts only;
only a new or changed member count is checked, so an existing two-member cluster keeps deploying, upgrading and saving other settings.
A Redis created since v0.5.29 has `REDIS_MAXMEMORY=auto`, which the member script turns into a `maxmemory` of
(memory limit - 76 MB) / 2 under gVisor (`uname -r`) and (memory limit - 40 MB) * 2/3 otherwise: an append-only-file
rewrite and a backup fork, and under gVisor the pages written meanwhile are copied in 2 MB pieces, so the data is
soon held twice. An older one has no variable and no
limit, because its data may already be larger. Packages:
`internal/panel/databases/cluster.go` (member and proxy scripts, names),
`internal/panel/deploy/cluster*.go` (the flow and one engine per kind),
`internal/agent/dbcontrol` (the control operations), store table `db_members`.

- **Members** are stable slots `(service, environment, ordinal)` with a node and a role
  (`primary`, `replica`, `syncing`: copying the primary, serves nothing yet). Containers come
  and go; the member, its volume (`MemberVolume`: member 0 keeps the single-copy name, member
  *k* adds `-mk`) and its node stay. Exactly one member is the primary (`SetDBPrimary` in one
  transaction). Members prefer distinct nodes. `Instance.Member` names the member an instance
  runs; proxies have `ProxyMember` (-1).
- **Entry point**: clients dial the database slug, which resolves to a proxy instance on every
  member's node (and on the external-port node): PgBouncer (transaction pooling; `PAUSE` holds
  queries during a switchover), ProxySQL (its writer hostgroup follows `read_only`; queries
  wait while it is empty), and for Redis the agent forwarder on every node (§11 "Agent
  forwarder": it follows the member answering `ROLE` with `master`; HAProxy proxies only while
  a legacy consumer or a node without `db_forwarder` needs them; the external TLS port is served
  by the external-port node's dataplane, §14). MongoDB has no proxy: the slug is a seed and drivers follow the replica set; the link and revealed internal URLs name it (`replicaSet=rs0`, and, for a MongoDB created with an application database, that database: `/app?authSource=admin`, `MONGO_INITDB_DATABASE` on the database service is the marker and `<PREFIX>_NAME` its value; a MongoDB without the variable keeps the URL without a database name, which drivers read as `test`; the user stays `root`; not for a legacy standalone container that no deployment has migrated yet, which rejects the option: `databases.RunsAsReplicaSet`), so mongosh and other clients that treat a single seed as a direct connection follow the primary too (a shared preview gateway keeps `directConnection=true`). Members are
  reached as `<slug>--m<k>` (`MemberAlias`; `--` never appears in a slug) through the east-west
  proxy. Proxies list every ordinal below `MaxOrdinal` up front, so adding or removing a member
  never restarts a proxy. To keep ProxySQL's monitor from probing slots that do not exist, the
  panel passes the active member ordinals in `BERTH_MYSQL_MEMBERS` at startup: active slots
  start `ONLINE` and unused slots start `OFFLINE_HARD` (skipped by ProxySQL's monitor, which
  selects servers with `status != 3`). When members are added or removed on a running cluster,
  the orchestrator transitions slots deterministically over the admin interface with
  `proxy_resume` (`ONLINE`) and `proxy_offline` (`OFFLINE_HARD`), keeping unused slots quiet
  without restarting the proxy or running an in-container watcher loop.
  ProxySQL runs with `log_unhealthy_connections=false` (the runtime health probe reads the
  greeting and leaves without logging in, which it otherwise logs as a warning each time) and
  `hostgroup_manager_verbose=0` (every `LOAD MYSQL SERVERS TO RUNTIME`, including the read-route
  refresh every few minutes, otherwise dumps about 125 lines of server tables).
  PgBouncer (1.26.1) sets `track_extra_parameters = IntervalStyle` and, only for a database on
  PostgreSQL 18 or later, `IntervalStyle, search_path` (the panel passes the major version to the
  proxy as `BERTH_PG_MAJOR`; an unknown version counts as 0). `IntervalStyle` is tracked by default
  from 1.26 and named so an older image keeps tracking it. `search_path` depends on the PostgreSQL
  version: from 18 the server reports it, so PgBouncer tracks it fully and a client's
  `options=-c search_path=x`, a startup `search_path` and `SET search_path` all hold in transaction
  and session pooling. On 15 to 17 the server does not report it, yet PgBouncer 1.26.1 tracks
  `search_path` from a hard-coded list whatever `track_extra_parameters` says: a client's startup
  `search_path` reached only a brand-new server connection, and a reused one (reset with
  `DISCARD ALL`) kept the default because PgBouncer still believed it held the value (1 of 50
  sequential clients, every new backend of 50 parallel ones, on 17.11; Wiki.js failed
  intermittently), which is worse than ignoring it consistently. So on 15 to 17 `search_path`
  is also in `ignore_startup_parameters`: `options=-c search_path=x` and a startup
  `search_path` are ignored on every connection (measured on a PgBouncer 1.26.1 with this
  configuration: 0 of 50 in every run shape). Use `ALTER ROLE ... SET search_path` (it applies
  to every connection of the role and survives `DISCARD ALL`) or, in session pooling,
  `SET search_path` (it lasts for the client's session and does not reach the next client). In
  transaction pooling do not rely on `SET` of any session setting: on 15 to 17 it can reach
  other clients. It ignores the startup parameters
  `extra_float_digits`, `options`, `statement_timeout`, `idle_in_transaction_session_timeout` and
  `lock_timeout` so clients that send them can connect; it does not apply them, and any other
  parameter inside `options` (for example `-c statement_timeout=5000`) is ignored too, never
  rejected: set those with `SET` after connecting or on the role. Berth has no direct, unpooled endpoint
  of a managed PostgreSQL for services (members are reached as `<slug>--m<k>`, which only the
  control plane and the proxies use, and which names a fixed member rather than the primary),
  so a startup parameter other than `search_path` has no supported way through; PgBouncer
  versions before 1.20 cannot parse `options` at all. Its start-up health check is a TCP connect (it knows no login user
  for an engine probe).
- **Scripts**: member and proxy commands are constant scripts; member, role and primary arrive as
  `BERTH_*` variables, credentials as the database's own variables, so no user input or secret
  is in a command line. Control operations (`DatabaseControl`: status, fence, promote, follow,
  clone, handover, rs_sync, proxy_pause/resume/primary) run fixed clients in the container
  with secrets in env or stdin; targets are validated member aliases of the same database.
- **Deploy** (`clusterDeploy`): load members → stop instances that belong to no member → a
  database that ran as a single copy becomes member 0 on its volume (one restart during migration) → remove members beyond `replicas` (highest ordinals,
  never the primary; their volumes stay on their nodes) → replace every replica with the new
  version, one at a time, each waiting until it streams from the primary again (a replica that
  does not catch up is copied from the primary again) → add members (lowest free ordinal, a
  free node, a full copy of the primary before it counts) → reuse existing proxies (including
  proxies on nodes whose members were removed) → switch the primary over to an up-to-date replica
  of the new version (one in the service's first deployment region when it has a ready one: "Deployment regions", "Preferred primary region") → recreate the old primary as a replica
  (and, if the primary is not in the preferred region but a ready replica is, switch back once more). Every instance started is marked
  serving at once, so a failure or cancel keeps what was replaced and the next deployment
  continues from there; from the switchover on, cancel does not interrupt.
- **Switchover** per engine:
  - Postgres: PgBouncer pauses on every proxy (running transactions finish, new ones wait), the
    old primary rejects new TCP clients (the local socket stays open for the agent's own
    execs), terminates existing clients, checkpoints
    and stops cleanly (which ships all its WAL; the fence reloads the configuration in one
    statement and waits for it in the next, because a backend applies a reload only between
    statements, and it terminates the other sessions one by one), the target is promoted
    once it replayed up to the old primary's last position (30 s, else the old primary is
    started again and nothing changes), the proxies are pointed at it and resume.
  - MySQL: ProxySQL takes the old primary offline (soft), it is fenced (`super_read_only`
    persisted) and reports its GTID set, the target applies that set and is promoted (`read_only`
    off, which is what ProxySQL's monitor checks) and marked as promoted in place instead of
    restarted, so writes held by the proxies (the target stays paused on them until the other
    replicas follow it) wait for milliseconds, not for a restart; the old primary is replaced
    as a replica afterwards. Existing data directories start read-only even when persisted flags
    say otherwise; only an explicit control operation opens the confirmed primary for writes.
    A deployment does that for a primary it starts. After any other start of its container (the
    engine's restart policy, a Docker restart) `reopenMySQL` does: under the deployment slot it
    asks the recorded primary and its reachable peers, opens the primary when none of them is
    writable and it does not replicate, and otherwise leaves it read-only and logs why. The read
    route and proxy member passes skip the database meanwhile, because what they run on ProxySQL
    waits for a writable primary.
  - Redis: `FAILOVER TO` on the old primary (writes pause, the target catches up and takes
    over; Redis rolls it back itself after 15 s), then the other replicas follow it. The pause
    lasts until the target's next replication ACK (up to about 1 s). HAProxy cannot hold or
    move a TCP session, so what clients see is bounded, not hidden: a write still paused on the
    old primary when it turns into a replica is answered `-READONLY` (Redis re-runs postponed
    commands after the switch and rejects writes on a replica; the command was not executed),
    and so is every further write on that connection until the forwarder (or a legacy HAProxy)
    sees the old primary demoted and closes its sessions (`on-marked-down shutdown-sessions`;
    the forwarder within about one 250 ms probe interval, measured median 97 ms). The check's
    `expect min-recv 40 string role:master` decides on the first 40 bytes of the `INFO
    replication` reply (the role line ends by byte 33), so a replica fails at once instead of
    at `timeout check` (3 s, which only bounds a stalled member: a proxy on another node reaches
    the primary over the mesh, where a healthy check already takes ~0.5 s); it runs every 200 ms
    (`fall 2`, `rise 1`): the old primary leaves and
    the new one joins within about 0.5 s, during which a new connection can reach either member
    (or, briefly, none). The Redis HAProxy has no client or server timeout and TCP keepalive
    on both sides (30 s/10 s/3), so an idle `SUBSCRIBE` is never cut; the template change
    replaces each existing proxy once at the next deployment. HAProxy's resolver does not apply
    the search list, and Docker's embedded resolver does not forward a single-label name, so on a
    node whose agent forwarder serves names (resolv.conf searches `agent.berth.internal`) each
    member also gets a server under that domain, which the agent answers with the member's
    virtual IP; without it a proxy there could not reach a primary on another node. Proxies are reused across deployments, so the configuration's first
    line carries a hash of the proxy script (`databases.ProxyConfigVersion`, read with control
    op `proxy_config`; HAProxy, PgBouncer and ProxySQL each report one). Before the switchover, an
    outdated proxy is replaced, and an outdated one kept on a node whose members were removed is
    stopped; the old proxies drain together once the new ones run, closing their client
    sessions once. The proxy owning the published external port cannot overlap its
    replacement, so external connections are refused until the new one is healthy. A proxy
    whose version cannot be read is kept with a warning event (the next deployment checks
    again).
  - MongoDB: `replSetStepUp` on the target; drivers retry writes across the election.
- **PostgreSQL session pooling**: `source.database_pool_mode` accepts `transaction` (also the
  default for existing services with no field) and `session`. Session mode retains the server
  connection until its client disconnects, supporting session advisory locks and LISTEN/NOTIFY.
  The mode is included in the proxy configuration version, so a mode change replaces proxies
  on deployment. Upgrading to the session-pooling release also changes the proxy script hash:
  the first subsequent deployment replaces existing PostgreSQL proxies, even those using
  transaction pooling. Existing clients disconnect once and must reconnect; a published external
  port is unavailable until its replacement proxy is healthy. Upgrade the panel and agents
  before deploying, and schedule that first deployment for an acceptable reconnect window.
  The panel overrides the proxy's `BERTH_PG_POOL_MODE` from the service setting.
  For a session-pool restart or primary switch, the agent starts global `PAUSE`, confirms the
  hold with `SHOW STATE`, disconnects existing non-admin clients with `KILL_CLIENT`, and waits
  for backend servers to drain. The global hold also covers newly registered wildcard databases,
  so they cannot acquire a session between the disconnect and the hold. The agent uses this
  path for an explicit `proxy_kill` and for `proxy_pause` on a session-mode container.
  It follows the existing fencing, catch-up, promotion and primary-rewrite sequence. PostgreSQL
  resume clears any per-database pauses left by older agents before global `RESUME`, regardless
  of the container's pooling mode. Clients must
  reconnect and reacquire session locks. In-flight work can be interrupted, and an ambiguous
  commit outcome must be reconciled by the application. A failed primary rewrite leaves that
  proxy held. Agents lacking `proxy_kill` fail the hold before fencing. A settings save does not
  redeploy the database automatically.
- **Before a pause** (`internal/panel/deploy/cluster_hold.go`): a PgBouncer `PAUSE` waits for the
  open transactions of every database behind the proxy and holds all new queries meanwhile. One
  transaction that a service keeps open (a lease or an advisory lock with a heartbeat) would stop
  every database of the cluster until the `PAUSE` gives up, and again on every retry.
  So with transaction pooling the panel first asks each proxy, with the read-only control op
  `proxy_activity`, what a `PAUSE` would wait for, and pauses nothing while the answer is too long:
  - The agent takes the server connections bound to a client from `SHOW SERVERS` (`active`) and
    joins them by process ID with `pg_stat_activity.xact_start` on that server. The age of a
    connection, or of its last request, is never used as a transaction's age. Idle clients and
    clients waiting for a connection do not count. The answer holds database names, phases
    (`idle in transaction`, `active`), counts and ages; no SQL text, no user, no address.
  - With nothing open the panel pauses at once. Otherwise it looks again every 2 s for at most
    30 s, while queries keep running: a transaction that has just begun may be the start of a long
    one. At the second look, everything younger than 2 s is ordinary traffic and may be paused;
    after 10 s of watching, so is everything younger than 10 s, because it began since. A
    transaction of 10 s or more at the end of the wait refuses the restart or the switchover: the
    deployment fails, names the databases and says what to do. Nothing was paused, so a retry
    costs the running queries nothing either.
  - What cannot be seen is not "nothing": a session whose state the database user may not read,
    or a proxy that fails to answer three times in a row, refuses as well. An agent that predates
    the op is the exception: the deployment warns and pauses as before.
  - The check does not replace the drain. A transaction that begins after it and stays open still
    makes the `PAUSE` time out. So a planned pause gets 12 s (`position` of `proxy_pause`; an agent
    that predates it takes 40 s), and all proxies pause at the same time, so their waits do not add
    up. Then every proxy, including those that hold, is pointed at the unchanged primary and
    resumed, all at the same time, each up to three times, and the deployment fails naming the databases whose
    transactions were in the way. A proxy that could not be resumed is named in
    the deployment's error and events; the write route pass keeps trying to resume it ("Write
    route" below), and so does the next deployment before it replaces a replica. A proxy whose primary could not be written, or with a promotion pending, is never
    resumed. A proxy that answers "already paused" counts as drained only once `SHOW SERVERS` is
    empty.
  - Berth never ends a session or a transaction to get a pause through. Session pooling has its own
    contract (above: its clients are disconnected), so the check does not run there. A forced
    promotion, and the pause before an outdated proxy is retired, do not check either and keep
    40 s: what is still open then is interrupted, so it gets the longer time. MySQL,
    Redis and MongoDB are unchanged.
- **Uncertain promotion**: Postgres and MySQL persist a pending promotion before fencing.
  A lost reply is resolved by querying the target's live role. If it cannot be confirmed ready
  and primary, the deployment fails with the old primary fenced and proxies paused. The marker
  survives panel restarts; subsequent deployments refuse to restart the old primary until the
  target is confirmed; once it is, that deployment points every proxy at the new primary and
  resumes it (ProxySQL's members, PgBouncer's primary file and pause) before it goes on.
  An unresolved marker can require operator recovery. Postgres keeps its
  fence across container restarts; only an explicit control operation removes it. When the
  fence itself fails, nothing was promoted: the pending promotion is withdrawn, the old primary
  is unfenced and the proxies resume on it (Postgres, MySQL). A Postgres marker left by an
  older failure is settled the same way when the recorded primary still answers as primary
  beside a target that still replicates (a promote is sent only after the old primary is
  stopped); a lost promote reply stays unresolved.
- **MongoDB initiation**: `rs_sync` asks `hello` for `setName` instead of `replSetGetStatus`,
  because mongosh 2 throws a failed command as an error that a `try/catch` does not see.
- **MongoDB elections**: deployments reconcile the actual primary before replacing members;
  workbench requests discover the live primary instead of trusting stored roles. Two voting
  members are rejected for new configurations; an existing pair must first expand to at least
  three before rolling replacement, or shrink to a single member.
- **MongoDB region and node-offline moves**: the member flow of "Deployment regions" applies
  (a single member moves through a temporary pair). MongoDB's rules for the temporary set:
  every `replSetReconfig` adds or removes one voter (4.4+), so each `rs_sync` call names a
  single change and the script applies one per reconfig; a joining member counts as a copy only
  once it is `SECONDARY` (`newlyAdded` members do not vote and cannot be elected, and
  `STARTUP2`/`RECOVERING` are not ready), so the primary is switched to it and an outside
  member removed only after that. `rs_sync` is retried (up to 12 times, 2 s apart) on any failure except a
  timeout or an agent that lacks the operation: the first reconfig after the switchover's election
  fails with `CurrentConfigNotCommittedYet` until the new primary's term commits, but the agent
  never forwards the client's stderr (it can quote secrets), so the panel sees only "client exited
  with status N" and cannot tell that cause from another (the operation is declarative, so running it
  again is safe). The step-up is retried a few times (a member just behind
  the primary, or still clearing `newlyAdded`, loses the election). Elections are not pinned
  by priority: before a member joins or leaves, and before the outside members are removed,
  the primary is read from the set again (also before the return to the preferred region); a member
  that is the primary again is not removed (the deployment fails, saying that an election made an
  outside member the primary, the outside primary keeps serving, and the next deployment continues).
- **One member**: the primary restarts in place. PgBouncer and ProxySQL hold queries meanwhile;
  Redis and MongoDB clients see a short interruption. `GET /services/{id}/check` hints to add a
  replica.
- **Around the database**: the workbench runs in the primary's container; backups in a
  replica's (the primary when none runs; Postgres replicas run with `hot_standby_feedback` so a
  long `pg_dump` is not cancelled); external access is published by the proxy on the
  external-port node (by a member for MongoDB; by the node's dataplane for a Redis in forwarder
  mode); terminals and the instance list label each
  instance with its member and role; `GET /services/{id}/members` reports each member's live
  replication state.
- **Limits**: ordinary deployments and settings updates reuse proxies with unchanged port
  bindings. Changing or removing a published port requires proxy replacement and can disconnect
  sessions; its host port has one owner. Proxies retained after scale-down continue using node
  resources to preserve existing sessions. Redis clients are not transparent across a
  switchover: they must reconnect after the proxy closes their connection, and retry a command
  rejected with `READONLY` (or `-UNBLOCKED`, `EXECABORT ... READONLY`) on a new connection.
  That retry is safe even for `INCR`/`LPUSH`, because the rejection proves the command did not
  run; a command whose connection closed with no reply has an unknown outcome in general and
  only idempotent ones should be retried blindly. Blocked `BLPOP`-style calls on the old
  primary get `-UNBLOCKED`; subscribers must resubscribe and miss messages published meanwhile.
  Truly hiding the switch needs a RESP-aware proxy that holds and replays commands; HAProxy in
  TCP mode cannot. MongoDB external drivers must be able to
  resolve and reach the replica-set member addresses advertised by the server. MongoDB members
  use the generated `MONGO_REPLICA_KEY` variable for internal authentication.
- **Redis primary failover** (`deploy/cluster_promote.go`): when the primary's node stays offline
  past `--offline-grace`, the node failover promotes the replica with the largest replication
  offset (`REPLICAOF NO ONE`), records it as the primary and points the other replicas at it;
  HAProxy follows `role:master`. It promotes only when every reachable replica has also lost
  its link to the primary, so a panel that only lost contact with a node never creates a second
  primary, and only while no deployment holds the service's slot. Writes the old primary
  acknowledged but had not streamed are lost (asynchronous replication). When the node
  reconnects, a member recorded as a replica that still runs as a primary is made to follow
  the recorded primary before anything else; until then a partition that the replicas did not
  see could leave two masters behind HAProxy.
- **Forced promotion** (`deploy/cluster_forced.go`, `POST .../database/promote`, API.md "Forced
  promotion"): PostgreSQL and MySQL never promote by themselves (no witness separates a lost node
  from a cut link, and a second primary costs more than waiting for a person), so an owner
  promotes a replica once the recorded primary's node is lost. The panel refuses unless the
  node is offline with no connected agent for longer than the grace; every connected member
  answers, none reports itself a primary and none still streams from the primary (a
  PostgreSQL replica streaming from another replica, a cascade, does not count; the agent
  reports the WAL receiver's `upstream`, and an older agent's streaming replica still counts); the chosen
  replica is the most advanced reachable one (PostgreSQL: received WAL, replay position plus
  lag; MySQL: GTID sets, compared as sets, so two diverged replicas are each behind the other)
  or the owner typed the phrase that names the measured loss and accepted it; and no deployment
  holds the service's slot (`claimRecovery`, the same slot the Redis and libSQL failover use).
  The sequence follows the switchover's own markers: `PromotionPending` is persisted first;
  PgBouncer and ProxySQL on reachable nodes are held (best effort: with the primary gone nothing
  is being protected); `promote` (MySQL with no position, which first waits for the replica to
  apply what it received, since RESET REPLICA ALL discards the relay logs); the member is read
  again and must be a ready primary; one transaction records it (`SetDBPrimary`), marks the old
  primary, any member that was ahead of it and any member that could not be asked `syncing` (they
  are copied again), and clears the pending marker; `mark_promoted` writes the container's start
  token (MySQL `berth-promoted` in the datadir, Postgres in PGDATA, which the member script
  honours for the same container only) so a restart of the replica container starts it as the
  primary, never a recreate; the proxies are pointed at it (PgBouncer's primary file; ProxySQL
  follows `read_only`) and resumed; the other replicas follow it. A promote that failed and
  provably changed nothing (the member still answers as a replica) withdraws the pending marker
  and resumes the proxies on their old target: nothing is half promoted. One whose outcome
  cannot be read keeps the marker and the held proxies and says so; retrying settles it from the
  member's own answer (it is never promoted twice), and only that member can be promoted
  meanwhile. When the old primary's node returns, `OnHello` runs `fencePromotedPrimaries` before
  anything else: a member recorded as a replica or `syncing` that still answers as a primary is
  fenced (Postgres: client connections rejected and terminated; MySQL: `super_read_only`), its
  node's PgBouncer is repointed at the recorded primary, and a deployment is queued to copy the
  primary to it (an event names why). Any member recorded as a replica that answers as a primary
  is fenced the same way wherever it runs: the recorded primary wins, the other refuses writes,
  and a promotion that ran but was never recorded (the panel stopped between the two) is recorded
  first. The old primary never rejoins as a primary; its data after the promotion is discarded.
  Until its node returns a stranded member (`syncing` on a disconnected node) takes no part in
  the next deployment: it is skipped, its proxies are not held, and it does not count as a
  replica to switch to. Writes the old primary acknowledged but had not replicated are lost
  (asynchronous replication), and so is whatever the promoted replica lacked of the most advanced
  one when the owner accepted that.
- **Not in this version**: automatic failover of Postgres, MySQL and MongoDB primaries when their
  node fails (PostgreSQL and MySQL have the owner-confirmed forced promotion above; their primary
  otherwise changes only during a deployment); replicas left following the old primary between a switchover and
  their next replacement may replicate through it (cascading) until the next deployment; the
  volumes of removed members are not deleted; a panel restart in the middle of replacing a
  member can leave that member stopped until the next deployment; Postgres session features
  (LISTEN/NOTIFY, session advisory locks, `SET` outside a transaction) require session pooling. Deployment unit tests use fake agents. The docker-tagged PostgreSQL session test covers
  lock ownership across transactions, exclusion and explicit unlock, disconnect cleanup,
  holding new connections and wildcard databases, and reconnecting to a rewritten primary
  target. It uses two disposable independent databases and does not test replication.

### Read entries (`POSTGRES_READ_URL`, `MYSQL_READ_URL`, `REDIS_READ_URL`)

Reads can go to a replica near the application instead of crossing a region to the primary. A
link of a PostgreSQL, MySQL or Redis/Valkey database gets `<KIND>_READ_URL` next to `<KIND>_URL`
(`databases.ReadURLKey`, in `LinkKeys`, so it is written, kept and removed with the link, stored
and redacted like every link variable). It is set for **single-copy databases too**, where it leads
to the primary: an application written against it keeps working when the database later gains
replicas, and nothing is relinked. MongoDB (drivers use `readPreference=nearest` on the replica-set
URL) and libSQL (below) have none. Bound template links, shared preview gateways and every other
address that has no read route give the read URL the link's one address.

**Write route (PostgreSQL).** `berth-primary.ini` in the proxy's container names the primary. The
start script writes it from the container's environment, which holds the primary of the container's
creation, only when it is missing; switchovers and promotions rewrite it (`proxy_primary`). A restart
can still lose it with the container keeping its ID: gVisor's root overlay starts from the image
again. The proxy then listens, passes its health check and sends every write to a member that may no
longer exist. So the route is reconciled, by `deploy/writeroute.go` in the same pass as the read
entries: when a proxy or member starts, a node reconnects or a deployment ends, and otherwise every
minute. The target is the recorded primary, and only while no promotion is pending, its node is
connected and the member itself answers `status` as a primary; in doubt nothing is sent. The pass
holds the service's deployment slot from reading the record to the last answer, so deployments,
switchovers and promotions never interleave with it. On the agent `proxy_route` compares the file,
asks PgBouncer which member the application database and `postgres` are routed to (`SHOW DATABASES`),
and opens a connection to each through the proxy, of which at least one must reach a writable server
(a dropped database, or an application pool so full that the probe waits, is no fault of the route). Only a wrong
file or a wrong loaded route is written and reloaded, then all of it is verified again and recorded in
`berth-primary.applied`. Before the first check of a proxy, and after a failed one, the pass asks it
whether it is paused (`proxy_activity`): a deployment that pauses a proxy holds the slot, so a pause
found here was left by one that did not finish (the panel stopped, the node was away). A panel start, a
returning node, a new container and a resume that failed all make the next check a first one. It is not
asked every 10 minutes: the question runs clients in the proxy. All that is sent to one proxy has 75 s,
because a forced promotion waits for the slot. The proxy is pointed at the primary and resumed, and the
timeline says so. A deployment holds the slot, so it does the same itself: while it waits for a node,
and once the primary serves, before it touches a replica. The minute check (`position` "quick") reads the two files and runs no
client while they match; the full one runs every 10 minutes, except under a PgBouncer PID 1, which
does not reap. A failure is retried after 15 s, doubling up to 5 minutes (at once when a container of
the database starts); the third in a row, the recovery and every correction are on the service's
timeline. An agent without `Hello.db_write_route` gets `proxy_primary` once per start of the proxy,
unverified.

**Read-your-writes is not guaranteed on a read URL.** Replication is asynchronous (a round trip
plus the apply time, normally tens to hundreds of milliseconds, longer in write bursts, and the
fallback below only bounds it at 30 s by default). A value written through `<KIND>_URL` can be
missing from the next read through `<KIND>_READ_URL`. Berth does no session-level consistency:
read what must reflect a write just made through `<KIND>_URL`, or wait for it yourself
(`pg_last_wal_replay_lsn()`, `WAIT_FOR_EXECUTED_GTID_SET`).

- **PostgreSQL**: the same proxy and port, the database `<db>_ro` (`app` → `app_ro`). PgBouncer's
  `[databases]` includes `berth-read.ini` next to `berth-primary.ini`; the agent writes one
  `<db>_ro = host=<members> port=5432 dbname=<db>` for every database of the cluster (listed on
  the primary member, `DatabaseControl databases`, and passed in `proxy_read`'s `position`, so
  the proxy runs no client; an agent without the op lists them through the proxy. A database
  created later gets its entry within `databases.ReadRefresh`, 5 minutes) and reloads (`DatabaseControl proxy_read`; it checks with
  `SHOW DATABASES` that the entries loaded, then records the file's SHA-256 in
  `berth-read.applied`; it reloads nothing while that record matches, so a reload that failed is
  retried rather than remembered as done). The
  proxy script seeds `<POSTGRES_DB>_ro` on the primary so reads work before the first
  `proxy_read`. A replica rejects writes, so a write on the read URL fails; **while the entry falls
  back to the primary it does not**: the read entry is a routing choice, not a role, so use a
  `SELECT`-only role when the application must not be able to write through it.
- **MySQL**: the same proxy and port, the user `<user>_ro` (`app` → `app_ro`, same password). ProxySQL
  carries it with default hostgroup 30, which holds the members the entry reads from (every
  member until the first `proxy_read`, then exactly the chosen ones; the writer and reader
  hostgroups 10 and 20 and their `read_only` monitor are unchanged). The user also exists in MySQL
  with `SELECT` on the application's database only (not on `mysql.*`), created once by
  `proxy_read` through the proxy's writer and replicated to the members (it is created again
  while its `SELECT` grant is missing, not only while the user is), so even a fallback read
  cannot write. `proxy_read` loads hostgroup 30 only when the runtime's list differs from the
  chosen one. The monitor puts the writer into hostgroup 10 at runtime only, so every load (here
  and in `proxy_pause`, `proxy_resume` and `proxy_offline`, `dbcontrol.proxysqlEdit`) carries the
  runtime's writer rows along and takes them out of the configured table again: a load without
  them breaks the writer's running transactions, and the monitor puts it back `ONLINE`, a paused
  one too. The user's password is the application user's at creation; rotating `MYSQL_PASSWORD` is
  not followed (recreate the user, or redeploy after dropping it). The external TLS port (3307)
  has no read entry.
- **Redis/Valkey**: the same host, port `6381` (`databases.RedisReadPort`). Each node's forwarder
  serves a second route on the service's virtual IP (`RedisRoute.read_members`, `read_port`):
  a new connection goes to the first member, in the panel's order, whose `ROLE` reply says
  replica with the link `connected`, and to the master only while there is none. Reads are
  harmless on any member, so a session is closed only when its member stops answering, loses
  its link or is removed, never because a nearer replica returned. Redis has no lag threshold:
  `ROLE` reports the link, not a delay. **HAProxy mode** (a node with `--forwarder off`, an older
  agent): the proxy script also listens on 6381 and sends a connection to the replicas whose link
  is up, else to the primary (`haproxyRedisTemplate`, `frontend redis_read`). The
  external TLS port has no read route.

**Members of a restarted ProxySQL (MySQL).** The start script lists every member slot, those beyond
`BERTH_MYSQL_MEMBERS` (the members when the container was created) `OFFLINE_HARD`, and starts ProxySQL
with `--initial`, so every restart of the container drops what was changed at runtime. A member added
later is resumed once, when it joins; its proxies are not replaced for it. After a restart it is
parked again, and the `read_only` monitor does not look at an `OFFLINE_HARD` server: when that member
is the primary, the proxy has no writer and every write through it waits, then fails. So
`deploy/proxymembers.go` keeps the recorded members in rotation: when a proxy starts, its node
reconnects or the member list changes, and otherwise every 5 minutes (`databases.ReadRefresh`). It asks
the proxy which members it has parked (`DatabaseControl proxy_members`, one read of
`runtime_mysql_servers`, `OFFLINE_HARD` or absent) and sends `proxy_resume` for those only, the
primary first; a healthy proxy is only read. It holds the service's deployment slot from reading the
record to the last answer (at most a minute per check), sends nothing while a promotion is pending, and resumes a member only when
it is recorded as the primary or a replica (not `syncing`) and itself answers `status` in that role,
so a former primary that is still writable never becomes a second writer. A member a switchover
paused is `OFFLINE_SOFT`; one found so while nothing holds the slot was left by a deployment that did
not finish, and is resumed the same way (the result's `paused`; an older agent leaves it empty). Failures are retried after 2 s, doubling up to
5 minutes (at once when a member of the database starts); the fifth in a row, the recovery and every
correction are on the service's timeline. The read list is sent again after a start too. An agent
without `proxy_members` cannot tell a parked member from a serving one, and resuming the primary
breaks its running transactions: there each member is resumed once after a start the panel saw, and a
restart while that agent was disconnected is not noticed until the agent is upgraded or the database's
proxy starts again.

**Nearest first.** For PostgreSQL and MySQL a proxy on node N in region R reads from, in this
order: the healthy replicas on N, else those in R, else every healthy replica, else the primary
(`databases.ReadMembers`; the tier's members are listed comma-separated and PgBouncer
round-robins among them, ProxySQL by weight). For Redis the panel lists the members node,
then region, then ordinal (`eastwest.addReadRoute`). Regions are the nodes' labels, a preference
and not a measured latency; without a label the order is by ordinal. An application on a node
that runs no proxy reaches the proxies as it reaches the primary entry (the east-west route's
near backends); a node with a local proxy uses it.

**Lag fallback.** The deploy orchestrator's read pass (`deploy/readroute.go`, every 15 s and when a
deployment ends) asks every running replica for `status` and keeps a replica in the lists only
while it replicates, answered, and lags at most `--db-read-max-lag` (default 30 s; PostgreSQL's
lag is the replay delay `DatabaseControlResult.lag_seconds`, zero when everything received was
replayed, a broken stream being "not replicating"; MySQL's the applier delay in seconds). With none
left the list is the primary alone, once noted on the service's timeline, and again when replicas
serve. A list is sent only when it changed (and every 5 minutes), to proxies of the current script
(`proxy_config` equal) on nodes whose agent advertises `Hello.db_read_routes`. The pass asks a
proxy's `proxy_config` once per container and wanted version (the pooling mode is part of it): a
proxy that names an older version is left alone until a new container or a new wanted version,
and one that does not answer (an agent error, or an empty first line while a restarting proxy
rewrites its file) is asked again after 15 s, then 30 s, doubling up to 5 minutes. A saved but
undeployed pooling mode therefore stops the proxy_read of the proxies of the other mode until
the deployment replaces them; it does not run while
a deployment holds the service, so a database's read entry is complete (MySQL's read user created,
the lists narrowed to replicas) within one pass after its deployment ends, up to 15 s; until then PostgreSQL
reads use the seeded entry on the primary and MySQL's read user may not exist yet. Between two passes a replica that died is not replaced in the lists: ProxySQL shuns it,
and PgBouncer skips a failing host only while its tier has another (a tier of one replica
errors until the next pass; real-host verification pending).

**Upgrade.** The PgBouncer and ProxySQL scripts changed, so every PostgreSQL and MySQL proxy
is replaced once at the next deployment of its database (their configuration version
differs; ProxySQL reported none before). That is the same one-time reconnect as any proxy
replacement: the old proxies drain together once the new ones run and close their client
sessions once; a proxy that owns the published external port refuses external connections
until its replacement is healthy. Upgrade the panel and then the agents (the new variables are
filled into existing links as soon as the panel has them, but only reach the proxies, and only
work, after the redeployment; the agents' forwarders serve the Redis read port from the first
route push). Until a database is redeployed its `*_READ_URL` of PostgreSQL leads to a database
`app_ro` that the old proxy does not have and of MySQL to a user it does not have: redeploy the
databases, then the applications that use the read URL. A rollback to an older panel keeps the
variables and brings back proxies without the entries, so reads on the read URL fail until the
variables are removed.

**Proxy PID 1 and agent execs.** The agent runs its clients in a proxy as `timeout -s KILL <n>
<client>` so they end even when the agent goes away. BusyBox's `timeout` (Alpine images:
PgBouncer, HAProxy) forks a watcher that outlives its parent and is reparented to PID 1, so a
PID 1 that never waits for strangers keeps one zombie per exec: measured on gVisor with the
pinned PgBouncer image, about 70 KiB of sentry memory each, charged to the container's cgroup
(1250 zombies: 20 → 119 MB of a 128 MB proxy limit). The PgBouncer script therefore keeps its
shell as PID 1 (it waits for PgBouncer, which also reaps every orphan, passes TERM and INT on and
ignores HUP), and reads and writes of a container's own files (`proxy_config`, the read file of
`proxy_read`, a member's promoted marker) run without `timeout`, since they end by themselves; clients that wait on a server
keep it (`psql` and `redis-cli` cannot bound every wait themselves). The databases of
`proxy_read` are listed on the primary member (postgres reaps), so a proxy's periodic work runs
no client. v0.2.1's script (`databases.ProxyConfigCurrent`) stays current: its proxies are not
replaced for this, keep PgBouncer as PID 1 until they are replaced anyway, and leave a zombie
only for client execs on events (a switchover, a changed read list). Redis members
(`redis-server` as PID 1 on Alpine) do not reap either, so the agent sends their control commands
(`status`, `fence`, `promote`, `handover`, `follow`, `probe_user`: `INFO`, `REPLICAOF`, `FAILOVER`,
`ACL SETUSER`) over RESP to the member's backend binding, as the workbench browser already did,
bounded by the connection's deadline; only a member without a binding gets the exec. The
promoted marker of an in-place promotion (`dd`, `rm`) is a file step without `timeout`, and backups
(`redis-cli --rdb`) run as the exec's own process, so a member's control leaves no zombie.

### Proxy resources

Proxy containers reserve far less than their hard limit (`databases.ProxyResources`;
`core.Resources.MemoryRequestMB` is the memory placement needs free and the capacity view counts,
`MemoryMB` stays the container limit; `CPURequestMilli` the CPU reservation, `CPUMilli` the
limit). A proxy instance's reservation is always derived from its kind, not from a request (services
set their own, see "Memory reservations and OOM priority"). Measured with the pinned images and Berth's own scripts on Docker 29 (cgroup v2,
`memory.current`/`memory.peak`, RSS from `/proc`), saturating loads (pgbench `-S`, redis-benchmark
GET, `SELECT 1` loops):

| Proxy | Idle | 500 clients | 2000 clients | CPU | Reservation | Limit |
|---|---|---|---|---|---|---|
| PgBouncer 1.26 (transaction / session) | 9 MB RSS, 11-14 MB cgroup | 13 MB RSS, peak 16-21 MB | 25 MB RSS, peak 33-37 MB | ~0 idle, at most 1 core (single-threaded) | 50m, 32 MB | 1000m, 128 MB |
| HAProxy 3.4 (Redis) | 36 MB | 44 MB | 68 MB (2000 idle SUBSCRIBE: 61 MB) | 0.1% idle, ~2 cores saturated | 50m, 48 MB | 1000m, 256 MB |
| ProxySQL 3.0 | 32 MB | 61 MB | 122 MB peak, 104 MB after | ~110m idle (monitor), ~1.6 cores saturated | 150m, 64 MB | 1000m, 384 MB |

Before, every proxy reserved 100m and 256 MB with limits of 500m and 256 MB. Existing proxies
are not recreated for this: placement (`scheduler.ReservePlace`) and the capacity view count a
running proxy instance with its kind's current reservation (`databases.ProxyAllocation`)
whatever it was created with, and its container keeps its old limits until its next natural
replacement.

## 17. Deletion and teardown

`internal/panel/deploy/teardown.go` (orchestrator), `cleanup.go` (the cleanup queue),
`internal/agent/docker/teardown.go` (agent side), `databases.Manager.ServiceDeleting` (links).
API contract in API.md "Deleting a service or a project".

- **What a delete removes.** `DELETE` of a service (any kind: app, database incl. libSQL,
  template-installed, compose-imported, all the same path) or of a project (every service, every
  environment, production and previews): deployments in progress (and their builds) and queued
  ones, every container in every environment and every state (starting, healthy, draining, kept
  for an unconfirmed ingress), routes and edge table entries (the hostnames go with the domain
  rows; certificates of names no domain uses are not renewed or pushed), database external access
  (the published port closes with the container; the agent rewrites `BERTH-EXTERNAL` and its
  override file at once after a removal, not only at the next 30 s pass; reservations and holds go
  with the rows), the volumes (below), environment networks of a deleted project, and the rows:
  deployments, build logs and events, instances and their metrics, variables, domains, external
  access and holds, `database_signing_keys`, backup schedules and backup records, links, volume
  pins, share links (with the environment), and a project's capabilities and platform-managed
  Valkey (its hidden service goes with the others; §20). East-west proxies follow the live instances (a route
  refresh triggers their sync).
- **Volumes: deleted with the service** (like Railway and Render, where a volume belongs to its
  service). The agent removes every volume named `berth-<org>-<service>-` (and `<env>-` for one
  environment); ids are lowercase panel ids without `-`, checked by the agent, so the prefix names
  one service of one org and never a system volume (buildkitd, registry). A volume still used by a
  container is not removed (Docker refuses; no force): it stays queued until the container is
  gone. **Backups in S3 are kept** (`[<prefix>/]<org>/<service>/<env>/...`; no new backups and no
  more retention pruning for a deleted service). The web confirmation lists the volumes that go,
  says backups are kept, names linked services and the public port, and requires the name.
- **Image-declared volumes (anonymous).** An image's own `VOLUME` lines give the container
  anonymous volumes the service never asked for. Every agent path that removes a service
  container passes `RemoveVolumes` (`RemoveInstance`, `RemoveContainer`, a failed start,
  stopped-instance cleanup, the runtime check); a recovery restarts the same container and
  removes nothing. The volume helper containers of volume copy run an empty image and
  declare none. The node cleanup report also lists leftovers now: an anonymous volume (64-hex
  name) that no container mounts and that is over an hour old is an orphan, deletable on an
  admin's confirmation (`removeOrphan`/`RemoveOrphanVolume` accept that name form only for the
  whole-node scope, still refusing a mounted volume). When a started container has such mounts
  that no named volume of the request covers, the agent returns their paths in
  `RunContainerResult.image_volumes` and the deployment gets one timeline event naming the
  paths (paths only, at most 8) and saying that data written there is lost when the instance
  is replaced.
- **Run-as user and the owner of a new volume** (`Service.user`, migration 0116,
  `RunContainer.user`; `internal/agent/docker/volume_owner.go`). `user` is `uid[:gid]` or
  `name[:group]` (`core.ValidRunUser`), set from compose `user:` or the API, empty = the
  image's `USER`; it becomes `Config.User` of the container (a field of the engine API, no
  shell). Nothing in the agent depends on the image's user: the health probes are TCP/HTTP from
  outside or Docker's own exec of the configured command, log collection reads the engine's
  log files, the terminal's exec runs as the container's configured user, and volume copy uses
  its own helper image. An agent without `Hello.service_config` is refused a service with a
  `user` outright (an older agent would drop the field and run the container as the image's
  user). A new named volume is owned by root, and a mount target that does not exist in the
  image gets no copy-up, so an image that runs as another user cannot write it. On Docker the
  agent, between create and start, finds the volumes that did not exist before this
  `RunContainer`, and for each whose root (read through the archive API of the created
  container) is an empty directory owned by `0:0` it extracts a tar entry for the mount
  directory owned by the container's user. The agent resolves the ids itself (a number needs no
  lookup; a name is read from the container's `/etc/passwd` and `/etc/group` through the archive
  API) and puts them in the tar header; it does not use the daemon's `copyUIDGID`, which
  resolves the user in the daemon, not in the container: the moby sources through 28.x/29.x
  (`daemon/archive_tarcopyoptions_unix.go`) look the name up with `idtools.LookupUser` (up to
  27) or `moby/sys/user` in the daemon process (28 and later) against the host's passwd, and
  only the unreleased main branch reads the container's filesystem, so a named `USER` the host
  lacks fails and one it maps differently gets the wrong owner. Explicit ids work on every
  engine version and are mapped through the daemon's user namespace. If the lookup or the
  extraction fails, the failure is logged and the volume stays root-owned. Never touched: a volume that existed, one with content (Docker's copy-up of the
  image directory already gave it the image's owner), one not owned by root, a container that
  runs as root. Engine API only; no host path, shell or helper. On Podman the
  archive step would be overwritten: at start libpod `fixVolumePermissions` chowns a new, empty
  named volume to the container's user and then, unless the mount has the `U` option, chowns it
  again to the owner of the mount target in the image (root for most images, which is the
  `Permission denied`). So on Podman the agent sends the named volumes of a container whose
  effective user (the service's `user`, else the image's `USER`) is not root as `Binds` entries
  `name:/path:U` instead of `Mounts` (the compat API carries `U` only there; the name is always
  an agent-generated volume name, never a path). A container that runs as root keeps plain
  mounts, so images that start as root and drop privileges to the owner of their data
  directory still get a volume owned like that directory;
  libpod resolves the user itself and chowns only a never-used volume that is empty or just
  copied up, so existing data and owners stay (a volume Podman already marked as chowned, for
  example one a start before this change left root-owned, stays root-owned). Rootless Docker is
  skipped. Failure is logged and never fails the start. A volume created
  before this behaviour exists, or by a failed earlier start whose chown did not happen, stays
  root-owned: run the image as root with `user: "0"` or recreate the volume.
- **Linked services**: the link variables a deleted database set on them (`LinkKeys`) are
  removed in every environment, except a key another remaining database of the same kind also
  sets on that service. Like Railway's broken references: the linked services keep running with
  the old value until their next deployment, which no longer has it. Audited
  (`unlinked_variables`, keys only).
- **Order (crash safety and races).** 1. tombstone: `services.deleting_at` (project:
  `projects.deleting_at` and all its services; migration 0017); `CreateDeployment`,
  `CreateService` and `CreateEnvironment` refuse a tombstoned service or project (`ErrNotFound`),
  and every run re-reads the service with the environment before building and before every batch
  (`checkEnv`), failing with "the service is being deleted". 2. hold the service's runs and cancel
  them, waiting for their failure handling (a start in flight is removed by instance id, a build
  is cancelled on its node); cancel queued deployments. 3. queue the data removals (volumes,
  networks) durably. Networks go to every node that ran something of the service (its volume
  pin, live instances, every instance row of its last 100 deployments per environment, failed
  ones included). **Volumes are queued on every registered node**: the records are not enough, because
  the agent creates the named volumes before the container, so a start that failed before the
  panel learned a container id, an instance row older than the history window, or a node the
  service moved away from can hold volumes no row points at (the leftover volumes seen after
  deleting projects with failed or multi-node services). The agent removes only
  `berth-<org>-<service>-` (the ids contain no `-`, so the prefix names one service of one org),
  so a node without any finds nothing. Only the nodes the records name (`nodesOf`) are waited for in the request;
  the other nodes get the durable entry and their queue is flushed in the background (they are not part of
  the report's counts), so a slow or hung node that never ran the service cannot stall a delete. The removal is sent only when the service row is gone or
  tombstoned (`targetGone`), never for a service that lives. A node that is offline keeps the
  durable queue entry (`removals`) and runs it on its Hello; that queue is the pending-work
  mechanism, and the scheduled node cleanup's orphan report stays the safety net for volumes
  that predate this (or for a node removed and re-enrolled). 4. take every live instance out of the
  routes, push, stop them in parallel; a node that is not connected is not waited for (its
  containers are queued). 5. the link hook, delete the rows, release the hold, push routes, run
  the queue on the connected nodes. A crash anywhere leaves the tombstone, and `Run` finishes the
  delete at startup (idempotent). A delete runs detached from the request (5 min bound), so a
  client that goes away does not stop it half way.
- **The cleanup queue** (`removals`, migration 0017; a system table keyed by node, entries
  `container | instance | volumes | network` with their org, deterministic ids so queueing twice
  is one entry). Mirrored in memory, loaded at startup, retried on every Hello and every 30 s for
  connected nodes; containers first, then volumes, then networks; attempts and the last error are
  kept. A data removal is sent only when its target is gone (service row missing or tombstoned,
  environment missing or `deleted`, project tombstoned); one whose target lives for 10 minutes
  (a reopened pull request, a delete that did not go through) is dropped, so it never removes
  live data. `DeleteNode` drops a removed node's entries. Independently, an agent's Hello lists
  its managed containers (label `berth.instance`) and the panel removes every one whose instance
  is not live (a deleted service's rows are gone, so all of its containers qualify), after routes
  were pushed to that node.
- **Previews.** `closed` (and turning `previews_enabled` off, which closes every open preview of
  the project; a `closed` event also reaches projects that turned previews off) runs
  `TeardownEnvironment`: data removals queued, then the status CAS to `deleted`, then
  `StopEnvironment` (cancel, hold, stop), the environment's volume pins released, the queue run;
  the preview manager then deletes its domains and revokes its share links (a reopened pull
  request never revives an old link). Sleep (idle or the preview limit) only stops containers and
  keeps volumes. A fork's `pending_approval` preview is closed the same way. A crash between the
  status change and the stop is finished at startup and on Hello (`sweepTornDown`: live instances
  of a `deleted` preview are torn down, of a `sleeping` one stopped).
- **Proven by** `internal/panel/deploy/teardown_test.go` (delete removes everything and nothing of
  other services; delete while building, pulling and starting: run cancelled, build cancelled on
  the agent, in-flight container removed by instance id, nothing started afterwards; node offline
  then reconnect, also across a panel restart, containers before volumes; crash after the
  tombstone; project with previews on two nodes; node removal with a stateful service, which then
  redeploys elsewhere; preview teardown and a reopen race; a crashed preview close; data removals
  wait for their target; a volume in use stays queued), `internal/panel/api/teardown_test.go`
  (real orchestrator behind the API: report, audit without values, link variables, other org
  404, project delete, previews off), `internal/panel/databases/teardown_test.go`,
  `internal/panel/previews/teardown_test.go`, `internal/panel/store/sqlite/teardown_test.go`
  (tombstones, queue, metrics, cross-tenant cases), `internal/agent/teardown_test.go` and
  `internal/agent/docker/teardown_test.go` (prefix rules), and the `//go:build docker`
  `internal/agent/docker/teardown_docker_test.go` (volumes of one service only, in-use refused,
  network ownership, removal of an instance whose start is in progress, later start refused).

## 18. Project config

One JSON document per (project, environment) that apps read at run time (feature flags,
limits, URLs; never secrets: every org member can read it). Packages: `internal/configdoc`
(format, digest, tokens, the `/v1/config` handler, long polls, rate limit; shared, standard
library only), `internal/panel/config` (management service, token, preview snapshot, the
panel's public `/v1/config`, the agent push), `internal/panel/api/config.go`,
`internal/agent/configsrv` (the node-local listener and cache) and the INPUT exception in
`internal/agent/eastwest/iptables.go`. API contract in API.md "Config"; the read protocol also in
`docs/openapi/config.yaml`.

```
 container (env E, bridge bth-…E)                     node agent                          panel
   GET http://<gw E>:7300/v1/config ──INPUT──▶ configsrv listener on <gw E>:7300
   Authorization: Bearer bcfg_…        (iptables: -i bth-…E -d <gw E> --dport 7300 only)
                                       local addr <gw E> → network berth-<E> → cache[E]
                                       token SHA-256 ∈ E's hashes (current; rotated until expiry)
                                                ▲ SetConfig{upsert|prune|remove} (gRPC, mTLS)
                                                └──────────────────────────────── Syncer: on write,
                                                                    before RunContainer, on Hello
                                                                    (full), every minute (diff)
```

- **Store** (migration 0018, org-scoped, every method in the cross-tenant test):
  `config_documents` (current canonical document, version, digest, size), `config_versions`
  (the newest 50 per environment, pruned in the write transaction), `config_tokens` (SHA-256 of
  the token for lookups, a copy sealed with the org DEK through `secrets.Box.SealOrgSecret`
  (purpose `config-token`, id = environment) so new containers can be given it, and the
  rotated token's hash with its expiry). All cascade with the environment, project and org.
  `ConfigTokenByHash` is the one platform-wide query (the panel's public endpoint); everything
  after it goes through `Org(token.org)`.
- **Format**: `configdoc.Canonical` parses with numbers kept as written, requires an object and
  top-level keys `^[A-Za-z0-9_.-]{1,256}$`, and re-encodes with keys sorted at every level, no
  whitespace, no HTML escaping; 512 KB max. `digest` = hex of the first 16 bytes of its SHA-256;
  the ETag is the quoted digest. Writes are optimistic (`base_version`; the version check, the
  org's 5 MB total over current documents and the version insert run in one IMMEDIATE
  transaction). An equal document writes no version.
- **Tokens**: `bcfg_` + 32 random bytes (base64url), one per environment, created on the first
  `RunContainer` of the environment (`config.Agents`, which wraps the orchestrator's agent
  connection outside the east-west wrapper): the wrapper adds `BERTH_CONFIG_URL` (the panel's
  public URL), `BERTH_CONFIG_TOKEN`, `config_gateway: true` and the token to `redact`. The
  agent replaces `BERTH_CONFIG_URL` with `http://<gateway>:<port>` when it serves that network;
  an agent without the feature leaves the panel URL. The token is redacted from logs (it is not
  a system variable); the URL is not. Rotation (`POST .../config/rotate-token`) keeps the old
  hash valid for 10 minutes on the panel and on agents (expiry carried in `SetConfig`); running
  containers keep the old token until they are redeployed, so rotation is followed by a
  redeploy. A second rotation inside those 10 minutes drops the first old token.
- **Push** (`config.Syncer`): only to agents whose Hello carries `config.running`, and only the
  environments with live instances (starting, healthy, draining) on that node. Per node, pushes
  are serialized and built from the store inside the node's lock, so they apply in order. Hello
  forgets what the node had and sends a full sync (`prune` + `keep_env_ids`; split into messages
  of at most 3 MB of documents, under the agent's 4 MB gRPC limit). A write pushes that
  environment to the nodes hosting or caching it; `RunContainer` pushes it to its node first
  (bounded 10 s, never fails the deployment); every minute a diff (changed entries, removals of
  environments that left the node). The agent validates every entry (network = `berth-<env>`,
  digest matches, object) and refuses a message whole.
- **Agent** (`configsrv`, `--config-port`, default 7300, `off` disables): one listener per
  gateway address of every environment network (networks labelled `berth.managed`, not
  buildkitd's), opened on `EnsureNetwork`, before a `RunContainer` that asks for it, when a push
  names a network that exists, at start, and by a 30 s reconcile that also closes listeners of
  removed networks. A new listener refreshes the isolation rules first. The request's local
  address picks the network, the network the environment; the token must hash to one of that
  environment's (constant-time compare); anything else is 401, an environment not cached is 503.
  The cache is memory only: a restarted agent serves 503 until the panel's full sync, while a
  running agent keeps serving when the panel is down. 200 requests/s per environment (burst
  200). Long polls (`?wait=1..60` with `If-None-Match`) wait on a channel closed by the next
  push that changes the digest, re-check the token after waking, and answer 304 at the end of
  the wait. The port is reserved against database external ports (agent and panel).
- **Isolation**: the only new opening is `BERTH-ISO-IN: -i <bridge> -d <its gateway> -p tcp
  --dport <port> -j RETURN` per environment bridge (IPv4 and, for networks with IPv6, IPv6),
  before the chain's drops; another bridge's gateway, other ports and other host addresses stay
  dropped. Without root the rules are not installed (the node already reports isolation as not
  enforced) and the listener still answers; the token is then what keeps environments apart.
- **Panel endpoint**: `<panel>/v1/config[/key]` serves the same protocol (the token alone selects
  the environment), for local development and nodes without the listener; long polls there wake
  on the in-process write notifier.
- **Previews**: `previews.Manager` copies production's current document into a preview right
  before it copies the preview variables (so a fork preview gets it when approved), as version
  1 with `action: snapshot`, only when the preview has none; closing a preview deletes its
  document, versions and token (a reopened preview gets a fresh snapshot).
- **Proven by**: `internal/configdoc` (canonical form, digest, warnings, diff, tokens, handler:
  304, weak and list ETags, long poll wake-up within 500 ms and timeout, re-auth after a wake-up,
  bad `wait`, rate limit), `internal/panel/store/sqlite/config_test.go` (versions, pruning, CAS,
  quota, tokens, rotation, cascades, cross-tenant cases), `internal/panel/config` (only hosted
  environments pushed, change and removal pushes, Hello full sync, old agents skipped, injection
  before the start, preview snapshot and drop, 512 KB and 5 MB), `internal/panel/api/config_test.go`
  (validation fields, 409, 422 quota, audit without values, versions, rollback, viewer, CSRF,
  other project 404, rotation overlap on the public endpoint, long poll on the panel),
  `internal/panel/previews/config_test.go`, `internal/agent/configsrv` (environments told apart
  by gateway, another environment's token refused, rotation expiry, prune, refused pushes,
  listener closed with its network, long poll on a push), `internal/agent/eastwest`
  (`TestRenderConfigException`), `internal/agent/configserver_test.go` (dispatcher), and the
  `//go:build docker` `internal/agent/configsrv/config_docker_test.go` (dind: two orgs, two
  projects, production and preview).

### 18.1 Feature flags (Project & Platform)

Berth shares one pure-Go evaluation engine (`internal/flags`) across both **project feature flags**
(per-environment tenant rollouts synced alongside Project Config and Berth Edge) and **platform
feature flags** (Berth's own org-level progressive rollouts and internal admin previews).

- **Evaluator (`internal/flags`)**: deterministic SHA-256 10,000-bucket (0.01% precision) rollout
  (`bucket = int(sha256("salt:key:subject"), 16) % 10000`) with an independent arm hash
  (`"salt:key:subject:arm"`) for multi-variant weighted experiments, plus ordered AND attribute
  targeting rules (`eq`, `neq`, `in`, `not_in`, `contains`, `prefix`, `suffix`), subject overrides,
  optional `internal_variant`, optional per-variant JSON payloads, and irreversible
  `holdout_required` experiment integrity guardrails. Cross-language determinism with the JS/TS
  (`sdk/js`) and Go (`sdk/go`) SDKs is locked by `sdk/testdata/flag-vectors.json`.
- **Store** (migration `0122_feature_flags.sql`, SQLite & PostgreSQL twins):
  - Org-scoped (`OrgStore`): `flag_documents` (256 KiB per env, 2 MiB per org, optimistic CAS via
    `base_version`) and `flag_versions` (newest 50 retained, one-click rollback). Every org-scoped
    method has cross-tenant tests in `internal/panel/store/sqlite/flags_test.go`.
  - System-scoped (`SystemStore`): `platform_feature_flags` (built-in catalog + custom rollout
    flags with `allow_internal` separating rollout preview flags from org-only contractual flags,
    `percentage_bps` integer basis points `0..10000`) and `org_feature_flags` (explicit per-org
    grants and arbitrary custom slugs).
- **Sync & Agent delivery**: `EnvConfig` adds additive fields `flags_version = 230`,
  `flags_digest = 231`, `flags_document = 232` (gated by `Hello.feature_flags = 473`).
  `config.Syncer` pushes flags on writes, before `RunContainer`, on `Hello`, and on its periodic
  reconcile. `configsrv` caches the parsed flag document in memory with an independent change
  notifier and serves `GET /v1/flags`, `GET /v1/flags/{key}`, and `POST /v1/flags/evaluate` on the
  existing bridge gateway port (`BERTH_CONFIG_URL` / `BERTH_CONFIG_TOKEN`), with the panel serving
  the same protocol for fallback/local dev. Previews snapshot production flags on create (or fork
  PR approval) and drop them on close.
- **Berth Edge (`/_berth/flags`)**: `gate.Edge` projects only `client_exposed: true` flags into
  `routing.EdgeHost.FlagsJSON` (`agentpb.EdgeHost.flags_json = 23`, 64 KiB cap; omitted on wake,
  waiting static sites, and storage hosts) with `Overrides`, `InternalVariant`, and attribution
  stripped and `EdgePayload.Digest` computed solely from the exposed subset so server-only flag
  edits never change the edge digest. Hosts with no exposed flags (or in wake mode) answer `404`
  without setting a cookie. `internal/agent/edge` evaluates `GET`/`POST /_berth/flags` directly at
  the edge after Attack Mode PoW and preview/access gate checks, enforces per-IP (60/10s),
  per-host (600/10s), and 64-concurrency limits (a POST body is received, within 5 s, before a
  concurrency slot is taken), issues an HMAC-SHA256 signed host-bound
  `HttpOnly`, `SameSite=Lax` anonymous cookie (`__Host-berth_ff_id` on HTTPS / `berth_ff_id` on
  HTTP, signed with `ApplyEdge.flags_key = 15` derived from the panel `gate.KeyRing` and stripped
  before proxying upstream), requires same-origin on `POST`, and never returns `salt`, `overrides`,
  `rules`, non-exposed flags, or honors `internal: true` from browser callers.

## 19. Self-update

Packages: `internal/panel/updates` (check, stage, guard, rollout), `internal/selfupdate`
(semver, the atomic swap and the restart, shared by panel and agent), the agent's
`selfupdate.go`, `cmd/berth-panel/update.go`, `tools/release-sign`.

- **Public releases (default)**: `--update-release-url` / `BERTH_UPDATE_RELEASE_URL`
  defaults to `https://releases.evumi.dev/berth`, backed by the dedicated public-only
  `berth-releases` R2 bucket. Every 6 h, 30 s after startup, and on demand (at most
  once per 30 s), the panel reads `latest.json`; prerelease opt-in also reads `next.json`
  and selects the newer semver. No npm or GitHub request or credential is needed.
  Schema-1 manifests contain `tag_name`, `prerelease`, `published_at` and an allowlist of
  asset names/sizes.
  Channel `assets` retain the original R2 updater allowlist so older panels can upgrade.
  Optional components (WAF/Moe) remain in the full immutable `<tag>/release.json` and signed
  checksums; their managers read that versioned manifest. Invalid metadata reports
  `invalid_manifest`, separately from network failures. Channel metadata also carries optional
  `body` (Markdown) and `html_url` (HTTPS display link), copied from the published GitHub
  Release during publication. The panel reads them from R2 only and retains the latest
  channel notes after an upgrade. Notes never select artifact download URLs; versioned
  manifests and signed assets remain immutable when channel notes are refreshed.
  Download paths are derived locally as `<root>/<tag>/<asset>`; metadata cannot redirect
  downloads to another host. HTTPS and same-origin redirects
  are required, with no cookies or authorization. Incomplete manifests show publishing;
  malformed/unreachable sources show errors, with no silent GitHub fallback.
  Existing signature, checksum, explicit unsigned consent, rollback and agent rollout
  behavior remains in force. Agents receive the verified binaries from the panel over
  the existing `/downloads/` flow, not separate R2 credentials.
- **Publishing**: GitHub Release assets are mirrored by an explicit allowlist only
  (both architectures' archives, panel/agent binaries, installer, SHA256SUMS and optional
  minisign signature). Source, logs, credentials and arbitrary build files are excluded.
  The publisher validates checksums, uploads immutable version paths, verifies public
  downloads, then publishes `<tag>/release.json` and finally the no-store channel manifest.
  It refuses changed bytes at existing version paths and never moves a channel backward.
  Release and backfill workflows share one publication concurrency group. See
  `docs/R2-RELEASES.md` for configuration and recovery.
- **Credential retirement**: all online checks and downloads use the public release root.
  Empty configuration also selects R2. The npm/GitHub provider, upgrade token/App API,
  UI controls and CLI commands have been removed. Migration 0050 clears stored update
  credentials; project deployment GitHub connections are unrelated and remain available.
  Errors back off 15 min, 30 min, ... up to the check interval; development builds never
  offer an update.
- **Download reliability**: asset transfers use a two-hour budget per asset instead of the
  metadata client's total timeout. A 90-second no-data deadline detects stalled connections.
  Up to four attempts reconnect to R2 and resume with `Range`; an ignored range
  safely truncates/restarts the destination, and an invalid range is refused. Resume is scoped
  to one running upgrade, not persisted across restarts. The update status exposes asset name,
  bytes/total, average bytes/s and connection attempt, without credentials or signed URLs.
  Size caps, minisign verification and SHA-256 verification remain mandatory.
- **Signing**: the release workflow signs `SHA256SUMS` with minisign (`tools/release-sign`,
  secret `MINISIGN_SECRET_KEY`, prehashed Ed25519) into `SHA256SUMS.minisig`; the panel embeds
  the public key (`updates.ReleasePublicKey`, key id `A0CDA3D514D9BD8E`) and verifies it before
  it trusts any checksum (pure-Go `github.com/jedisct1/go-minisign`, MIT). A bad signature is a
  hard failure. A release without one (v0.0.1, or a workflow run without the secret, which
  warns) is installed only when the admin confirms "unsigned" (`allow_unsigned`), never
  automatically. Rotating the key needs a release signed with the old key that ships the new
  public key.
- **Release checks**: main and manual runs validate without publishing. A single
  runner installs/tests/builds web and SDKs, runs root/CLI/Go SDK race and vet checks with
  Valkey/Bun integration, then builds the binaries. All intermediates remain local to the
  runner; no Actions artifact storage or build caches are required. Tag runs sign and
  publish only after validation, mirror the GitHub Release bytes to R2, and publish the
  same tested SDK tarballs to npm and GitHub Packages. Release/backfill jobs serialize
  R2 publication; private intermediates are never uploaded to the public bucket.

- **Panel upgrade** (`POST /updates/upgrade`, or automatically in the window): refused up front
  when the binary's directory is not writable by the panel's user. Steps:
  `downloading` (SHA256SUMS, the signature, the archive for the panel's GOARCH into
  `<data dir>/updates/<tag>/`) → `verifying` (signature, archive checksum, extract only the
  expected regular files with size caps, panel, both agents, and optional `berth-builder` binaries
  checked against the single-binary entries of SHA256SUMS, `berth-panel --version` must print the
  tag) → `backing_up`
  (`VACUUM INTO <data dir>/backups/pre-<tag>-<ts>.db`, newest 3 kept; master key and CA are
  files the new binary reuses as they are) → `installing` (the new agents and optional builders
  into the `/downloads/` directory: `--agent-binaries`, default `<data dir>/agent-binaries`; the
  replaced ones are kept in `updates/agents-prev/`, and rolling back to a pre-split archive
  removes stale builders) → `restarting`: `pending.json` is written,
  then the new panel is written next to the executable (symlinks resolved), fsynced and renamed
  over it, the old one kept as `<exe>.prev`. The panel then shuts down cleanly (HTTP drained,
  store closed) and exits with status 75 under a supervisor (`INVOCATION_ID`/`NOTIFY_SOCKET`
  from systemd, or `BERTH_SUPERVISED=1`; the unit needs `Restart=always`), else re-executes
  itself (`execve`). Apps keep running: only the panel UI/API is away for a few seconds.
- **Rollback** (`updates.Guard`, first thing in `main`): the new binary finds `pending.json`
  with `to` = its version and is on trial. It counts its starts; it is healthy once its own
  HTTP API answers (`/api/v1/setup`), which deletes `pending.json` and writes
  `last-result.json`. If `run` fails (a migration, a listener), it does not serve within 60 s,
  or it already had 3 starts without becoming healthy (crashes before the guard could act), it
  restores `<exe>.prev`, the database backup (removing the failed run's `-wal`/`-shm`) and the
  agent binaries, marks `pending.json` `rolled_back` and exits, so the supervisor starts the old
  panel, which records the failed result (shown in the UI; that version is not retried
  automatically). An old binary that starts with a `pending.json` for another version (the swap
  never happened) discards it and restores the agents. When that `pending.json` shows the new
  version had started and never became healthy (a rollback killed after the binary went back),
  the old panel also restores the database backup.
- **Agent rollout**: after a healthy panel upgrade (and on `POST /updates/agents`), the panel
  sends `UpdateAgent{version, sha256, url, builder_sha256, builder_url}` to connected agents whose
  Hello says `self_update` (field 21; `arch` field 20; `builder_version` field 450). The URLs are
  `<panel URL>/downloads/berth-agent-linux-<arch>` and (when staged)
  `<panel URL>/downloads/berth-builder-linux-<arch>`;
  the SHA-256 digests come over the mTLS stream, so downloads need no trust of their own (system
  roots plus the panel CA). The agent verifies each digest, runs `<new> version`, swaps
  `berth-builder` (if supplied) and `berth-agent` next to its executable (keeping `.prev`),
  answers ok and exits 75 a second later for systemd (`berth-agent.service` has `Restart=always`),
  or re-executes itself. When upgrading from a pre-split monolithic agent that ignored
  `builder_url`, the new split agent reconnects without a matching `builder_version`, and the
  rollout immediately sends one follow-up `UpdateAgent` for the same version that installs
  `berth-builder` in place without restarting `berth-agent` a second time. Forwarded connections
  are not the agent's: the dataplane keeps them across the restart, and the new agent re-executes
  it on the new binary, which hands them over (§11 "Dataplane process"; a target binary without
  the dataplane takes them back instead). Workers go in batches of 3,
  ingress nodes one at a time and last; a node counts as done when it reconnects on the new
  version and, for an ingress node, `RefreshNode` confirms its routes (after its Traefik was replaced, when the
  release pins a newer one: see the Traefik entry in §1). The rollout stops at the
  first failure. Nodes offline during the rollout are updated when they reconnect if automatic
  upgrades are on, else shown "pending". Agents without `self_update` are shown "manual" with a
  one-line command.
- **Version skew**: the panel supports agents one version older (the protocol only grows
  additively: new fields and new commands; an old agent answers "unknown command" to a new
  command and the panel keeps working with what its Hello reports). A newer agent with an older
  panel is not supported, which is why a rolled-back panel also restores the agent binaries it
  serves.
- **Automatic upgrades** (off by default): only signed releases, only inside the window
  (`HH:MM`–`HH:MM` UTC, default 03:00–05:00, may wrap midnight), never a version that already
  rolled back, and after a failure before the swap (download, backup, install) the same version
  is tried again no sooner than an hour later; audited with an empty actor.
- **Browser recovery**: the update page reloads its document when polling observes a changed
  running panel version, preserving the route, query and fragment. Missing lazy JS/CSS assets
  during navigation also trigger one reload per entry bundle per tab; a persistent failure
  offers manual document reload. Intent preloads and ordinary API errors do not reload the
  page. The guard uses session storage; if it is unavailable, recovery stays manual. HTML
  remains uncached while hashed assets are immutable.
- **Proven by**: `internal/selfupdate` (semver incl. prereleases, swap/restore, checksum, size
  cap), `internal/panel/updates` (HTTPS R2 fakes: channel selection, publishing, network backoff,
  credential isolation and off-origin redirect rejection; signature good/bad/missing/swapped sums; tampered archive;
  wrong `--version`; guard: healthy, rollback, too many starts, interrupted swap; full upgrade
  with backups pruned and rollback restoring binary, DB and agents; unwritable binary; auto
  window and unsigned refusal; rollout batches, one ingress at a time, stop on failure, routes
  must confirm, old agents), `internal/agent/selfupdate_test.go` (UpdateAgent end to end over
  the stream: bad digest, wrong version, bad URL, same version, swap and restart),
  `internal/panel/api/updates_test.go` (platform admin only, retired credential APIs return 404, validation, audit).

## 20. Project capabilities and Valkey

Opt-in platform capabilities per project, off by default: `cron`, `kv`, `queues`, `alarms`
(design and phases in `docs/PLATFORM-SERVICES.md`), and `analytics` (below). `kv`, `queues` and `alarms` share one
platform-managed Valkey per project. Packages: `internal/panel/capabilities` (switches, the
Valkey's lifecycle, environment users, the RunContainer wrapper, the KV browser),
`internal/panel/api/capabilities.go` and `platform.go`, `internal/agent/valkey` (RESP client,
`ValkeyExec`), `internal/agent/configsrv/kv.go` (KV proxy and `/v1/kv`) and the INPUT exception
in `internal/agent/eastwest/iptables.go`. API contract in API.md "Project capabilities and KV".

**Service analytics** (`internal/panel/analytics`, migration 0067; API in API.md "Service analytics (Evumi)") is a
capability with no Valkey. A service is tracked when it has an `analytics_bindings` row for its
production environment; members add services by hand on the project's analytics page, and only
public web services (`core.Service.IsWeb`: not a database or worker, no platform, a port, public)
can be added. One guard (`tracked`) fronts every service entry point, state, connect, the OAuth
callback, bind, unbind, reports and collection: a service that is untracked, not web, or in a
project with the capability off is `ErrNotFound`. A binding works only through its own
`connection_id`; there is no organization-wide fallback, so one service's authorization never
shows another service's sites, and only the site for the service's own data domain (its domain, an alias, or the domain without `www.`) is offered.
There is no discovery: a bound site Evumi reports as receiving data counts as already collecting
(collection `self`, no second tracker). The capability cannot be turned off while bindings exist
(`analytics_in_use`). Migration 0067 turned the capability on for projects that already had a bound
site, so existing analytics kept working, and dropped empty discovery-only bindings.

```
 app container (env E, bridge bth-…E)        node agent (any node)                  Valkey node
   redis://env-E:pw@<gw E>:7301/0 ──INPUT──▶ configsrv KV proxy on <gw E>:7301
                                             local addr → network → env E
                                             E's entry (SetConfig kv): backend ──TCP──▶ <backend ip>:<port>
                                                                                        valkey: project P's hidden
                                                                                        service, production env,
                                                                                        volume; ACL user env-E:
                                                                                        ~e:E:* &e:E:*
 panel ── ValkeyExec (mTLS) ───────────────────────────────────────────────────────────▶ agent on the Valkey node:
          ACL SETUSER/DELUSER/SAVE, INFO, SCAN/GET/SET/UNLINK      admin = default user, password from the
                                                                    container's own REDIS_PASSWORD
```

- **Store** (migration 0021, org-scoped, every method in the cross-tenant test):
  `project_capabilities` (one row per enabled capability), `project_valkeys` (the project's
  Valkey: its service id, status `provisioning | ready | failed | deleting`, error, maxmemory,
  the last `used_memory`), `valkey_users` (one per environment: user name and password sealed
  with the org DEK, `SealOrgSecret` purpose `valkey-user`, id = environment). Users cascade with
  the environment and the Valkey row; everything cascades with the project. Migration 0098 adds
  `project_valkeys.mode/home_region/regions` and `project_valkey_cells` (see "Regional Valkey
  cells").
  `services.platform` (`valkey`, else empty) marks the hidden service; set on insert, never
  updated. `ProjectValkeys` is the one platform-wide query (the reconcile loop).
- **The Valkey is a hidden database service** (`Platform: valkey`, `database_kind` redis, image
  `valkey/valkey:9.0.6-alpine`, BSD-3-Clause), so the orchestrator treats it like a Redis
  database: stateful single replica, recreate, one volume `data` pinned to its node, the Redis
  readiness probe (AUTH + PING with `REDIS_PASSWORD`, which the database credentials hook
  generates on the first deploy), the Redis backup path (`redis-cli --rdb`; the image has the
  symlink) when scheduled with a configured backup target, teardown. It is
  deployed in production only (previews skip platform services) and never appears in the
  service API: the API reads the store through a view (`api/platform.go`) in which platform
  services, their deployments, instances and variables do not exist (404, not listed, not
  counted in quotas). Its RunContainer gets the label `berth.platform=valkey` (from the
  capabilities wrapper, which sits inside the config wrapper), which `ValkeyExec` requires.
- **Start**: a constant script (`capabilities.startScript`; only the panel's maxmemory number is
  filled in) writes `user default on #<sha256 of REDIS_PASSWORD> ~* &* +@all` at the top of
  `/data/users.acl`, keeps the other users, and execs the image entrypoint with `valkey-server
  --appendonly yes --appendfsync everysec --databases 1 --maxmemory <N>mb --maxmemory-policy
  noeviction --aclfile /data/users.acl`. With an aclfile Valkey ignores `requirepass` (the
  default user would be `nopass`), hence the line. The ACL file is on the volume (`ACL SAVE`
  after every change), so users survive restarts. Container memory: maxmemory + max(64 MB,
  maxmemory/2), room for the copy-on-write of an AOF rewrite or a backup fork. maxmemory is the
  panel's `--kv-memory-mb` (default 64) when the Valkey is created.
  Direct KV writes (Redis clients, `/v1/kv`, and the panel KV browser) keep this `everysec`
  policy: their success reply is not an individual fsync acknowledgment. Queue and alarm
  mutations additionally wait for local AOF persistence (§22). With one member neither policy
  survives a lost Valkey node/volume.
- **Members**: owners choose 1, 3 or 5 members (`PUT .../capabilities/valkey/members`); the count
  is the hidden service's `Replicas`, so no column holds it. With more than one member
  `databases.Replicated` treats the Valkey like a Redis cluster: member 0 keeps the existing
  volume, the others copy the primary, the agent forwarders (§11 "Agent forwarder"; legacy:
  an HAProxy per node) follow `role:master`, and the
  failover path promotes a replica when the primary's node stays offline past the grace period.
  Odd counts let a primary cut off from its replicas stop accepting writes (write quorum).
  `databases.IsCluster` stays user-database-only (shared gateways, previews, org sharing).
  ACLs do not replicate, so environment users are applied to every running member; a new or
  rebuilt member gets them at the next reconcile pass (until then an environment user cannot
  log in on it, which only matters once it is promoted). Durable queue writes, the agents' and
  the panel's own, wait for `WAITAOF 1 <n>` with n the write quorum (local AOF plus a majority
  of the members) instead of `WAITAOF 1 0`; a timeout is a retryable error, not an
  acknowledgment. Every node gets the same KV/queue backend: the newest proxy on an online node. Going back to one member is refused: member 0's
  volume need not hold the primary's data any more.
- **Regional Valkey cells** (migration 0098; proposal `docs/proposals/regional-platform-services.md`,
  user-facing semantics in `docs/PLATFORM-SERVICES.md` §5): `project_valkeys.mode` is `single`
  (the default, and what every row that predates the migration is) or `regional`. In regional
  mode the project has one independent Valkey, a **cell**, per region in `project_valkeys.regions`
  (an ordered JSON list, home included; at most `--kv-max-regions`, default 4). The project's
  original Valkey is the **home cell** and stays the `project_valkeys` row (`home_region` is the
  region its node was in when the project went regional); every other cell is a
  `project_valkey_cells` row (project, region, service, status, error, memory, `used_memory`)
  with its own hidden Valkey service created with `deployment_regions = [region]`, so the
  scheduler places every member on a node of that region (`scheduler.WithRegions`). A cell has
  1, 3 or 5 members exactly like the home one (`SetMembers` takes a region), and cells never
  replicate. Alarms live on the home cell only (their per-key overwrite needs one store).
  `capabilities.cell` projects the project's row onto a cell (service, status, error, memory,
  usage are the cell's), so `target`, the readiness probe, `applyUsers`, backups and the reconcile
  work on a cell unchanged; status writes go through `setStatus`, which picks the right table.
  Each cell has its own admin password (generated on its first deploy, like any Redis) and its
  own backup schedule and backup objects (the service id is in the key); the **environments'
  ACL users are not per cell**: `valkey_users` stays one row per environment, the same user and
  password are applied to every cell (`applyUsers`, and `applyNewUser` when a user is created
  while cells run), except that the shared preview scope's user is applied to the home cell only
  (previews use the home cell: they never multiply the cell count). The applied-users
  fingerprint is kept per cell (`project` for home, `project/region` for the others). The
  reconcile gives each cell its own time budget, so one cell's trouble (no healthy instance, an
  unreachable node) marks only that cell `failed` and never holds up another.
  `PUT .../capabilities/valkey/mode` (`Manager.SetMode`, asynchronous, one project lock):
  `single → regional` needs the home cell `ready` and its node's region label inside the list
  (data does not move), checks each new region has an online worker, then creates each new cell
  (service, row, disabled backup schedule, queued production deployment) in one transaction; the
  same call again retries failed cells, a longer list adds cells, a shorter one marks the dropped
  cells `deleting` (project-name confirmation: their data is deleted). `regional → single` flips
  the mode first and pushes the project to the agents (so they use the home backend), then tears
  the cells down in the background (`Teardown.DeleteService`, durable removals), then deletes
  their rows. Turning the last Valkey-backed capability off tears the cells down before the home
  service, so no cell service is ever orphaned by the cascade. The KV browser and `ValkeyExec`
  take a cell: `kvTarget`/`valkeyIn` resolve a region to a cell and its primary.
  **Per-node push (work package 2).** `config.Syncer.entry(ctx, org, env, node)` builds an entry
  for one node (`config.Node`: id, region label, and whether its agent reported
  `Hello.regional_cells`); the D2 per-node backend (`EnvD2On`) goes through the same step, there is
  no second per-node path. For an agent with `regional_cells` the syncer asks
  `capabilities.Manager.EnvKVOn`/`EnvQueuesOn` (`config.NodeKVSource`/`NodeQueuesSource`), which
  take `CellRoutes(org, project).Pick(nodeRegion)` (a preview always the home cell: its ACL user
  exists there only) and fill `EnvKV.cell_region`, `read_backend`, `read_members` and
  `EnvQueues.cell_region`, `cells` (the ready cells in the project's region order, `home` marked).
  `cell_region` is empty while the project is `single`. Older agents keep `EnvKV`/`EnvQueues`,
  the home cell, and none of the new fields. The fingerprint of an entry carries the node's region
  and a hash of the per-node KV entry, so a node relabelled to another region, a cell that comes up
  or goes away, or a new read member pushes that node (only). A node's region `PATCH` calls
  `Syncer.NodeRelabeled`: the relabeled node first, then every other connected node, are synced
  at once, and the fingerprints decide who gets a message (the cell, the read member order and a
  queue's consumer regions can all change with a label); everything else waits for the
  one-minute resync. The agents' `Hello` sets
  `regional_cells`, and `agentsrv.Registry.SupportsRegionalCells` exposes it (the capabilities
  wrapper only adds `BERTH_KV_READ_URL` for such nodes).
  **KV read endpoint.** `BERTH_KV_READ_URL` (`redis://env-<env>:<pw>@kv-read.berth.invalid:6379/0`,
  `kv_read_gateway: true`; the agent rewrites the host to `<gateway>:<--kv-read-port>`, default
  7302, `off` disables, and drops the variable when it does not serve one) is a second TCP
  listener per gateway, next to the KV proxy and with the same connection cap, rate and ACL
  user. A new connection is forwarded, unparsed, to the first of `EnvKV.read_members` (nearest
  first: a member on the node, then its region, then the project's region order, ties by address
  so a failover does not reorder them) that answers a 3 s dial; a member that failed is skipped for
  5 s. No ROLE probe and no master tracking: the member may be a replica (it refuses writes
  itself, `READONLY`) or the primary (it does not: the endpoint is read-only by convention) and
  the data may lag. Loopback members of other nodes are skipped. Connections end when the entry's
  cell, backend or read member set changes (a reordering alone changes nothing). The port is one
  more `BERTH-ISO-IN` opening on the container's own gateway (`RuleInput.KVReadPort`), and is
  reserved against database external ports. `ConfigStatus.kv_read_port` reports it.
  **Queue cells (work package 3).** `qEntry` holds the node's own cell (the top-level fields) and
  `cells`; each cell has its own master tracker (`q|<env>` for the own cell, `q|<env>|<region>`
  for the others) and connection pool entries. The dispatcher claims and ticks from the node's own
  cell only, except the alarm queue, which always uses the home cell (`execFor`): an alarm is one
  per key, so it lives in the home cell, and a consumer in any region receives it from there. A
  send's `region` (and a pull's) must be in `cells`, else 400 `invalid_region`: a tenant never
  supplies an address. A lease taken from another cell is returned as `<region>@<lease>` so `ack`
  finds its cell; leases of the own cell are bare as before. `spill: true` (a send option; no
  region named, at least two cells) stores the message in the next cell in the panel's order when
  the own cell fails with anything but quota or `queue_full`; the answer says `spilled_from`.
  Quota (`--queue-messages-per-day`), the `maxmemory` limit, dedup ids, delayed messages, the DLQ
  and stats are all properties of the cell the message is in. The panel's management routes
  take `?region=` (`valkeyIn(ctx, sc, region)`; the alarm queue ignores it), the queue view adds
  `cells` (per-cell stats and, for a push queue, whether a consumer instance runs on a node that
  uses that cell) and `warnings`.
  **Routing to consumers** (migration 0099, `queues.route_to_consumers`). For a queue that sets
  it, `EnvQueuesOn` fills `QueueDef.route_to_consumers` and `consumer_regions`: the cells (in the
  `cells` order) that have a consumer, the same for every node of the environment. A push queue's
  come from the healthy instances of its consumer service placed by the cell their node uses
  (`serviceCells`, which the queue view's `has_consumer` shares); a pull queue's from a marker the
  agent writes on every pull (`<queue>:pulled`, a plain key with a 5 minute TTL, refreshed at most
  every 30 s per queue and cell; `queues.MarkPulled`/`PulledRecently`) that the panel reads in
  each cell when it builds the entry (a cell that does not answer keeps its last answer). The
  agent decides on every send without `region` (`qEntry.sendCell`): its own cell when it is
  listed or nothing is, else the first cell of `cells` that is. The list is part of the entry's
  fingerprint, so a change reaches the agents with the next push. Previews, which have one cell,
  and the alarm queue never route.
- **Environment users**: `env-<env id>`, a random 32-character password, rules `reset on
  #<sha256> ~e:<env>:* resetchannels &e:<env>:* +@all -@admin -@dangerous -keys -scan -randomkey
  -dbsize -pubsub -function -script|flush -script|kill -acl -config -debug -shutdown -module
  -flushall -flushdb -swapdb -monitor -memory|doctor -memory|stats -memory|malloc-stats
  -memory|purge -client|list -client|kill`. Checked against valkey 9.0.6: key patterns do not
  filter `SCAN`, `RANDOMKEY` or `DBSIZE` (they would list other environments' key names), and
  there is no per-database ACL, hence those denials and one database. Only the SHA-256 travels
  to Valkey. A user is created on first use (an instance starting in the environment, the agent
  push, the Valkey becoming ready) and applied at once when the Valkey runs; the reconcile
  (every 30 s) re-applies when the set of users or the container changed (a new preview, a
  recreate), and revokes legacy closed-preview users with `ACL DELUSER`. Legacy key data and
  credential rows remain for recovery; canonical preview ACL/data survive runtime removal.
- **Lifecycle**: turning on the first of kv/queues/alarms creates the service, the row
  (`provisioning`) and a queued production deployment in one transaction and kicks the
  orchestrator. `deploy.Hooks.Finished` (chained after notifications): live → apply all users,
  `ready`, push every environment of the project to the agents; failed → `failed` with the
  (redacted) reason. The reconcile also marks `failed` a provisioning Valkey with no deployment
  left (cancelled), records `used_memory`, and finishes `deleting` rows (a crash mid-delete).
  It checks `INFO persistence`; disabled AOF or failed AOF writes mark the Valkey `failed`
  with a safe reason. This health snapshot does not replace each queue write's AOF wait.
  Turning one on while `failed` queues a new deployment. Turning off the last needs the project
  name; the row goes to `deleting`, `Teardown.DeleteService` removes containers and the volume
  (durable removals, §17), then the row and its users go and the agents are told. A project
  delete tears the hidden service down with the others and the rows cascade. One lock per
  project serializes switches, the hook and the reconcile.
- **Apps** (kv on): the capabilities wrapper adds `BERTH_KV_URL`
  (`redis://env-<env>:<pw>@kv.berth.invalid:6379/0`), `BERTH_KV_PREFIX` (`e:<env>:`, a system
  variable, not redacted), `kv_gateway: true` and the password to `redact`. The agent rewrites
  the host to `<gateway>:<--kv-port>` when its KV proxy listens on the container's network; on
  nodes that serve the read endpoint (see "Regional Valkey cells") it also adds
  `BERTH_KV_READ_URL` and `kv_read_gateway`.
  Turning kv off (queues still on) stops the injection and removes the kv entry from the agents,
  which closes the environment's proxied connections; running containers keep the variable until
  they are redeployed.
- **Agent** (`configsrv`, `--kv-port`, default 7301, `off` disables; needs the config
  listener): a TCP listener on every gateway next to the config listener, same lifecycle. A
  connection is forwarded, unparsed, to the backend of the environment its bridge belongs to,
  taken from the environment's config entry (`SetConfig` `EnvConfig.kv`: backend `ip:port` of
  the Valkey's serving instance, user, password, prefix; validated, memory only). No entry, no
  backend yet, or more than 512 open connections for the environment: closed at once. A changed
  or removed entry closes the environment's proxied connections. `/v1/kv/{key}` on the config
  listener reads and writes `prefix+key` as the environment's user (the config token, the same
  rate limit). The config Syncer includes the kv entry in the entry's fingerprint, so a new
  backend (a recreate on another node) reaches every agent at once on ready and otherwise within
  the minute. The port is reserved against database external ports (agent and panel). Which
  backend the entry holds is chosen per node (see "Regional Valkey cells").
- **Isolation**: the only new opening is `BERTH-ISO-IN: -i <bridge> -d <its gateway> -p tcp
  --dport <kv port> -j RETURN`, exactly like the config port. The proxy is a host process, so
  its dial to another node's backend address goes over the mesh like the east-west proxies';
  user containers still reach no backend address. A container reaches only its own project's
  Valkey (bridge → environment → project), and inside it only its environment's keys (ACL); a
  preview is only ever given its own password.
- **`ValkeyExec`** (panel → agent): the agent accepts only a running managed container with
  `berth.platform=valkey`, dials its backend binding (a specific host IP, never an external
  binding), authenticates as the default user with the container's own `REDIS_PASSWORD` (never
  in the command), runs at most 1024 commands as one pipeline, bounds replies (3 MB in total)
  and redacts the password from errors. Results are cached by request id like every command;
  the KV browser caps values at 1 MiB.
- **Proven by**: `internal/panel/store/sqlite/capabilities_test.go` (CRUD, CAS, cascades,
  cross-tenant cases), `internal/panel/capabilities` (provisioning, one shared Valkey, users and
  their rules, env injection, the label, kv off with queues on, previews created and closed, a
  recreate on another node, confirm, teardown, failed and retry, interrupted provisioning, KV
  browser prefixes), `internal/panel/api/capabilities_test.go` (shape, validation, the hidden
  service in every route, variables, confirm, audit, viewer, CSRF), `internal/panel/config/kv_test.go`,
  `internal/agent/valkey` (RESP framing and limits, target selection),
  `internal/agent/configsrv/kv_test.go` (proxy per bridge, closed on kv off, entry validation,
  `/v1/kv`), `internal/agent/eastwest` (`TestRenderKVException`),
  `internal/agent/configserver_test.go` (`TestDispatcherKVURL`), and the `//go:build docker`
  `internal/panel/capabilities/valkey_docker_test.go` (dind, real binaries and image:
  provisioning, the production app writes and reads through the proxy, the preview's NOPERM on
  production's keys and on dangerous commands, `/v1/kv`, the KV API, OOM at maxmemory, confirm,
  disable and project delete removing the container, the volume and the users).

## 21. Cron

Scheduled jobs per project (docs/PLATFORM-SERVICES.md §2), behind the `cron` capability (§20; it
needs no Valkey). Packages: `internal/cronexpr` (5-field parser, `Next`/`Prev`, UTC),
`internal/berthjson` (berth.json / vercel.json, shared by agent and panel),
`internal/panel/cron` (definitions, scheduler, runs, platform secrets, the RunContainer/RunJob
wrapper), `internal/panel/deploy/jobs.go` (predeploy, the job container template, job
removals), `internal/panel/api/cron.go`, `internal/agent/jobs.go` + `internal/agent/docker/job.go`
(RunJob, CancelJob, job removal), `internal/agent/invoke.go` (InvokeHTTP),
`internal/agent/build/berthjson.go` (reading the files after the clone). API contract in API.md
"Cron".

- **Store** (migration 0022, org-scoped, every method in the cross-tenant test): `cron_jobs`
  (definition; `environment_id` identifies production or the canonical preview scope for
  both UI and file jobs; unique per (service, scope, name, UI/file source)), `cron_runs` (+ `cron_run_logs`, the last 256 KB of output),
  `cron_cursors` (the last schedule slot handled per (job, environment)),
  `deployment_job_configs` (the parsed berth.json/vercel.json of a deployment),
  `env_platform_secrets` (`BERTH_SIGNING_SECRET`, `CRON_SECRET`, sealed with the org DEK,
  purpose `platform-secret`, id `<env>/<name>`). Jobs cascade with their service, runs with
  their job and environment. Retention per (job, environment): the newest 50 runs, plus all
  queued/running/recovering and `result_unknown` records. Unknown outcomes remain terminal;
  their metadata survives beyond the history page until the owning job/environment is deleted,
  preserving the original cleanup identity. Repeated unknown outcomes therefore grow metadata
  storage. Logs still follow the newest-20/7-day limit (`logs_pruned`), pruned on every new run
  and hourly. It lives in `berth.db` (not a separate `jobs.db`): a run writes a handful
  of rows, far below the write rate the deployment log already has. The cleanup queue (§17)
  gains the kind `job` (its `instance_id` is the run id). Migration 0031 adds `recovering` and
  `result_unknown`, plus `execution_kind`, `deployment_id`, `timeout_seconds` and
  `cancel_requested`. Before dispatch, the run fixes its kind, node, deployment and timeout;
  org-scoped compare-and-swap updates cannot move that identity or clear a requested cancel.
- **Definitions follow deployments.** A build's agent reads `berth.json`, else `vercel.json`,
  from the build directory (subdir, else repository root; regular files of at most 64 KB, no
  symlinks), validates it (an invalid file fails the build) and returns the raw bytes in
  `BuildResult` (`files_checked` tells a new agent without files from an older agent). The panel
  parses them again and stores the config with the deployment; a rollback, or a failover that
  reuses the live image, copies the config of the deployment it restores. When a deployment
  goes **live** (`deploy.Hooks.Finished`), `SyncFileCronJobs` makes the file jobs of (service,
  capability scope) equal to the latest declared crons (same name keeps the id, runs and cursor; a changed
  schedule resets the cursor). A deployment that declared nothing (image sources, older agents)
  leaves them. UI jobs are independent of deployments. File jobs are read-only in the API (409
  `read_only`).
- **Scheduler** (`cron.Manager.Run`, one goroutine): each new minute it evaluates every
  (job, scope) pair of every project with jobs. UI and file definitions belong to production
  or shared preview. Preview jobs choose the active environment with the newest live service deployment (ID breaks ties);
  the shared cursor and unfinished-run check prevent per-PR fanout and replay on target changes.
  For a pair, the cursor (or the job's last change, at most the previous minute)
  gives `next = Next(cursor)`; when `next <= slot` the slot is due: a pair that cannot run
  (`paused_reason`: capability off, job disabled, no live deployment, sleeping or pending
  preview, a stateful service with volumes for command jobs, no port for HTTP jobs) only moves
  its cursor; otherwise a run is created (`queued`), or `skipped` when an earlier run of the
  pair is still queued, running or recovering, and the cursor moves to the slot in the same
  transaction.
  Slots missed while the panel was down yield one run (`trigger: catchup`, `scheduled_at` the
  latest missed slot). Because paused pairs keep their cursor current, turning cron back on or
  waking a preview never catches up. A schedule change or re-enabling a job forgets its cursors.
- **Dispatch and recovery**: queued runs, oldest first, at most 3 active per project
  (`MaxConcurrent`, running and recovering both count), on every new run, at a run's end and
  every 5 s. Queued runs survive a panel restart. A dispatched command becomes `recovering`
  after restart or an unconfirmed reply; the panel polls `InspectJob` on its recorded node
  and finishes from the retained result. Offline nodes and transient query failures stay
  `recovering`. An explicit unknown result, unsupported recovery protocol, or missing original
  execution identity ends as `result_unknown`: effects may have occurred. Recovery never
  sends another `RunJob`, changes the target to a newer deployment, or grants a new deadline.
  Cron has no automatic execution retries; a new manual run is a separate execution.
- **Command runs** (`deploy.Orchestrator.JobContainer`): the container is built exactly like an
  instance of the service's live deployment in that environment (image, `secrets.Resolve`
  variables plus system variables, resources, `runsc` when the node has it, the environment
  network, the registry credential only for an image this service built) with no instance id,
  port, aliases, volumes or external ports, on the node of a healthy instance of that
  deployment (it has the image, the network and the east-west proxies). The RunJob passes
  through the same agent wrappers as RunContainer (config URL and token, KV URL, the cron
  secrets, east-west sync before start). The agent names the container `berth-job-<run>`,
  labels it `berth.job=<run>` (never `berth.instance`: it is not an instance, not routed, not
  reconciled as one), restart policy no, streams its output as `LogChunk{kind: JOB}` redacted
  like StreamLogs plus the request's values (rule 5), capped at the first 5000 lines / 1 MB
  plus the last 200 lines, and stops it after the timeout (SIGTERM, SIGKILL after 10 s).
  Cron sets `RunJob.recoverable=true`: the agent persists acceptance before container creation,
  its container id before start, and its result before acknowledging completion. Receipts
  contain the org/run, container id, original deadline and cancellation/result state, with no
  command, environment, credentials or logs. Files and directory entries are fsynced; a
  repeated run id never starts another execution, even after agent restart. The container and
  result remain until panel cleanup. The agent's watchdog enforces the original deadline while
  the panel is offline; if the agent itself is stopped, an overdue container is stopped only
  after the agent restarts. Logs from a disconnected or previous agent process are not replayed:
  extra redaction values are intentionally memory-only. The panel redacts received lines again
  before storing them. A stateful service with volumes never runs command jobs (the single-copy
  invariant of §3): the API refuses them (422) and the
  scheduler pauses them.
- **HTTP runs**: a healthy routed instance of the live deployment; the panel sends `InvokeHTTP`
  to that instance's node with its backend address. The agent refuses any address that is not
  the published backend binding of a running managed container on that node (re-read from
  Docker on every call), so the command cannot reach other hosts; GET/POST only, no redirects,
  no proxy, body of at most 1 MiB, timeout of at most 15 min, the first 4 KB of the answer
  redacted (credential headers and the container's secrets). Signature `Berth-Signature:
  t=<unix>,v1=<hex HMAC-SHA256(BERTH_SIGNING_SECRET, "<t>.<body>")>`; a POST carries the
  Cloudflare Cron Trigger body `{cron, scheduledTime, name}`; vercel.json jobs GET with
  `Authorization: Bearer <CRON_SECRET>` (the service's own `CRON_SECRET` variable when set). 2xx
  is success; a known non-2xx response fails. A lost response, timeout without an HTTP status,
  or panel restart after dispatch ends as `result_unknown`; cancellation cannot undo an
  accepted handler request. HTTP runs are never automatically replayed, including by the
  agent connection registry after a stream failure. While all eligible agents are disconnected,
  queued runs remain unstarted until the dispatcher observes a connection; persisted healthy
  instances alone do not prove readiness after a panel restart. A connected replica is preferred.
  This readiness check is not a delivery receipt: a disconnect racing with dispatch still
  leaves an unknown outcome and must not authorize a retry.
- **Platform variables**: while cron is on, `cron.AgentsWrapper` adds `BERTH_SIGNING_SECRET` and
  `CRON_SECRET` (unless the service sets its own) to every container of the project's user
  services (RunContainer and RunJob), redacted. Created per environment on first use.
- **Predeploy** (`berth.json` `predeploy`, argv): after the image is resolved and the
  deployment is `starting`, before any new instance starts, the orchestrator places one node
  (like an instance), prepares it (network, pull) and runs the command as a RunJob of the new
  image (run id `pre_...`, timeout 30 min); its output goes into the deployment log prefixed
  `[predeploy] `. A non-zero exit, a timeout or a refused job fails the deployment and the old
  version keeps serving untouched. Stateful services with volumes cannot have one. A wake from
  scale to zero starts what already went live, so it runs the command again only when someone set
  or deleted a variable that reaches the service since, or when the panel restarted in between
  (what the command last ran with is kept in memory); resuming a paused service runs it.
- **Teardown and leftovers**: a cancel (API, a deleted service via `Hooks.ServiceDeleting`, a
  closed or sleeping preview noticed by the run's 15 s watch) persists `cancel_requested` and
  sends `CancelJob{run_id, org_id}` to the original node. Recovery repeats a pending cancel;
  an offline node is not proof that the container stopped. After a confirmed terminal result
  commits, the panel queues `RemoveContainer{job_run_id, org_id}`; a lost reply alone does not
  authorize immediate cleanup. Every Hello includes each job's org. The panel preserves
  unfinished executions on their recorded node even before its in-memory observers start,
  and cleans orphaned or finished leftovers outside active predeploys. Deleting the owning
  job/environment also permits cleanup. Preview data reclamation explicitly enumerates every
  retained run in the org/environment, including old migrated runs without `execution_kind`
  and terminal unknown outcomes beyond the history page. It cancels queued work and removes
  original org/node/run containers without waiting for another Hello; an unconfirmed removal
  keeps the preview `archiving` for retry. Active, sleeping and pending previews cannot invoke
  this cleanup. Removing evidence does not change an unknown outcome into success or failure.
  The agent persists a removal tombstone before removing
  the container, and retains it permanently to reject delayed deliveries; these files grow
  with the total run count and currently have no compaction or retention policy. Do not prune
  them as if they were logs. A job container on a deleted environment's network keeps the
  network until it is gone (the network removal retries).
- **Proven by**: `internal/cronexpr`, `internal/berthjson`,
  `internal/panel/store/sqlite/cron_test.go` (CRUD, sync, pruning, log cap, CAS, cascades,
  cross-tenant cases), `internal/panel/cron/cron_test.go` (fires once per slot, skip while
  running, one catch-up, no catch-up after a pause, redacted logs, exit codes, cancel,
  concurrency, signed HTTP and the CF body, vercel.json auth, stateful refusal, validation and
  quota, file jobs follow live deployments, Hello cleanup, restart recovery, secret
  injection), `internal/panel/deploy/jobs_test.go` (predeploy failure keeps the old version,
  redacted predeploy log, invalid berth.json fails the build, rollback restores the jobs, job
  container template, queued job removal), `internal/panel/api/cron_test.go`, the agent's
  `jobs_test.go`, `docker/job_test.go` and `build/berthjson_test.go`, the `//go:build docker`
  `internal/agent/jobs_docker_test.go`, and the dind run of the whole flow. Recovery coverage:
  `cron/recovery_test.go`, `store/sqlite/cron_recovery_test.go`,
  `agent/docker/job_recovery_test.go` and `cron/cron_docker_test.go` (panel restart with the
  same container and one side effect).
## 22. Queues and alarms

Per project, opt-in (`queues`, `alarms`; §20), used like Cloudflare Queues and Durable Object
alarms. Packages: `internal/queues` (the engine: key layout, Lua scripts, sealed payloads,
input validation, the retry schedule; shared by panel and agent, no I/O of its own),
`internal/signing` (Berth-Signature, shared with Cron), `internal/agent/configsrv/queues.go`
(`/v1/queues`, `/v1/alarms`) and `dispatch.go` (the push dispatcher), `internal/agent/invoke`
(the HTTP requests to instances), `internal/panel/capabilities/queues.go` and `queuemgmt.go`
(definitions, secrets, the agent entry, the management API), `internal/panel/api/queues.go`.
Contract in API.md "Queues and alarms"; design in PLATFORM-SERVICES.md §3.

```
 producer container (env E)                   agent on any node hosting E
   POST $BERTH_CONFIG_URL/v1/queues/q/messages ─▶ configsrv: bridge → E, token, E's entry
                                                   (SetConfig EnvConfig.queues: user, key,
                                                   secret, definitions) ── EVAL publish ──▶ Valkey
                                                                         (as env-E, e:E:q:q:*)
 consumer container (env E, node N)           agent on N: dispatcher
   POST <path>  ◀── batch, Berth-Signature ──── claim (EVAL) when q's consumer runs on N;
   2xx {acks, retries, retryAll} ──────────────▶ ack / retry / DLQ (EVAL)
 panel: definitions (berth.db), secrets, management API ── ValkeyExec (admin) ──▶ Valkey
```

- **Where the dispatcher runs: on every agent, for the consumers on its own node.** An agent
  already caches every environment that has instances on its node (§18) and reaches the
  project's Valkey as that environment's ACL user (§20). For a push queue whose consumer service
  has running containers on the node (Docker labels `berth.env`/`berth.service`, their backend
  bindings), the agent claims batches and POSTs them to those containers directly: no hop
  through the panel or the mesh, and it keeps going while the panel is down (the cache is in
  memory; an agent restarted while the panel is down waits for the full sync, like config).
  Several nodes running the same consumer share the queue through atomic claims; the queue's
  `concurrency` (batches in flight) is a limit on its in-flight set, across nodes. Each environment's queues are
  polled apart from the others', so a Valkey that answers slowly delays only its own deliveries. A sleeping
  preview has no running containers, so nothing is claimed and messages wait (it is not woken).
  Every agent also ticks the queues it caches every 5 s, so delays, alarms and expired leases
  move on wherever nothing consumes. The panel does no delivery and holds no loop for queues.
- **State in Valkey** (`internal/queues` package comment): per queue `ready` (stream; entries
  carry the message id and the queued time), `delayed` (zset by due time: delays, backoff,
  alarms), `inflight` (zset by deadline: a pull's visibility, or a push delivery's timeout plus
  30 s), `dlq` (zset), one hash per message (sealed payload, attempts, times, last status and
  error), dedup keys (24 h), a delivery log (list, newest 200) and per-minute counters (2 h).
  Every transition is one Lua script (`EVAL`, flagged `allow-oom` where it only moves or removes
  messages, so a full Valkey can still drain), with times passed in by the caller. A stream
  consumer group is not used: the in-flight zset gives per-message deadlines, which both pull
  visibility and cross-node concurrency need; a claim moves entries out of the stream
  (`XRANGE` + `XDEL`), and recovery is the same `ZRANGEBYSCORE` for a crashed agent and an
  expired pull lease. Messages expire with the queue's retention (a message older than it is
  dropped even mid-retry); the stream is trimmed with `XADD MINID`.
- **Local durability** (`internal/queues/durability.go`): mutation scripts (publish/batch,
  claim, settle, retry, alarm changes and maintenance) are followed by `WAITAOF 1 0 5000`
  outside Lua/MULTI, on the same RESP connection. The connection must not reconnect or retry
  the pipeline; success requires an acknowledgment that the local AOF was fsynced. A batch
  waits once after its scripts; input validation precedes all writes, but the scripts are not
  one transaction, so a failed batch can have partially applied. A missing/insufficient
  acknowledgment, transport failure or disabled
  AOF returns `durability_unknown` and is not transparently retried. This confirms one local
  disk under its fsync guarantees, with zero required replicas; it does not protect against
  node/volume loss or make consumer side effects exactly once. Cached agents enforce the same
  wait while the panel is offline. Direct KV remains on the `everysec` policy (§20).
- **Semantics**: at-least-once, no ordering. Attempts count at the claim; a non-2xx answer, a
  timeout or a reset retries the batch with the backoff (10 s doubling, capped at 1 h, computed
  in Lua and in Go alike); after `max_attempts` the message goes to the DLQ. A 2xx answer may
  carry `{acks, retries, ackAll, retryAll}`: explicit entries first, then `retryAll`, else
  implicit ack; with `failed` the retried messages count as failures. A connection that cannot be opened (no listener yet, a stopping container) is
  not an attempt: the batch is released and tried again 5 s later. Pull leases are
  `<message id>.<attempt>`, so a late ack after the visibility timeout does nothing.
  `dedup_id` is per queue for 24 h. A retry uses the same id for each logical message, returns
  the original message id, and preserves the original dedup expiry; rewriting that marker
  makes the retry connection's AOF wait cover the original publication too. Unknown durability
  is HTTP 503 with `x-should-retry: false` (including Cloudflare compatibility), so clients must
  explicitly reconcile or retry sends with stable dedup ids. Consumers still need idempotent
  effects. A partial batch waits up to `max_batch_timeout`.
- **Alarms** are the environment's internal queue `_alarms` (queue names cannot start with
  `_`): an alarm is a delayed message with its key (`al:<key>` points at the pending message;
  setting it again deletes the pending one), delivered one per request to the alarm target (the
  `_alarms` row in `queues`: a service and a path), retried 6 times from 2 s, then kept in its
  DLQ. Without a target due alarms wait.
- **Store** (migration 0023, org-scoped, every method in the cross-tenant test): `queues` (per
  capability scope; `consumer_service_id` set to NULL and its binding removed when a service
  is deleted). Preview definitions start empty and survive PR closure. `bindings` supports
  multiple application IDs, injected as `BERTH_QUEUE_BINDINGS`; this is an injection convenience,
  not an ACL. One push consumer remains configured per queue; pull consumers compete, not broadcast. The message key is Cron's `env_platform_secrets` (0022) row
  `QUEUE_MESSAGE_KEY` (0023 rebuilds the table to allow the name), made and read through
  `internal/panel/envsecrets` like `BERTH_SIGNING_SECRET` and `CRON_SECRET`. Quota: 20
  queues per environment (the alarm target not counted); messages and alarms per environment and
  UTC day (`--queue-messages-per-day`, default 100,000, counted in Valkey); the project's Valkey
  `maxmemory` (`noeviction`: 507 `queue_full`).
- **Encryption**: payloads are AES-256-GCM sealed with the environment's message key (a random
  key sealed with the org DEK), AAD = org, project, environment, queue, message id, so a
  ciphertext moved to another key does not open, and Valkey (and its backups) hold only
  ciphertext. The agent gets the environment's key, not the org DEK, over the mTLS stream with
  the rest of the entry (memory only).
- **Signing**: one `BERTH_SIGNING_SECRET` per environment for cron, queues and alarms (64 hex
  characters, `internal/panel/envsecrets`), added to new containers by `envsecrets.Inject` (called
  from `cron.AgentsWrapper`) when any of the three is on, redacted from logs; `Berth-Signature: t=<unix>,v1=<hex HMAC-SHA256(secret, t "." body)>`. The SDKs and
  `internal/signing` are tested against the same vectors (`sdk/testdata/signature-vectors.json`).
- **Why not InvokeHTTP**: Cron's `InvokeHTTP` is a panel→agent command; queue deliveries start
  on the agent itself, so the dispatcher calls `internal/agent/invoke` directly (no redirects, no
  proxy, keep-alive pool, a refused connection told apart so it costs no attempt, 1 MiB of answer
  read for the settle protocol). Signing is shared: `internal/signing` (Cron's `Sign` moved there).
- **Cloudflare Queues REST compatibility** (API.md "Cloudflare Queues compatibility",
  "API tokens"): `internal/queues/cfcompat` serves Cloudflare's message endpoints
  (`/client/v4/accounts/{account}/queues/{queue}/messages[/batch|/pull|/ack]`, the
  `{success, errors, messages, result}` envelope, Cloudflare's error codes) on top of the
  engine; a `Resolver` authenticates and finds the queue, the handler does the rest, so both
  places share every line of protocol. On the agent (`configsrv/cfcompat.go`) the resolver is
  `/v1/queues`'s: the config token, the bridge's environment, its Valkey user. On the panel
  (`internal/panel/apitokens`, mounted at `/client/v4` beside `/api/`) it is a project API token:
  `bat_` + 256 random bits, stored as SHA-256 in `api_tokens` (migration 0025, org-scoped, one
  environment and `queues:send` / `queues:consume` per token, expiry, revocation, cross-tenant
  tested), looked up unscoped by hash (`System().APITokenByHash`) and then only through
  `Org(token.OrgID)`; the queue comes from `capabilities.Manager.CFQueue`, which uses the
  management path (ValkeyExec as the admin user through the Valkey's agent, the environment's
  key and prefix), so Valkey is never exposed and a token cannot leave its environment. Leases
  are the engine's (`<id>.<attempt>`); acks and retries run one script per lease in one
  pipeline (`AckEach`, `FailEach`) so the answer can carry Cloudflare's per-lease `warnings`.
  Limits: 50 requests/s per token and 5 failed authentications/s per client address on the
  panel, the shared 200/s bucket on the agent. Proven by `internal/queues/cfcompat` (routing,
  envelope, codes, validation, and against a real Valkey push/pull/ack, retries, expiry, the
  official `cloudflare` npm SDK in `sdk/cf-compat-test`), `configsrv/cfcompat_test.go`,
  `internal/panel/apitokens`, `capabilities/cfcompat_test.go` (the panel path on a real
  Valkey), `api/apitokens_test.go` and the store's cross-tenant cases.
- **Proto** (additive): `EnvConfig.queues` 10 (`EnvQueues`, `QueueDef`), `ConfigStatus.queues` 5.
  An older agent ignores the entry (no `/v1/queues`, no deliveries); the panel keeps working.
- **Proven by**: `internal/queues` (against a real Valkey with `BERTH_TEST_VALKEY`: publish /
  claim / ack, the backoff schedule and the DLQ after max attempts, 4xx retried like 5xx, the
  dedup window, delays, alarm overwrite / cancel / fire, the alarm backoff, visibility expiry
  and redelivery (a crashed consumer or agent), leases, batch wait, concurrency and byte budget,
  environment isolation by ACL, the daily quota and draining at OOM; input parsing and sealing
  without), `internal/signing` (vectors), `internal/agent/configsrv/queues_test.go` (the app API,
  shadow queues of a preview, tokens of other environments, the dispatcher: signed batches,
  retries to the DLQ, partial retries, an unreachable consumer, alarms),
  `internal/panel/envsecrets` (one signing secret for cron and queues, CRON_SECRET only with
  cron), `internal/panel/store/sqlite/queues_test.go` (+ cross-tenant cases),
  `internal/panel/capabilities/queues_test.go` (definitions, the agent entry, secrets per
  environment, the signing variable, preview copy and drop, the management side against a real
  Valkey), `internal/panel/config/queues_test.go`, `internal/panel/api/queues_test.go`,
  `internal/queues/durability_test.go` (same-connection ordering and uncertain failures),
  `internal/queues/durability_docker_test.go` (local AOF restart, disabled AOF and dedup expiry), and the
  `//go:build docker` `internal/panel/capabilities/queues_docker_test.go` (dind, real binaries).

## 23. Network observability, credentials and resource reservations

Build log examples, network stall timeouts, and defaults are in
[BUILD-OBSERVABILITY.md](BUILD-OBSERVABILITY.md).

Private Release checks/downloads use explicit saved/env/file tokens first. An explicit token
error (including decryption failure) is terminal for that check. Otherwise only GitHub App
installations in `FirstOrgID` qualify: the sole exact release-repository match is automatic;
multiple matches require a platform administrator's selection. Each request revalidates the
org binding, installation state and Contents permission before obtaining a token scoped to
one repository ID and `contents:read`. Expiring tokens refresh early; one 401 invalidates the
cached token and retries once. Cross-host asset redirects strip Authorization. Credential
changes do not bypass checksum/minisign verification or the existing unsigned-release gate.
The npm version query remains anonymous; authentication is only used for GitHub assets/API.

Build stages report progress through the existing redacting lineWriter. Git response bytes and
sideband activity drive a per-clone 2-minute stall detector and 20-second heartbeat. mise
has a cancellable preparation gate, 60-second body stall timeout, 5-second byte/rate updates
and its existing 5-minute total deadline; both archive and executable hashes remain pinned.
Railpack planning runs as the same agent executable's internal worker, with bounded stdin and
stdout. Cancellation kills its process group and waits for exit; secrets never enter argv.
Planning reports every 10 seconds and is limited to 5 minutes. BuildKit image pulls show
network bytes/rate separately from extraction and layer status. The 2-minute stall detector
starts only after actual download bytes are observed; otherwise progress remains unknown
and only the 10-minute total limit applies. Connection retains its 60-second deadline.

One full build runs per node by default (`--build-concurrency` / `BERTH_BUILD_CONCURRENCY`,
1–64). Waiting for a build slot or tool/organization gate is cancellable and reports every
15 seconds. Each BuildKit daemon keeps the existing CPU/memory/PID caps. Docker's administrator
configured HTTPS Docker Hub mirrors are copied into BuildKit config through the Docker API,
without host mounts or registry secrets. A changed config replaces only idle daemons and keeps
cache volumes. Berth does not choose or silently add third-party mirrors.

The node administrator may separately set `BERTH_BUILDKIT_GHCR_MIRRORS` on the agent process
to a comma-separated list of trusted HTTPS GHCR mirrors. Tenant build variables cannot change
this configuration. It covers the Railpack frontend and GHCR base images, preserves image
references/digest pins, and retains official GHCR fallback. BuildKit mirrors can both pull and
resolve tags (not push), so Docker's narrower pull-only `ghcr.io/hosts.toml` is deliberately
not imported. Mirror requests expose repository paths; GHCR/push credentials are not copied
to another host. URL validation and config hashing follow the Docker Hub path, including
explicit HTTPS for localhost and replacement only when idle. Upstream resolver redirects
retain their existing behavior; this is not an end-to-end HTTPS redirect guarantee.

Signed certificates are distributed for configured valid hostnames even when no backend is
live. Such a hostname may return HTTP 404 but must not fall back to a self-signed certificate.
Each rendered document includes an unused service marker whose hash covers configuration,
certificate PEMs and the edge table. Confirmation requires that marker, so an old service with
the same name cannot acknowledge a new backend or renewed certificate.

`--internal-url` / `BERTH_INTERNAL_URL` is an operator-owned private origin. Config injection
uses the actual environment bridge gateway first, this explicit origin second, and dynamic
public URL last. No request-source IP, X-Forwarded-For value, or RFC1918 classification grants
trust. Only exact trusted-origin machine API paths are exempt from public-domain redirects;
Config/API token authentication and tenant/SSRF firewall protections remain mandatory. The
operator supplies routing, listening, DNS and TLS; this option does not open management ports
or grant tenant containers arbitrary mesh access. KV and dispatch keep their node gateway and
project-owned backend paths.

CPU requests (`cpu_request_milli`, default min(100m, hard limit)) are distinct from runtime
limits. Inherited physical CPU quotas count requests; explicit org/platform CPU quotas keep
counting limits. Memory quotas count memory reservations (below). The scheduler uses a single cross-org ledger
of live instance snapshots plus pending reservations, retains 10% platform CPU, and persists
starting allocations before releasing pending holds. Recreate credits are restricted to old
instances that must stop before successors start; rolling reserves its next batch. New
instances store immutable resources; legacy rows use the current service configuration until
redeployed. Docker applies requests as CPU shares and still enforces the original hard cap.
Protocol field `RunContainer.cpu_request_milli = 19` is additive; old agents retain the cap
but do not apply the new CPU weight. Existing containers acquire weights on redeploy.

### Memory reservations and OOM priority

`memory_request_mb` (0: the whole `memory_mb`) is what memory quotas, the capacity view and the
free-memory preference of placement count, so a service that needs 512 MiB and may burst to
1 GiB uses 512 MiB of a team's quota. The limit stays the container's hard cap. A reservation is
at least a quarter of the limit (`core.MemoryRequestShare`): an explicit quota therefore still
bounds a team to four times its value. Reservations are accounting, not a kernel guarantee, and
nothing is evicted: placement still does not admit by memory.

Overcommitted memory can run out on the node itself, where the kernel picks what to kill. Every
user container gets an `oom_score_adj` when it is created (`core.Service.OOMScoreAdj`,
`RunContainer.oom_score_adj = 41`):

| Containers | Score |
|---|---|
| Berth's own (Traefik, environment proxies), the agent, the panel, the host | 0 |
| Databases and their proxies, platform services; `memory_priority: high` | 10 |
| Other services; `memory_priority: normal` | 500 |
| Previews (always); `memory_priority: low`; builds, sandboxes, CI runners | 1000 |

Higher goes first; the score adds that many thousandths of the node's memory to the process's
own use, so it is a strong order, not an absolute one: it turns around only when a container uses
about half of the node's memory more than one of the next class. Scores are never negative (a rootless
engine may not lower one). Older agents ignore the field, and an engine cannot change it on an
existing container: a container created before the upgrade stays at 0, ahead of redeployed
databases, until its service is redeployed. The buildkitd container is recreated once idle.

## Organization certificates, explicit reveal and preview data reclamation

Organization HTTPS configuration is stored as a versioned JSON document (CAS) per org (`org_https`; the
previous per-project `project_https` table is migrated once into it, §3.1 of
DNS-PROVIDERS-AND-DB-TLS.md, and then kept read-only), with encrypted provider payloads. Cloudflare
uses a token; AliDNS, Tencent DNSPod and Baidu Cloud DNS use paired cloud API keys. Orders share the existing
global/organization queue and priority policy. A new request only takes over a domain after a
valid organization certificate exists; failed wildcard requests cannot suppress an existing leaf
renewal. Route refresh acknowledgement gates `issued`. Restarted in-flight orders retain their
lease and expose a recoverable interruption. `CertificateRequest.ProjectID` only tags which
project page a request was made from, for display and filtering (the deprecated per-project API
alias); it has no effect on matching, credentials or permissions, all of which are organization-wide.

AliDNS/DNSPod adapters use SDK WithContext calls, remember the created TXT record ID and clean only that record. The Baidu Cloud DNS adapter uses the bce SDK (lego's own dependency) over HTTPS with the order context bound per request; Baidu's create returns no record ID, so its cleanup always uses the exact-match lookup. On an unknown create result, cleanup filters exact name/type/value. DNS discovery is read-only and may finish after cancellation; it cannot initiate a subsequent write. Cloudflare retains lego's provider; cleanup errors may leave a stale challenge TXT. ACME has a 10-minute request budget plus resolver/cleanup bounds, not an unconditional wall-clock deadline. Traefik has one shared default TLS certificate store: organization scope controls management and configuration selection, not independent TLS termination per organization; overlapping SANs may be selected by Traefik differently from the configured metadata.

`RevealVariable` is a separate scoped, audited member action. Bulk variable APIs still return only hints, and platform service secrets cannot be revealed through it.

Idle previews move through `archiving` to `archived` after all durable removals finish. Requests do not wake environments; authenticated resume creates fresh runtime data. New preview Valkey users have generation-specific `e-g:<environment>:<generation>:` namespaces, distinct from legacy `e:<environment>:` namespaces. KV, queues, daily counters and alarms use that namespace end-to-end. Old cleanup cannot match a resumed generation. Unknown removal RPC outcomes retain the same agent request ID; a confirmed failure advances the attempt ID. This depends on the agent command cache during that process lifetime; cross-restart daemon work is not a general transactional deletion fence.


### Platform versus organization DNS ownership

`platform_https` is a singleton CAS record in SystemStore, separate from the org-scoped
`org_https` table (one row per org, PK `org_id`). Both use the same issuance lifecycle but
distinct credentials: platform DNS uses master-key encryption with
`dns-provider/platform/<id>` AAD; organization DNS uses org DEK with AAD purpose
`dns-provider`, id `org/<id>` (a provider migrated from the old per-project scope keeps
decrypting with its original project-bound AAD, recorded in `LegacyProjectID`, until it is next
saved with new credentials). Only platform-admin APIs enter the empty-org system scope; request
bodies cannot select it. No platform settings are attached to a tenant organization, except
through an explicit share.

A platform Provider's `SharedOrgIDs` (`PUT /platform/https/providers` field `shared_org_ids`,
whole-list replace) lets specific organizations request certificates through it without their
own credentials. Resolution for a shared Provider stays at the platform scope
(`providerCredentials("", id)`) gated on the caller's org being in `SharedOrgIDs`; the
organization never receives the decrypted credentials. A name requested through a shared
Provider must additionally be, or be covered by a one-level wildcard of, a custom domain the
organization already added to one of its services (`shared_name_not_owned` otherwise) — a
platform token proves the platform's control of the DNS zone, not the tenant's right to any name
in it. Revoking a share does not touch a certificate that organization already has issued
through it (continues renewing on the same credentials, flagged `shared_revoked` on the
certificate record); only new requests through that Provider are refused, and re-checking the
share restores both.

Automatic Provider matching for an organization's request (`provider_id` omitted) considers its
own Providers plus every Provider shared into it, picks the one whose `Zones` (refreshed on
every successful save/test, `zones_at`) has the longest suffix match against the requested name,
and returns `no_provider_for_zone` (none matched) or `ambiguous_provider` with `candidates`
(more than one matched the same length) instead of guessing. An explicit `provider_id` skips
matching entirely (its zone list may be stale).

The platform default DNS provider queues one wildcard per actual generated-hostname parent.
New organizations therefore get the appropriate wildcard depth automatically. Organization DNS
requests cannot claim the reserved preview namespace or panel hostname. Generated routes
ignore tenant certificates. A valid managed DNS certificate is preferred over its older leaf;
the leaf remains a working fallback until the wildcard exists. Default-provider changes affect
new requests; existing requests retain their explicit provider and renewal state. All scopes
share the bounded/fair ACME queue and the existing Traefik TLS store boundary described above.

## Project object storage

`internal/panel/objectstorage` owns the opt-in `storage` capability. With no configuration,
reads and background reconciliation create nothing. Enable provisions a stateful VaultS3 source in
production (optionally with standbys, below), or authenticates an attached service in the same project.
The standard S3 protocol and object files remain in VaultS3; Berth manages provisioning,
bucket configuration, identities, domains and transfers. The source image is pinned by digest
to the upstream VaultS3 **5.0.16** release (`ghcr.io/kodiqa-solutions/vaults3@sha256:e4ff8de82a8af230d69dbaf7b15d2dce610a7e7690ffb302dba49976c3a6148c`,
the multi-platform index also published as `eniz1806/vaults3:5.0.16`; upstream tag `v5.0.16`,
commit `7c170967`). It replaces an independently built fork of 5.0.7 plus the browser CORS fix,
which upstream shipped in 5.0.8 (<https://github.com/Kodiqa-Solutions/VaultS3/pull/64>). Existing
sources keep the image recorded on their service; only newly provisioned sources use the pin.
5.0.9 to 5.0.16 changed behaviour Berth meets: anonymous `response-*` overrides are refused with
400, so the public-bucket proxy no longer allow-lists or forwards them: it answers such a request
itself with 400 and a message (stripping them would serve another Content-Type or
Content-Disposition than the link asked for), after the usual bucket visibility checks, `arn:aws:s3:::bucket/*` no longer covers the
bucket itself (Berth's key policies already name both ARNs), and new object data is refused with 507
below `storage.min_free_mb` (100 MiB).

`project_object_storage` is org-scoped and cascades with project deletion. Its versioned JSON
stores non-secret configuration and org-bound encrypted credentials. Public DTOs are separate
from the stored document. A per-project lock serializes control changes; the normal org quota
lock covers quota check plus managed service insertion. Managed sources and replica services
have `PlatformStorage`: hidden from generic service CRUD and preview cloning, but included in
tenant CPU/memory/service quotas and node resource accounting. Each has its own data/metadata
volumes and durable node pin. A removed storage node fails deployment rather than releasing
its pin and silently starting empty volumes elsewhere.

A runtime agent wrapper injects managed administrator variables only into the actual source
or replica in its source environment, and bucket-scoped application credentials only into
an explicitly bound application/environment. Values enter normal redaction and mTLS dispatch;
they are not ordinary readable project variables. IAM grants enumerate data actions on exact
bucket/object ARNs and use VaultS3's policy-only key mode. Application deletion and closed
previews revoke bindings; the periodic reconciler retries cleanup. Preview Reclaim is also
part of the archive barrier: identities are revoked, public policies closed, and replica
copies stopped. It then empties and deletes the environment's buckets, and forgets their
records and bindings. Backend failures keep the record so archival stays pending and retries.
A resumed preview with the same environment ID starts with no buckets. Disable preserves services
and volumes, revokes keys, disables tracked public policies, and cancels synchronization.

One preferred `s3.<org>.<base-domain>` endpoint is allocated per source, with deterministic
project/environment disambiguation on hostname conflicts. Existing long addresses remain aliases;
the effective address changes only after the new default has a valid certificate deployed to the
ingress. A user-selected primary API domain overrides automatic default selection. The dedicated endpoint
can expose an attached private service without exposing its ordinary application domains; attaching a service
preserves its existing generated hostname. `Domain.StorageEndpoint` bypasses preview login/toolbars
so S3 signatures remain valid. Platform-generated storage endpoints participate in platform
wildcard certificate grouping; `StorageCustom` marks user-owned S3 API aliases that use the
project's certificate/DNS scope instead. `UsesPlatformCertificate` is the common routing/issuance
selection rule. Domain mutations are project/source-environment scoped; primary switching requires
an issued, valid covering certificate and deleting the current/default address is prohibited.
Buckets separate environment data on the shared endpoint. Custom public bucket domains
carry `StorageBucket` and route to the panel's narrow anonymous streaming proxy, including on
older ingress agents. It checks current capability/bucket visibility and environment state,
permits object GET/HEAD/OPTIONS only, preserves encoded keys, and forwards to a verified live
service backend without credentials. That proxy stays the route for ingress nodes whose
agent does not advertise `Hello.edge_storage`, and for a bucket that is not public.

**Edge storage hosts (CDN).** On an ingress node whose agent advertises `Hello.edge_storage`
(and whose edge proxy runs) the panel renders a public bucket's download domain as an edge host
carrying `EdgeHost.storage` instead (routing sends it to the node's edge, not the panel). Which
domains qualify comes from `objectstorage.Manager.StorageHosts` (a `routing.StorageSource`): the
bucket is public right now, storage is enabled, its environment is live, every domain resolved
through its own org's store; the answer carries the bucket's cache setting
(`core.StorageBucketCache`, kept on the bucket in the existing `project_object_storage`
document: same JSON version, a compatible optional field, no migration) and a generation.
The generation hashes only the public configuration (org, project, bucket, visibility, CORS,
cache setting) and is the host's pseudo deployment id `stor-<generation>`, the deployment part
of the edge cache key: a member upgrade, a move or a failover leaves the cache alone, while a
change of visibility, CORS or cache setting drops what every node cached. `StorageHosts` reads
the document without the per-project lock because a failover holding it waits for the route
render. The backends are the storage service's routable instances reachable from the node (the
same rule as any host); a node that reaches none, or a bucket the source does not list, keeps the
panel proxy. A bucket turned private is removed from the next route push, the host leaves the
edge table and the agent drops its entries. `routing.Options.NoEdgeStorage` (per node, from the
capability) and `NoEdge` select the fallback; the table of a node is its own, so old and new
agents serve the same domain side by side. The agent side is in [EDGE-CACHE.md](EDGE-CACHE.md)
"Storage hosts".

*Wire contract* (`proto/agent/v1/agent.proto`, every field added to an existing message numbered
220 to 239, so older agents and panels skip it): `Hello.edge_storage = 220` (serves
`EdgeHost.storage`), `EdgeHost.storage = 220` (`EdgeStorage{bucket, prefix, cache, disk_share_mb}`
with `EdgeStorageCache{mode, ttl_seconds, swr_seconds, max_object_mb}`), and, declared for the
multi-node storage work, `Hello.s3_gateway = 221` and `EnvConfig.storage = 220`
(`EnvStorage{members[{addr, node_id, region}], gateway_port, region}`: the backends of the
environment-local S3 gateway, now sent by the config Syncer and served by the agent: "Object
storage gateway" below).

The dashboard transfers object bodies through member-only, same-origin content endpoints.
The panel resolves org/project/environment/bucket scope and streams to the verified internal
storage client; no browser-supplied upstream URL is accepted. This keeps connect-src and img-src
restricted to the panel origin without requiring CORS changes for file management. Uploads are
limited to 256 MiB, ten minutes and the shared three-transfer budget, using bounded SDK buffers;
one organization's uploads and downloads take at most two of the three. The project lock is held to
resolve the bucket, not while the body moves, so an upload never delays the project's deployments.
A second panel upload of an object that is still being sent answers 409; external S3 writers are
outside that check. Download readers hold a transfer slot until closed. Only known raster-image MIME types
can be previewed inline; tenant HTML/SVG and other types are attachments with nosniff, no-store
and sandbox CSP. CORS and presigned URLs remain available for application direct transfers.
Folders are trailing-slash zero-byte objects; the browser preserves directory-relative paths
and retries only failed files when explicitly requested. Recursive copying retains folder markers.

**Standbys (high availability).** Owners choose up to two standby nodes for a managed source
(`PUT .../storage/standbys`). Each standby is another hidden `PlatformStorage` service, not public,
pinned to its node, with its own administrator key and volumes. Every member starts through a
constant `sh` script that writes `/tmp/berth-vaults3.yaml` from environment variables and execs
VaultS3; only the current primary receives `BERTH_S3_PEER_<n>_URL/_AK/_SK` (redacted), so only it
runs VaultS3's native push replication (about one second behind). VaultS3 replicates objects and
deletes but not bucket settings, IAM users or keys, and cannot import a chosen key: the
reconciler writes each bucket and its CORS/public policy to every standby, and grants every
binding a separate key per member (`bindingRecord.Members`). A new standby is `provisioning`,
then `seeding` (buckets, keys, a full copy of existing objects), then `ready`; an hourly pass
verifies it again. `localClient` and every route only reach the primary.

`deploy.Config.PromoteStorage` runs on the failover path after Redis promotion. If the
primary's node is still offline it picks a ready standby and, in one transaction, swaps the
document's primary service, administrator key and binding keys, moves the `StorageEndpoint` /
`StorageBucket` domain rows to the new primary and records `storage.failover {from_node,
to_node}`. It then refreshes routes, redeploys the new primary (now pushing to the remaining
standbys) and queues config deployments for live bound applications so they receive the new
member's key. The old primary's key stays in the binding (`bindingRecord.Former`, its key under
`Members`) and goes to the agents' gateways, which sign for the new primary: applications on the
internal endpoint see no 403 in between (see "Keys without a redeploy"). The old primary becomes an `offline` standby. `StorageReturned` (agent hello) and
the reconciler redeploy it as `recovering`; once live, objects it holds that the primary lacks
are copied back without overwriting, then it is seeded again. Known windows: writes in the
last second before the crash are invisible until the old node returns; concurrent writes to
one key during the switch resolve to the later arrival; bound applications that use the public
endpoint or direct credentials get 403 until their redeploy. The stored document is version 2
(3 with a cluster); version 1 loads with no standbys.

**Read standbys.** The owner marks a standby `read` (`PUT .../storage/standbys`, `read_nodes`;
`standbyRecord.Read`). Each active binding then holds a read-only key (`bindingRecord.ReadKey` on
the primary, issued once a read standby exists and kept until the binding goes, and
`ReadMembers[<standby>]` on each read standby; the IAM user and policy are the binding's with
`-ro`, policy GetObject and ListBucket). Reconcile issues them, and a key serves only after the
panel used it (`verifyReadKey`: a list must succeed and a delete of an absent key must be refused),
recorded in `bindingRecord.ReadOK`. A standby is `read_status: ready` when it is ready and every
active binding's read key on it is verified; a role switched off revokes the standby's keys but not
the primary's, so applications deployed with `BERTH_S3_READ_*` keep working against the source. A
binding made while a read standby exists starts with its primary read key. `PromoteStorage` moves
the promoted standby's read key to `ReadKey` (granting one first if it had none), keeps the old
primary's under `ReadMembers`/`Former`, and the former primary comes back as a standby without the
role. The document keeps its version: every field is additive and optional, so a rolled-back panel
reads it (and drops the read fields on its next write; the keys then remain unused on the
members).

### Object storage gateway (`Hello.s3_gateway`)

Applications reach their project's storage through the agent on their own node instead of the
public hostname (which goes to a random ingress and back across the mesh). The design is the KV
proxy's (§20): a TCP listener on every environment bridge's gateway, forwarding unparsed.

- **Variable.** A bound application gets `BERTH_S3_INTERNAL_ENDPOINT=http://s3.berth.invalid:7305`
  (`core.S3InternalEndpoint`) next to the public `BERTH_S3_ENDPOINT`, only when its node's
  agent advertises `Hello.s3_gateway` (`objectstorage.Agents`, the node is known at dispatch).
  A binding with a verified read key also gets `BERTH_S3_READ_ENDPOINT=http://s3.berth.invalid:7306`
  (`core.S3ReadInternalEndpoint`) on nodes whose agent advertises `Hello.s3_keys`, else the public
  address, with `BERTH_S3_READ_ACCESS_KEY_ID` and `BERTH_S3_READ_SECRET_ACCESS_KEY` (the primary's
  read-only key; redacted like the others, never in an API response).
  The public endpoint never changes: presigned URLs are for browsers and sign the public host.
  Server-side SDK clients prefer the internal one (the storage page's snippets do).
  `s3.berth.invalid` is resolved by the agent: `withS3Host` appends it to the container's
  `database_hosts`, which become an `/etc/hosts` entry for this bridge's IPv4 gateway (no DNS
  involved, so it works with Docker's embedded DNS, Podman's aardvark and the forwarder's
  resolver alike). Without a gateway on the network the name stays unresolved: it never falls
  back to another address.
- **Signing.** The gateway terminates no TLS and, unless a key has to be translated (below),
  rewrites nothing, so SigV4 is untouched: the member checks the signature over the request as the
  client sent it. **The SDK signs
  `Host: s3.berth.invalid:7305`** (the endpoint's host and port, exactly as the HTTP client puts
  them in the header; the SDKs derive it from the endpoint and force path-style addressing, which
  `BERTH_S3_FORCE_PATH_STYLE=true` already says). Do not override the Host header, and do not
  sign requests for one endpoint and send them to the other. The endpoint is plain HTTP on the
  bridge, like the other node-local gateways; a member on another node is reached over the
  encrypted mesh.
- **Panel.** `config.Syncer` asks a `StorageSource` (`objectstorage.Manager.EnvStorageMembers`)
  for the members of each environment that has an active storage binding and pushes
  `EnvConfig.storage = EnvStorage{members, gateway_port, region}` to the nodes whose agent has
  `s3_gateway` (`storageForNode`): the node's own member first, then its region's, then the
  rest, each group in the source's order, with the node's region; other nodes get no entry.
  The fingerprint includes the ordered list, so a member change or a node changing region is
  pushed to exactly the nodes it changes (`EnvChanged` on bind, unbind, a storage deployment
  finishing and failover; otherwise the one-minute resync). The members are the healthy
  instances of the services `document.memberServiceIDs` names, on online nodes, at the
  `BackendAddr` the node reported (it must be the node's own backend address). Today that is the
  primary only: a standby holds a different key for every binding and lags by about a second, so
  a request sent to it would be refused or read stale data. A storage cluster, whose keys are
  replicated, lists every member there and nothing else changes.
- **Agent** (`configsrv/s3gateway.go`, `s3health.go`; listens only where an environment has
  `EnvConfig.storage`, at its `gateway_port` on that environment's bridge gateways, IPv4 and
  IPv6, never another bridge's; `GatewayPorts` feeds the same per-bridge isolation rule as the
  database gateways). The entry is validated (port 1024-65535, not the config, KV or an own
  database gateway port; at most 16 members, each a numeric `ip:port`, never unspecified,
  multicast or link-local; a loopback member only on its own node) and held in memory. At most
  512 open connections per environment; an environment with no entry, or whose entry lists no
  member, has its connections closed.
- **Choosing a member.** Every 2 s each listed member gets `GET /ready` (3 s timeout; one record
  per address, shared by all environments), with a latency EWMA; 2 failures mark it down, 1
  success up, and a refused dial marks it down at once. A new connection tries, in order: the
  healthy members of the nearest tier (this node's, then this region's, then the rest) whose
  latency is within 1.5x (or 2 ms) of the tier's best, rotated for load; then the other healthy
  ones by tier and latency; then the down members as a last resort (a stale verdict must not make
  a recovered member unreachable). A member that is down is skipped, not failed.
- **Failover without a client error.** Until the first byte of a response, the client's bytes
  (up to 1 MiB, and 8 MiB across an environment's connections) are kept. If the member fails before answering (refused after accept, reset,
  closed, or taken down by the probes) the connection moves to the next member and the bytes are
  replayed, so a write whose member dies in flight still succeeds (S3 requests are idempotent).
  A member that goes down also loses its connections: the ones that have not answered yet (they
  are replayed) and the ones that have been silent for two probe intervals (a powered-off node
  never closes anything; a transfer that is still moving survives a late `/ready`). What L4
  cannot do: a request larger than 1 MiB, or a connection already answering, fails to the client
  as through any proxy, and so does an HTTP-level error such as a 503 from a member without
  quorum; the SDK retries those.
- **Config changes.** A new entry closes the environment's connections to a member it no longer
  lists, and all of them when the gateway port moves or the entry goes away; reordering or adding
  members leaves them alone.
- **Older agents.** Without `Hello.s3_gateway` the panel sends no `EnvConfig.storage` and no
  internal endpoint, so applications there keep the public one.

**Keys without a redeploy and the read port (`Hello.s3_keys`, WP4b/WP4c).** Members do not share
keys: VaultS3 issues every key itself, so after a failover or on a read standby the key an
application holds is not the one the member it reaches accepts. The gateway therefore translates.

- **Panel.** `config.StorageKeySource` (`objectstorage.Manager.EnvStorageKeys`) adds to
  `EnvStorage` the read port (`7306`, only when a binding has a verified read key) and, per active
  binding of the environment, its keys: the primary's (`service_id` of the primary, empty for a
  cluster, whose keys are replicated), the former primaries' that applications may hold, the
  primary's and verified read standbys' read-only keys (`read_only`). A binding with one distinct
  key id is left out, so a project that never failed over and has no read standby sends no key and
  its gateway stays plain L4. Read standbys join `members` with `read_only` and their
  `service_id`. Agents without `Hello.s3_keys` get no read standby, no keys and no read port
  (`storageForNode`); their write port would otherwise reach a read standby. The keys travel only
  in this mTLS config push and live in agent memory; the panel's fingerprint holds their hash.
- **Agent** (`configsrv/s3stream.go`, `s3sign.go`). When the route has keys, or on the read port,
  the session follows the client's HTTP/1.1 requests (Content-Length and chunked framing; an
  upgrade, two framings, an oversized head or any parse doubt turns the rest of the connection into
  plain forwarding). For a request signed with a key id of a binding that the attached member does
  not hold, it checks the signature with the pushed secret for that id (a request that fails the
  check is forwarded as it came, so a client that knows a key id but not its secret is never lent
  another key: the member refuses it) and replaces only the `Authorization` header with the same
  request signed by the member's key of the same kind. A request already signed with the member's
  own key, an unknown key id, a presigned URL, and an `aws-chunked` body (whose chunk signatures
  depend on the key) go through unchanged. A failover replays the bytes the client sent, signed
  anew for the next member. The secrets never reach a log or an error (validation errors name no
  key), and the entry is validated (at most 256 bindings, 16 keys each, key ids without spaces,
  slashes or commas).
- **Read port.** A second listener on the same bridge gateways (`EnvStorage.read_port`, counted in
  `GatewayPorts` so the isolation rule opens it). Members are ordered in tiers: a read standby on
  this node, one in this region, any read standby, then the source (the members that take
  writes), each tier by health and latency as for writes. Only GET and HEAD pass: anything else is
  answered 403 `AccessDenied` at the gateway, and whatever key the application signed with, the
  request reaches a member signed with that member's read-only key (the source's own if it falls
  back to the source). The write port never forwards to a `read_only` member.
- **After a promotion** `pushProject` re-sends every environment: the promoted standby is the
  write member, the surviving read standbys stay read members, the old primary's keys are in the
  list, and the connections to a member that left are closed (a change in whether keys exist
  closes all of them, so none keeps a path made without the rewriter).
- **Still needs a redeploy**: applications that use `BERTH_S3_ENDPOINT` (the public address) or
  direct credentials outside the gateway, presigned URLs, `aws-chunked` uploads, and applications
  deployed before a standby first served reads (they lack `BERTH_S3_READ_*`). The failover keeps
  queueing the config redeploy of bound applications for them.

**Storage clusters.** A project may instead opt into a VaultS3 Raft cluster of 3 or 5
members (`PUT .../storage/cluster`; design and decisions in
[proposals/multi-node-object-storage.md](proposals/multi-node-object-storage.md)). Single-node
storage is not converted in place: it is migrated (below) and keeps serving meanwhile. The stored document is version 3
only when it carries `cluster` (a document without one is still written as version 2, so a panel
rollback reads every project that never opted in). Each member is a hidden `PlatformStorage`
service pinned to its node with its own `data` and `metadata` volumes and the fixed start command
`sh -c <clusterScript> berth-s3-cluster-member`; the head (member 0) is the one whose service owns
the storage domains, and routing pools every joined member behind them. Members share one
administrator key (`document.Admin`) and one cluster secret (sealed, `secretPurpose`, injected
and redacted; the panel's own admin calls use the admin session and never send the secret).
Raft ports are not published on the host network: each member binds its Raft listener to its own
alias (`VAULTS3_CLUSTER_BIND_ADDR=<slug>`, resolved by the engine's network DNS to the container's
own address), publishes 9001 as an extra port, and its peers dial `<slug>:9001` and `<slug>:9000`
through the east-west forwarders. The panel joins every member, the bootstrap one included, with
its alias address (`Join` of a known ID updates the recorded address), so a restart onto another
container address changes nothing. Bootstrap is set only for the first member until the cluster
formed. The panel changes membership one operation at a time (`clusterOp`: `form`, `add`,
`remove`, `replace`, `reconfigure`, `repair`), advanced by the reconcile pass (10 s): a member is
started and confirmed answering before it is joined (upstream's join is an immediate voter), and
the quorum rules are the panel's (never fewer than 3 members or fewer members than copies, never a
change without a live majority; upstream refuses nothing). After a membership change `repair`
runs on every member (it is per member upstream) until a round finds nothing to do; a removed
member's volume is deleted only after that. `NodeOffline` / `NodeReturned` only change a member's
recorded state: no promotion, no 403 window, bound applications keep their cluster-wide key.
`primary()` for console data is the first answering member (head first). Ingress: the refresher
gives `routing.Input.StorageMembers` (head service -> other joined members) and `NodeRegions`;
the members' routable instances join the head's group, split into a near and a far pool by the
ingress node's region (weights 10:1, children health-checked so a region with no healthy member
sends nothing) when both exist. Beyond the pool, an edge storage host lists every member as a
backend.

**Migrating single-node storage into a cluster** (`objectstorage/migration.go`, `archive.go`;
proposal §2.7 path 1). The document gains `migration` (the cluster being built) and `archive` (the
storage a switch retired); both are `storageSetup`s, the set of fields a switch swaps
(`ServiceID`, `Admin`, `Standbys`, `Cluster`). While `migration` exists `document.Cluster` stays
nil, so every code path that serves (`primary()`, routing, the gateway members, standby failover)
still sees the old source; `storageSetup.document` gives the cluster or the archive a document
view of its own so `probeCluster`, `observe`, `startMembers`/`joinMembers` (the cluster formation
code), `clusterEnv` and `PrepareRun` work on it unchanged, and the members' services receive their
own administrator key and cluster secret. `POST .../cluster/migrate` creates the members (the
migration's own `memberRecord`s, services `Public` only for the head, no domain yet) and reconcile
(10 s) advances `forming -> copying -> diffing -> final`. A pass is one background transfer job per
project (`syncing[org/project/transfer]`, cancelled by `CancelMigration`, `Disable` and archive
deletion; its result is applied only if the transfer id, pass and step are unchanged): for every
bucket, create it on the target, write its settings and `mirrorBucket` the objects the target
lacks or holds in another version (`mirrorDiffer`, the standby seeding copy with counters), three
at a time within the panel's three-slot transfer budget. Progress (`objects`, `bytes`, the running
pass's counters, written every few seconds) is stored in the record and shown in `View.cluster.migration`.
A pass that copied at most 25 objects and 64 MiB leads to a final pass; 30 passes without
converging, or three failed passes or switch attempts in a row, stop the migration as `failed`
(it waits for a retry or a cancel; the old storage was never touched). **The switch**
(`switchStorage`, project lock held): the final pass found little; keys for every active binding
are issued on the target first (a failure changes nothing); then one transaction moves the
domain rows to the new head, swaps the setups, replaces every binding's key, and records the
archive with the old keys to revoke (on the old source, on each standby, or on any cluster
member) and the running bound applications to restart. `drainArchive` then revokes the old keys
and queues `queueRestart` redeploys (`config` trigger, keeping the live image) and retries
whatever could not be done until it has. The archive's catch-up job copies, from the old storage,
what it accepted after the final pass (`mirrorStale`: objects the cluster lacks and copies of
older versions, never an object the cluster wrote itself). It waits for uploads through the panel
that began before the switch: they use the administrator's key, which stays valid. The archive is
kept 7 days (`archiveTTL`):
`RollbackArchive` runs the same transfer in reverse (`kindRollback`: cluster to archive, diff
passes, final pass) and `switchStorage` again, after which the cluster is the archive;
`DeleteArchive` (confirmed with the project name) and the expiry delete every service of the
archive. A copy never deletes: an object removed on one side while it runs, or after the switch
before a rollback, can come back. Pre-signed URLs from before a switch die with the revoked key.

**Observability of storage clusters and the gateway.** Everything here is in memory; nothing is
stored beyond what the view needs, and a panel restart measures again.

- *Cluster samples* (`objectstorage/cluster_health.go`). The reconcile pass (10 s) already probes
  every member (`ClusterStatus`, `RepairStatus`, bucket list). At most every 30 s (`infoEvery`)
  it also reads the capacity rollup `GET /api/v1/cluster/info` from the leader, else the first
  answering member (VaultS3 5.0.16 `internal/api/system.go`; the admin session, as for every
  cluster call). Three sizes come back and are never mixed: `objectBytes` is logical (every
  member reports the same figure, so it is not summed), a node's `usage.bytes` is the physical
  footprint of its directories (nil until its first background walk), `disk` is the filesystem.
  The amplification ratio is the stored bytes over the object bytes, and is unknown while any
  reachable member has not measured (a partial sum understates). A failed reading keeps the
  previous one until it is stale (3 min). The sample feeds `View.cluster` (per member: `voter`,
  `used_bytes`, `disk_total_bytes`, `disk_free_bytes`, `gateway`; cluster: `object_bytes`,
  `stored_bytes`, `amplification`, `observed_at`, `gateway`) and `Manager.Health(org)`, which
  returns only that org's samples. A project that a complete pass did not reconcile (storage
  disabled, project deleted) is dropped; until the first complete pass after a start, absence
  means "not looked at yet".
- *Alerts* (`alerts/storage.go`, wired in `cmd/berth-panel/storageobs.go`). Six org-wide kinds
  read `Health`: `storage_member_offline` (per member), `storage_no_quorum`,
  `storage_no_leader` (only while a majority is live, otherwise it is the quorum alert),
  `storage_repair` (a completed repair scan found `unrecoverable > 0`), `storage_disk` (per
  member, free share of its filesystem below the threshold; VaultS3 itself refuses writes below
  `storage.min_free_mb`, 100 MiB) and `storage_amplification` (stored/object ratio above the
  replica count by more than the threshold percent, and at least 1 GiB of objects). The rule's
  window is a grace period measured from the first evaluation that saw the condition
  (`Manager.since`); while it holds but the window has not elapsed an open incident is neither
  resolved nor repeated, so a panel restart cannot close a true incident. A stale or forming
  cluster gives no observation. A cluster that disappears after the first complete pass closes
  its incidents with the card-only `closed` notice.
- *Gateway counters.* Each agent's `configsrv.Server.S3GatewayStatus` reports, per environment
  that lists members, the open client connections and per member (keyed by the member's node ID)
  picks (successful attaches, failovers count again), failed dials, the probe latency EWMA and
  the probe verdict, in `Heartbeat.s3_gateway` (field 380). Counters are cumulative from the
  agent's start and forgotten for members or environments the panel dropped. The registry keeps
  the latest report of each node's current connection only (`agentsrv/s3gateway.go`): a report
  replaces the previous one, a heartbeat without one clears it, and a node that disconnects or
  stays silent for 60 s reports nothing. The storage view adds the reports of every node for the
  project's own environments (loaded through the org's store, so another org's environment IDs
  never match); `GET /nodes` totals each node's report.
- *Edge storage hosts.* The edge cache reports per host hits and misses, and for storage hosts
  (`EdgeCacheHost.storage`, fields 380-382) the bytes and entries its entries hold (computed from
  the index at heartbeat time). The view lists the project's public bucket domains
  (`View.edge_hosts`) with these totals over the ingress nodes that report them.

Node replicas are separately pinned VaultS3 stores, with independent credentials/volumes;
external targets are standard S3 endpoints. Scheduled full scans backfill and copy current
objects with bounded parallelism and streamed bodies. Destination metadata records source
ETag/modification time to skip unchanged objects. Source content metadata is retained. Target
objects are not deleted when source keys disappear. Removing a node target stops sync but
keeps its internal credentials for retained service restarts. Success/error timestamps and
counts describe actual asynchronous progress; copies are neither synchronous HA nor a version
archive. External HTTPS targets validate every resolved address and dial an approved IP with
proxy environment variables disabled. Internal clients only dial a healthy source/replica
backend whose address matches its online node; this exception does not relax generic backup
endpoint SSRF checks.

## D2 project databases

`internal/panel/d2` owns the opt-in `d2` capability. Enabling it creates one visible libSQL
database service (`Platform: core.PlatformD2`) through `databases.Manager.Create`, so
credentials, link variables, backups and the workbench reuse the database code. A per-project
lock serializes enable, disable and binding changes. Enable holds the org quota lock across the quota
check and the insert. Template installs call `Attach` inside their own transaction, so the
template's Worker and its D2 binding commit together or not at all. Blank Worker creation
with `d2: true` uses the same transaction. Worker bindings are always locked, including bindings to an existing D2 service. Application
removal drops only that binding; D2 remains project-owned.

D2 runs in production and the canonical shared preview resource environment only. It is never
recreated per PR. Bound production services use the normal database address; preview services
receive an agent-local `/v1/d2` gateway URL and the shared preview JWT. The gateway selects a
fixed D2 backend from the caller's network configuration, permits stateless libSQL protocol
paths only, and never accepts an arbitrary upstream URL. It preserves production/project
isolation. Loopback backends are valid only on the owning node; remote backends use node
addresses. Disabling D2 is blocked while a Worker is bound. Removing all ordinary bindings does
not delete data. Explicit database/capability deletion remains a separate destructive action.

### D2 replicas

The D2 database takes 1–5 instances through the ordinary service `replicas` field (services
report `d2: true`). One instance runs the image's standalone `sqld` on member 0's volume. With
two or more, `databases.ReplicatedD2` holds and the deploy runs it like the other clustered
engines (`deploy/cluster_libsql.go`): one primary and replicas, each on its own volume and node,
rolling updates, the member command from `databases.MemberCommandFor`.

- **Replication** uses sqld's own gRPC replication (`--grpc-listen-addr` on the primary,
  `--primary-grpc-url` on replicas) over mutual TLS. The panel issues a per-database CA and
  member certificates (`databases/libsql_members.go`); they travel as run files (`0600` for the
  key), never argv or env. Replicas serve reads and forward writes to the primary, so clients keep
  one address and token. `d2.EnvD2On` (the config syncer pushes per node) sends a node's bound
  services to the nearest healthy member: one on the node itself, else one in its region, else
  the recorded primary, else any member (another node's loopback address is never chosen);
  `d2.EnvD2` without a node keeps the primary. **Reads through a replica are not guaranteed to
  see the write just made** (read-your-writes), as for the other read entries; a service that
  needs it still reaches the primary only by running on its node or in a region without a
  replica. The pick follows replica changes at the next sync (at most a minute) and costs
  no variable and no restart.
- **No way back to one.** `CheckMemberCount` refuses `replicas: 1` once a D2 has replicas: the
  standalone server would open member 0's copy, which may be behind.
- **Agent control** (`internal/agent/dbcontrol`, op set for `libsql`): `status` reads the
  replication index over the container's loopback HTTP API; `fence` and `unfence` toggle sqld's
  write block with the reason `berth switchover`; `probe` runs `BEGIN IMMEDIATE; ROLLBACK`
  through a replica with a 1-minute `ro` token (env `T`, never argv), which only succeeds when the
  replica can still reach a primary. A fenced primary's error body counts as reached.
- **Switchover** (deploy of the primary): fence the primary, wait until a replica's index catches
  up, restart the primary as a replica of it, then unfence.
- **Failover** (`promoteLibSQL`, from `failoverNow` after `OfflineGrace`): every replica is
  probed; promotion happens only when all answer and none reaches the primary (a TCP connect is
  not evidence: a dead connection stays established for minutes). The replica with the largest
  replication index becomes primary and a deployment is queued that restarts it as primary and
  the others as its replicas. In the same transaction as the new primary, the old primary and
  every member that was not probed (its node was away) are recorded `syncing`, so they copy the
  new primary again whatever their containers report later; a `syncing` member is never a
  promotion candidate, and a member whose role cannot be read is copied again rather than
  resumed. A returning former primary is fenced in `OnHello` (`fenceLibSQLPrimaries`) before it
  can accept a write, then reseeded as a replica.
- **Moving members** (a region change, or taking a member's node offline; "Deployment
  regions"): the deployment adds in-region members, each a replica that starts without data and
  pulls the primary's log from frame 0 over the replication link (the CA derives from the
  database's signing key, so a certificate for any new ordinal is trusted). sqld answers at
  once and reports no copy state, so the deploy waits (`libsqlEngine.joined`) until the new
  member's replication index reaches the primary's index read when it started; it stays
  `syncing` until then (never a failover candidate or a backup source) and fails after 15
  minutes without a change of index or 6 hours in all, before the primary is fenced. The
  switchover then fences the primary for only the catch-up of the target, which is always an
  in-region member. Replicas outside the regions are not restarted to follow the new primary
  (the region constraint would place them outside again, or their node is being taken
  offline): they leave the routes and are removed once the primary is in-region. Only the
  deployment a failover queued keeps the members where they are. Every deployment, including
  this one, replaces the primary last by a switchover, so writes are refused for a few
  seconds even when only a replica's node is taken offline.
- **Interrupted switchover**: when the panel stops between the target's stop and its start, the
  next deployment drops the pending promotion (the target never served as primary) and starts
  the recorded primary again. Members on disconnected nodes are left for a later deployment.
- **Worker routes**: every D2 deployment pushes the config of every environment of the project,
  so Workers on all nodes switch to the new primary's address at once instead of at the next
  full sync.
- **Backups** dump over HTTP from a replica on an online node (never a `syncing` one), else the
  primary; the database token verifies on every member.
- **Across nodes**: the replication listener (gRPC 5001) is not the service port (HTTP 8080),
  so every member also publishes 5001 as an extra port (`RunContainer.extra_ports`): the agent
  picks a second fixed host port on the mesh address and returns it in
  `RunContainerResult.extra_backend_addrs`; the panel stores it in `instances.extra_backends`.
  East-west adds it to the member alias (`ProxiedService.extra_ports`, never to the slug), so a
  replica on another node dials `<slug>--m<primary>:5001` and the node's environment proxy
  forwards it to the primary's node. The listing and event paths never take an extra port for
  the backend port (container label `berth.extra_ports`). Agents advertise the feature in
  `Hello.extra_ports`; the registry refuses a `RunContainer` with extra ports to an agent
  without it (`ErrExtraPortsUnsupported`, "upgrade this node agent"), so a D2 member never
  starts half reachable, and a missing published address fails the member's start. Nodes
  without a D2 member need no upgrade. If Docker restarts a member onto another host port,
  `RunningContainer`/`ContainerEvent.extra_backend_addrs` carry the new address and the panel
  follows it for ports it already recorded.
- **Proven by**: `internal/agent/dbcontrol/control_test.go` (plans, token never in argv),
  `internal/agent/dbcontrol/libsql_docker_test.go` (real replication over TLS, fence,
  switchover, the probe with a live, fenced, disconnected and stopped primary),
  `internal/panel/deploy/cluster_libsql_test.go` (TLS run files, the replication port published
  and recorded, failover picks the most advanced replica, waits while a replica reaches the
  primary or a probe fails, fences the old primary),
  `internal/agent/eastwest/d2_replication_docker_test.go` (a replica on another network streams
  and forwards writes through an environment proxy on 5001),
  `internal/panel/d2/d2_test.go` and `internal/panel/api/worker_test.go`.

## Shared preview databases

PostgreSQL, MySQL, Redis, MongoDB and libSQL services the user creates run once in production
and, by default, once more for all of the project's pull request previews: in the project's
preview capability scope (`env_resources_<project>`, CAPABILITY-SCOPES.md), like D2. Each
database has a `preview_databases` row (migration 0045): `mode` `shared` or `environment`, and
a `gateway_port` from 7310-7373 that is unique in the project and never changes once assigned
(published URLs name it). No row is the per-preview mode databases had before; nothing was
migrated. `dbexternal` reserves 7310-7373, so no external port can take a gateway's place; an external
port given or requested in that range before the upgrade (any org) is skipped when a gateway
port is assigned, since Docker publishes on every address, bridge gateways included.

**Ownership and credentials.** The scope's copy has its own generated credentials (variables of
the database in the scope); production credentials never reach a preview. Linked services in a
pull request preview get `URLAt(kind, <db>.<scope>.berth.internal, gateway_port, scope
credentials)` (MongoDB adds `directConnection=true`: the gateway is the primary, discovering
members would bypass it; libSQL the scope's token). Production and the scope keep the ordinary
`<db>.<env>.berth.internal:<port>` URL (or its short `pro.env-<code>`/`env-<code>` name once
every node supports it, as for any service). The gateway hostname deliberately stays the
scope's legacy name: the agent maps it in `/etc/hosts`, so it never depends on DNS namespaces,
and a preview cannot use the scope's short name to reach the scope's network. Switching modes
treats a link holding either the short or the legacy per-preview name as that mode's value. A shared database never deploys into a pull request
preview (the store refuses it, 409); deploying a linked app there queues the scope's copy once.

**Reaching it without bridging networks.** Each preview keeps its own bridge. The panel pushes
pull request previews (only those, only of the database's own project, only shared databases
with links) an `EnvConfig.databases` entry: `{service_id, port, resource_environment_id,
backends}`. The agent's config server listens on that preview bridge's gateway IPv4 at the
port and forwards TCP to the backends; `BERTH-ISO-IN` accepts exactly
`-i <bridge> -d <gateway> --dport <port>`. RunContainer `database_hosts` lists the hostnames;
the agent maps them to the container's own gateway in `/etc/hosts` (only `*.berth.internal`,
IPv4, never loopback; Workers run as containers too). Production, other projects' previews,
other orgs and ordinary apps' environments get no entry, so their bridges have no listener and
the isolation drop applies; a container that knows the hostname or a short code resolves
nothing or reaches only its own gateway, and the database itself still checks the scope's
credentials. Backends are the scope's proxy instances (PgBouncer/ProxySQL/HAProxy) when it has
them, else the single primary member (none while a promotion is unconfirmed), never a replica.
A replicated Redis without a healthy proxy (forwarder mode) lists every member with
`redis_probe`, recorded primary first: the agent forwards to the member its persistent `ROLE`
probe reports as master (older agents dial the first reachable one, the recorded primary).
MongoDB elects primaries without the panel, so its entry lists every member with
`writable_primary_only`: per connection the agent sends `hello` on a separate probe connection
and forwards only to the member reporting `isWritablePrimary` (nothing during an election);
a loopback backend is only dialled on its own node, others over the mesh. A changed backend set
closes proxied connections so clients reconnect to the new primary; config pushes follow every
scope deployment, link change and mode change, and the periodic sync repairs a missed one.

**Lifecycle.** The scope is not a pull request: closing or expiring a preview, deleting an app,
redeploying or a node reconnect never touches the shared copy or its data. Reset is manual
(connect with the scope's credentials and drop what is not needed); there is no automatic
reset. A pull request copy from before a switch to shared keeps its volume and pin when the
preview is torn down (like D2's): it is never removed automatically.

**Switching** (`PUT .../preview-database`, owners): one transaction; rewrites only preview link
variables that still hold the previous mode's value, reports hand-edited ones; leaves
production, every preview copy and the shared data in place. Old agents (no
`ConfigStatus.database_gateway`) ignore the new fields: a preview on such a node cannot reach a
shared database (the name does not resolve) and never falls back to another address. Upgrade
agents before the panel.

## Org-shared databases

An owner can share a project's Postgres or Redis with the org's other projects (`PUT
.../org-share`, migration 0064 `shared_databases`), so one instance serves them all. Sharing is
org-scoped: permissions are org roles, and every id is loaded through `store.Org`, so another
org's database or service is "not found". A shared database gets a gateway port from 7310-7373
that is unique in the org and never moves while it is shared.

A consumer is an application of another project of the same org. `databases.Manager.Link`
accepts it only while the database is shared (`AddServiceLink` refuses a cross-project link
otherwise) and writes its variables in the consumer's production environment only; previews
never inherit them (rule 7). Postgres consumers get their own database and role through the
agent's `provision_app_db` (`t_shared_*`), never the instance's admin password; Redis consumers
get their own logical database index with the instance's password (a namespace, not a
boundary). The consumer's production `EnvConfig.databases` carries an `EnvDatabase` for the
shared database: the agents' database gateway, as for shared preview databases, listens on the
consumer's bridge and forwards to the database's production instances (its proxies, else its
primary). The agent needs no change: it already accepts a resource environment other than its
own. Backends and links re-push the consumers' production environments.

Every link of a kind writes the same unprefixed variable (`POSTGRES_URL`, `REDIS_URL`; a
template's prefixed bind too), and a deploy only fills in missing keys, so an overwrite would
stick. Across the project boundary an application therefore gets one database per kind:
linking a shared database is 409 (`LinkConflictError`, naming the other database) while the
application has any other link of that kind, and linking one of its own project's databases is
409 while it has a shared one. Two databases of one kind within a project keep the existing
last-link-wins behaviour. Before a production deploy `PrepareDeploy` restores a consumer's
missing shared Redis URL (from the instance's credentials at its index); a dedicated Postgres
role's password exists only in the variable, so a deleted one is logged and needs a new link.

Unsharing, deleting the database or deleting its project is 409 while a consumer is linked.
Deleting a consumer drops its link and its dedicated Postgres database; unlinking removes the
gateway address and the variables the link set in the consumer's production environment (a key
another link still sets is kept) and keeps the dedicated database and its data.

## 26. Project Workers

A `worker` service uses an editor source snapshot rather than Git. `worker_projects` points to
one immutable `worker_versions` document; saves compare the expected revision and hash sorted
files, dependency declarations and database mode. Deployments pin this SHA256 in `commit_sha`.
Automatic restarts retain the live revision; they never publish the current draft. Every query
is org-scoped. Project/service deletion cascades source versions. History lists at most the latest five revisions.
Source and lockfile blobs older than five are pruned transactionally, except the current draft
and revisions required by live/in-progress deployments. These safety references are pruned after
release. Previously published comparisons require retained snapshots; missing snapshots are not
reconstructed from drafts. Pruning releases SQLite pages for reuse, without automatic VACUUM.

Manual Worker previews use the project's `preview_idle_hours`, just like service previews.
Successful invocation updates activity; expiry reclaims instances and dedicated volumes. Explicit
resume restores only images already published in that manual preview, never unrelated services
or a newer draft. Shared capability data is retained until an explicit manual reset.

A Worker with `source.repo_url` is a Git full-stack app. Its immutable WorkerDocument has
`mode: git` and fixed database settings; its deployment SHA is a Git commit, never the
settings document hash. Manual deploys may resolve branch head; automatic restarts pin the
live commit and fail if none exists. The service source mode, repository and storage shape
cannot change through PATCH. GitHub repository selection uses org-scoped installation access.

Git app builds carry `worker_app` and database mode alongside ordinary Git fields. The agent
requires a validated `berth.json.worker`, a committed Bun lockfile and package manifest,
then creates a reserved `.berth` overlay in the checkout. The app retains its own dependencies;
the runner uses its bundled SDK. Build/install executes only inside BuildKit, with build
secrets mounted through the secret provider. Inline revision/lock pinning remains separate.
The Worker database is `none` or `libsql` (D2 or an external libSQL); local SQLite is not a
Worker mode (`workerbundle.ValidDatabase`, checked by the panel and again by the agent). No
Worker keeps data on its node: every Worker (inline, app or Git) gets no volume and deploys with
the service's own replicas and strategy, like any service, and may run predeploy
(`workers.ConfigureService`, enforced in `normalizeService`). A Worker created before this still
carries a `/data` volume; until it drops it once (PATCH `stateful: false, volumes: []`) it keeps
one replica, node pinning and recreate deployments. A document saved as `sqlite` may switch to
`none` or `libsql` once; the old file is not migrated. Managed libSQL links gate predeploy on a healthy live instance in the same
environment; waiting parks the deployment slot and honors cancellation/timeouts. The Git workbench displays repository and commit metadata instead of an editor.

New-build resource declarations and verified preview promotions reconcile before variable
resolution. The hook uses existing capability/storage managers with the deployment actor and
org scope; ensure attempts have value-free berth.json/deployment audit metadata. It creates
missing definitions/bindings, never edits/deletes existing ones. Provisioning readiness has a
bounded wait with the deployment slot parked. Queues and physical bucket names are isolated by
production/shared-preview scope; ordinary rollback and image reuse do not replay declarations. Git template installs
create the Worker, preview, encrypted variables and optional database in one transaction, then
queue deployments outside it. User variable input targets one explicit environment; generated
secrets and managed database credentials are independently generated in other environments.

Published-source comparison reads immutable revisions from each deployment's `commit_sha`.
Its default baseline is the previous successful deployment in the same service and environment,
using the existing paginated deployment history filtered to `live` and `superseded`. Failed,
cancelled and unpublished revisions are not automatic baselines. The read-only view renders
per-file changes and dependency/database declarations through the shared `@pierre/diffs` and
Highlights integration. Missing snapshots are errors, never empty files or the current draft.
This source comparison does not compare environment values, data, lockfiles or runtime images.

The CodeMirror workbench runs the official TypeScript Language Service in a lazy, same-origin
browser module Worker. Its virtual filesystem contains only the current project's draft files,
bundled TypeScript/Bun declarations and declarations generated from the platform SDK sources.
The compiler is excluded from the main UI bundle. Completion, diagnostics, hover and definition
requests carry a source revision; stale responses are discarded and project disposal terminates
the Worker. Analysis never executes source or fetches third-party declarations. Optional platform
environment-name hints contain no values. No server-side language process or API is required.
Same-project definitions open in the source editor. Bundled platform SDK declarations can be
requested on demand and shown in a read-only viewer; they never enter the draft or deployment
snapshot. The workbench's CodeMirror decorations, hover signatures and readonly declaration
viewer reuse the same Highlights engine as the rest of the SPA. CodeMirror's language parser
still supplies editing behaviours such as folding and indentation.

Build messages carry bounded Worker files, dependencies, revision, database mode and bun.lock.
The shared `workerbundle` validator is applied by panel and agent. The agent writes a private
build context and supplies fixed Bun/SDK/runtime files. Worker builds and runtime use Bun
1.5.0 with an immutable multi-platform image digest; CI uses the same Bun version. Existing
Worker images retain their runtime until rebuilt. No tenant code executes on the panel or
agent host. Bun install disables lifecycle scripts, returns a bounded lockfile from BuildKit,
and subsequent builds use frozen install. The lock is pinned once; concurrent conflicting
locks fail the deployment. Source-only edits inherit the prior lock. Worker builds receive no
Git credentials or build-time application secrets. Old agents fail closed when they cannot
return a Worker revision and dependency lock.

Each replica runs one Bun process by default, with native file routes, request-local state and
process-local runtime state. The image starts `.berth/main.ts`, which loads the runner in place, or
with `WORKER_PROCESSES` > 1 supervises that many runners sharing the port through SO_REUSEPORT
(the supervisor never imports tenant modules; a runner that dies within 10 s of its start, or
repeatedly, ends the container). `WORKER_MAX_CONCURRENCY` bounds the HTTP requests of one process
(503 above it; health and signed events exempt). The runner lifts Bun's 10 s idle timeout for every
request it accepts. `ctx.upgradeWebSocket` sends the handshake at the call, not from the returned
Response, so interceptors may rebuild the response. Same-project `@/` imports are normal module calls. The root
interceptor and lifecycle contract, method selection and system endpoints are documented in
[WORKERS.md](WORKERS.md). The system health/event endpoints bypass HTTP interception. Native
Bun executes TS directly; there is no tenant install or binary compilation during requests.

Worker deployment reuses ordinary quota, registry, gVisor-when-available, networking, variables,
logs, domain, preview and deployment machinery. Fixed port 3000; no volumes, so overlapping
versions share only remote state (D2/libSQL, KV, S3). Image promotion reuses the selected live
preview image without copying data or variables.
The debug API forwards bounded HTTP only to a selected live managed instance through the
existing agent InvokeHTTP SSRF guard, never a client-provided backend address.

The optional document SDK translates a bounded Mongo-like subset into parameterized SQLite
JSON queries and atomic updates. Local Bun and remote libSQL adapters share query semantics;
local adapters default to WAL/FULL. Workers use the libSQL adapter; the Bun adapter is for Bun
processes outside Berth. Collections are query namespaces, not tenant ACLs. Existing project KV,
Cron, Queues/Alarms and S3 integrations remain unchanged.


## Database import

Loading a dump into a PostgreSQL, MySQL or MongoDB service (`internal/panel/dbimport`,
`internal/agent/dbimport`, `internal/dbdump`; API in docs/API.md "Database imports").

```
browser ──PUT chunks──▶ panel staging file ◀──GET (guarded)── URL source
                          <data-dir>/imports/<org>/<import>.dump
                          inspect: compression, format, versions → pre-flight
start ─▶ [backup first: backups.Run, wait for succeeded]
       ─▶ OfferImport(node, open file) ─▶ RunImport{transfer_id, token, format, ...} ─▶ agent
agent ──FetchImport(transfer_id, token)──▶ panel streams the staged bytes (1 MiB chunks, sha256)
agent: decompress (gzip/zstd) ─▶ docker exec -i <db container> timeout -s KILL N <client> (stdin)
agent ──LogChunk{IMPORT} (redacted, capped)──▶ panel log tail ─▶ GET import (polled by the UI)
```

- **Staging.** Uploads are appended at an explicit offset (resumable, idempotent per chunk); a
  URL is fetched by the panel with no proxy, the dial guard `outbound.PublicGuard` on every
  connection (private, CGNAT/mesh, link-local/metadata, reserved and panel-host addresses are
  refused after DNS, so rebinding does not help), redirects re-checked and capped, and the
  optional auth header held in memory for that download only (dropped on a cross-host redirect,
  never stored, logged or audited). The history keeps the URL without query or user info. Files
  sit under the data directory but outside the recovery archive's allowlist; the janitor removes
  orphans, fails imports a restart interrupted (downloads, runs; uploads resume, and a fully
  uploaded file is inspected) and discards
  unstarted ones after 24 h. A `running` row without a staged file (a restore or panel move does
  not carry it) is closed as "outcome unknown" when the user cancels it. One unfinished import per database (a partial unique index, and a
  manager lock around the check) plus three limits bound the disk, since staging shares it with
  the panel's database: a per-org quota, a panel-wide cap, and a free-space floor
  (`--import-org-max-bytes`, `--import-total-max-bytes`, `--import-min-free-bytes`). Usage is the
  staged files plus what declared or announced sizes will still write; it is checked at create,
  on every upload chunk (free space) and every 64 MiB of a download. The URL guard's "panel host"
  includes the configured public IP, which cloud NAT keeps off every interface. A zip's central
  directory is checked (entries, size, position) before `archive/zip` allocates it.
- **Stopping.** Cancel before `RunImport` is sent cancels the run (a backup wait ends). After,
  the panel sends `StopStream` and the import stays `running` (phase `canceling`), the database
  locked, until the agent answers: the agent closes the client's stdin without the plain-SQL
  `COMMIT`, sends SIGKILL to the exec process and its descendants in the container's cgroup
  (`docker.KillExecTree`; Docker has no exec kill API), and waits until Docker reports the exec
  ended. Without host PID visibility (gVisor) the kill fails and the in-container `timeout(1)` is
  the bound. A client that already applied the whole dump and exits 0 is reported as succeeded;
  one whose end cannot be confirmed, or a lost session after dump bytes were delivered, is
  recorded as failed with "outcome unknown", never as canceled.
- **Version match without node tools.** The client runs inside the database container itself
  (the primary, `databases.MemberInstance`), through the Docker exec API with an argv slice and
  stdin attached; credentials go through the exec environment (`PGPASSWORD`, `MYSQL_PWD`) or a
  0600 file (`mongorestore --config`), user-chosen names are validated identifiers that cannot
  turn into libpq connection strings, and `--` precedes the MySQL database positional.
  `timeout(1)` bounds the client even if the agent goes away.
- **Atomicity.** Plain SQL for psql is wrapped in `BEGIN;` … `COMMIT;` by the agent, and the
  `COMMIT` is written only after `FetchImport` ended with a matching SHA-256 and the decompressor
  saw a clean end; a cut stream closes stdin without it and the server rolls back.
  `pg_restore` runs with `--single-transaction`. MySQL (DDL autocommits) and MongoDB cannot be
  atomic: the UI says so and offers the backup first.
- **Engines plug in** through `dbimport.Importer` (agent: argv and stdin framing per kind) and
  `dbdump.Formats` (panel: which formats a kind takes, detection). Redis RDB, `pg_dump -Fd` and
  `mongodump --gzip` are recognized or documented but not importable yet.
- **Redaction.** Client output passes the agent's redactor (credential values and their encoded
  forms) before it leaves the node; the panel scrubs the command's credentials and token again
  before storing the error or the 64 KiB log tail.

## Database point-in-time recovery

PostgreSQL databases can be restored to any moment inside a window (`internal/agent/pitr`,
`internal/panel/backups/pitr*.go`; API in docs/API.md "Point-in-time recovery"; design and the
reasons for the choices in docs/proposals/database-pitr.md).

```
database container (official image, unchanged)         agent of the primary's node            object storage
┌──────────────────────────┐  replication protocol  ┌──────────────────────────────┐
│ postgres primary         │───────────────────────▶│ WAL archiver (in-process)    │──▶ pitr/wal/<tli>/<segment>.gz
│  physical slot berth_pitr│  backend port binding  │  heartbeat transaction / 30 s│    pitr/wal/<tli>/<segment>.partial.gz
│                          │      moby exec         │                              │
│ pg_basebackup -D - -Ft ──│───────────────────────▶│ gzip + multipart upload      │──▶ pitr/base/<time>/base.tar.gz, meta.json
└──────────────────────────┘                        └──────────────────────────────┘
```

- **Nothing is archived from inside the container and no storage credential enters it.** The
  agent follows the primary over the replication protocol (`pgconn`; the address is the
  backend port binding it finds on the managed container itself, like the database browser)
  and keeps the physical slot `berth_pitr`. Streaming always starts at a segment boundary
  (a restore reads segment files as they are; PostgreSQL refuses one that starts with
  zeros). A full segment is uploaded as `<name>.gz` and its `.partial.gz` removed; the
  unfinished one is overwritten every 60 s when it changed. The slot's flush position is the
  last uploaded byte, so the primary recycles WAL only after it is in storage.
- **The recoverable time is exact, not estimated.** A target time is reached by stopping at the
  first commit record later than it; with none in the archive PostgreSQL refuses to finish. The
  archiver therefore commits a tiny transaction (`pg_current_xact_id()`) every 30 s and
  records its start time with the position after its commit; `recoverable_until` is the start
  time (minus one second) of the newest heartbeat whose commit is archived. A busy or idle
  database both keep it moving.
- **The primary's disk is protected.** The member script sets `max_slot_wal_keep_size=4096`
  (`databases.PitrMaxSlotWALKeepMB`); an archiver that finds `-1` (a database deployed before
  this release) refuses to create its slot and says to deploy again. A stalled archive makes
  PostgreSQL invalidate the slot instead of filling the disk. The archiver then makes a new
  slot, records a **gap** (`pitr_gaps`, from the last archived position to the new start) and
  the panel takes a base backup at once. The same path handles a failover onto a server that
  never had the WAL. A promoted primary's new timeline is followed (the server ends the old
  one; the history file is uploaded and streaming continues on the new timeline from the
  start of the segment the switch is in).
- **The panel drives it every minute** (`Manager.PitrTick`, started with the backup
  scheduler): it sends `PitrArchive ensure` to the node of the current primary with the last
  archived position as the resume hint (an agent restart brings the archiver back this way;
  a changed storage key or credentials replace it; a moved primary gets `stop` on the old
  node first), stores the answer (`database_pitr`), records gaps, runs the daily base backup
  (a failed one is retried after an hour and notifies `backup.failed`), applies retention
  hourly (`pitr.go` pitrRetain: keep the newest base that started before the window opens
  and everything after; WAL stored before it started goes) and raises or clears
  `database.pitr_lag`. The command is idempotent and answers with the archiver's status, so
  no unsolicited report channel is needed; panel downtime does not stop archiving.
- **Ranges and bases** are pure functions of the stored rows (`pitr_plan.go`): a base backup
  is restorable from its end time up to the archive's end or the first gap after its start; a
  gap splits the range; a restore uses the newest base that reaches the target.
- **A restore is always a new database** (`pitr_restore.go`). The panel creates the service
  (same catalog version, size and role/database names, a new password) and pins its volume to
  the node; the agent builds the volume through the volume import path a node move uses, from a
  tar it writes while reading the base backup and the WAL from storage: the base files, then
  `berth-restore/wal/` (partial segments padded with zeros) and `berth-restore/target`.
  The deployment then starts the member script, whose restore branch (`postgresMemberScript`)
  arms `recovery.signal` on the first start, passes a fixed `restore_command` (a local copy)
  and `recovery_target_time` read from the file after a strict UTC-timestamp check,
  `recovery_target_action=promote`; after promotion the signal is gone and a restart does not
  recover again. The panel polls `pg_is_in_recovery()` through the agent, then the agent sets
  the new password (statement on stdin, never argv) and deletes `berth-restore/`. A restore
  that was replaying survives a panel restart; one that was building its volume is failed.
  The restored database archives on its own, in its own prefix, when the source did.
- **Security.** Storage credentials exist in the panel (sealed) and in agent memory only. Every
  command is a fixed argv or the replication protocol; the only user-controlled values are the
  target time (validated twice, see above) and the new service's name (the service name rules).
  Every id loads through `store.Store.Org(orgID)` (cross-tenant tests in
  `store/sqlite/pitr_test.go` and `api/pitr_test.go`), object keys carry the org id, the
  endpoint goes through the backup `netguard` policy and errors are redacted by the agent and
  scrubbed by the panel.
- **Verified where.** `internal/agent/pitr` tests run a real PostgreSQL cluster built from local
  binaries (skipped where `initdb` is missing): WAL equality with `pg_wal`, resume, storage
  outage, an invalidated slot, and a whole base backup, archive and restore to a target time
  through the exec path, including the password change. The member script's restore branch is
  tested as a shell script (`databases/pgrestore_test.go`). What needs real hosts: gVisor under
  Docker and Podman, the node's port bindings and a real S3 target (see the proposal's status).

## Native database workbench execution

The existing fixed `/data` browser is retained. `/services/{service}/query` is an explicitly
approved extension for SQL execution (API.md, SQL execution), limited to PostgreSQL, MySQL
and libSQL. The HTTP handler resolves service/environment/instance through the org store,
requires session/CSRF and member role, and enables writes only for owners with explicit
confirmation. It records a value-free request audit before sending the independent
`DatabaseQuery` mTLS command. No request may supply a destination, credential, shell command
or filesystem path. SQL travels in the protobuf and native database protocol/JSON body.

The existing dbbrowse Runner validates all four container ownership labels and reads only
that container's published backend binding and environment credentials. It shares the
per-container concurrency gate with browsing. PostgreSQL uses pgx's low-level pgconn extended
protocol with text results and an explicit READ ONLY transaction. This avoids linking the
high-level Go type codecs into the agent; NULL stays null and other values retain PostgreSQL's
text representation. MySQL uses native preparation (multiStatements disabled,
local file loading disabled), READ ONLY transactions and the generated app account.
PostgreSQL resolves pg_catalog before public. libSQL receives a freshly minted 1-minute ro
or confirmed-write rw token, never a fallback admin token. Input validation permits a
conservative single data-statement subset and a small read-function allowlist, refusing
transaction/admin/file/client commands; it supplements database enforcement. This trusts
existing database objects/extensions: read-only transactions are not an external-effects
sandbox for hostile database administrators or their functions/operators/views.

Browsing and SQL can name another database of the instance (Postgres, MySQL, MongoDB, a Redis
index). The name travels as data: a connection parameter, `PGDATABASE`, a `SELECT`, or a JSON
string in the fixed mongosh script. An agent announces `Hello.db_select`; the panel refuses to send
a name to one that does not, since it would silently use the default database. Connections to a
chosen Postgres database are not pooled, so they do not block its `DROP DATABASE`.
Because an org-shared instance also holds databases of other projects, the panel checks each name
against `service_links` and the caller's role in the project it was created for, and filters the
list the same way. `foreign_redis_indexes` keeps the owner of a Redis index after its link is gone,
because unlinking keeps the keys; Postgres needs no such record, as `t_shared_` names are refused
without a link. MongoDB's system databases are refused by both the panel and the agent.

Query queue time consumes a 10-second session-bound budget. StopStream cancels queries even
while queued; HTTP cancellation sends it, and disconnect cancels the agent session. Native
connections have an 8-second deadline and 1 MiB inbound transfer budget; final responses cap
at 512 KiB/200 rows. libSQL response reads cap at 512 KiB. The PostgreSQL driver refuses any
protocol message over 512 KiB before allocating it; the MySQL driver has no read limit, so a
read can still allocate one packet (up to 16 MiB) before the inbound budget cuts it. These are
managed database servers, not arbitrary untrusted network endpoints. A read that runs past
the byte budget or the inbound budget after some rows are in hand returns those rows with
`truncated: true` and abandons the rest of the result (the connection is closed, which ends
the read-only transaction) instead of failing; a first row or value over the budget is
`result_too_large`. Writes never take this path: they fail without committing.
PostgreSQL additionally enforces server statement/lock timeouts.
MySQL/libSQL client disconnect cannot guarantee immediate server-side interruption of all
operations; no execution success or rollback is inferred from cancellation.

SQL commands and rows are never cached by the dispatcher, and the registry never replays
DatabaseQuery after send failure or node disconnect. Writes commit before success is sent;
missing/failed/oversized results after execution may have started are explicitly
write_outcome_unknown, with retry disabled. Trusted agent rejections before execution
(invalid request, busy container, unavailable instance) retain their distinct error codes.
Browsing and SQL use separate per-user minute budgets (120 and 60), independent of secret
reveals; throttled responses include Retry-After. Audits hold only request metadata; engine errors are replaced with
fixed messages. No SQL history or row values are persisted by this feature.

Object storage sources and buckets outlive consuming services. Service deletion revokes only
that application's credentials and releases legacy ownership markers; it retains source services,
buckets, replicas and other bindings. Preview removal does not purge the shared preview scope.
Explicit preview reset empties source buckets only and retains destinations' existing copies.

## Node cleanup

`internal/panel/nodecleanup` owns platform-wide node maintenance. Settings live in
`node_cleanup.settings` in the system settings table; schedules are disabled by default.
System settings → Node maintenance supports daily or selected-weekday runs at a fixed time in the
panel's local timezone (default 03:00), plus an explicit run-now operation. A persisted
`node_cleanup.last_slot` prevents a minute from being dispatched twice. Manual and scheduled
runs share one running guard; agent cleanup also has its own guard and does not occupy an
ordinary deployment command slot. Each node has a ten-minute command timeout. The last result
is persisted separately under `node_cleanup.last.<node ID>`, including warnings and orphan
volume candidates. Disconnected nodes and agents without the new command are reported explicitly.

Before dispatching to each node, the panel computes the image keep list and valid service/environment volume
prefixes through `SystemStore.RetainedImages` and `VolumeScopes`. If either lookup fails, it
must not dispatch a cleanup with incomplete protection data. Images of nonterminal and live
deployments, any deployment with a starting/healthy/draining instance, and the newest N
superseded deployments per organization/service/environment are protected. N defaults to 3
and accepts 1–20. The SQLite and memory implementations preserve the same policy.

The agent uses Moby and BuildKit clients; no host shell commands are involved. It removes
only exited/dead managed deployment instances whose images are no longer protected, retaining
job containers, BuildKit daemons, and stopped previews using a retained image. Image deletion
retains every image used by any running or stopped container, pinned platform images, the
panel keep list, and images created within the last hour. Deletes are non-forcing and do not
recursively prune parents; no blanket dangling prune bypasses these guards. An image with several
tags is removed tag by tag, never forced (removing it by ID is refused while more than one tag
points at it), the image going with its last tag; an untagged image that several repositories
reference by digest is removed reference by reference the same way, and any other untagged image
by ID. Docker
conflicts are skipped. The one-hour grace period reduces the window in which a deployment created after
the panel snapshot could lose its new image; it does not make cleanup and deployment one
transaction. Image byte totals are measured from Docker disk usage before and after cleanup.

### Node disk protection

Heartbeats carry `disk_total_mb` and `disk_free_mb` (an agent that reports total 0 is never
treated as low). `internal/panel/diskguard` holds the one threshold: free below
max(5 GiB, 10 % of the disk), but never above 25 % of it, so a small disk is not low all the
time. Three things use it.

- Placement treats a low disk as a tie-break, never a filter. Replica spreading (and, in
  region mode, region spreading) come first; among candidates equal on those, a node with
  enough free memory for the request wins, then a node that is not low on disk, then the node
  that runs the service (`Constraint.Prefer`), then the most free memory. The same order holds
  in `Place`, `Spread`, the region spread and `ReservePlace`, so a low node never collapses
  replicas onto one node and never beats a node that fits the memory. Work pinned to one node
  (volumes, external access, the image's only copy) has no other candidate and stays. When the
  chosen node is low, the run adds a timeline warning (`run.warnLowDisk`).
- The panel starts an image-only cleanup (`nodecleanup.Manager.CleanImages`) on a connected
  worker below the threshold, only while node cleanup is enabled (Settings > node cleanup;
  off by default). With it disabled the guard deletes nothing: it logs that cleanup is
  disabled, and the `node.disk_high` alert is the only signal. When enabled the request is the
  scheduled run's image step with the same scope (every unused image outside the keep list), at most once per node per 30 minutes (`diskguard.Guard`,
  checked every minute). It sends the scheduled run's keep list (live, in-flight and the last N
  successful deployments) and prunes images only, and does not replace the stored last result;
  every attempt is recorded per node (time, images removed, bytes, error; system setting
  `node_cleanup.early.<node>`) and returned as `early_cleanups` by `GET /platform/node-cleanup`.
  The agent's rules are unchanged: an image younger than an hour stays, but the age is the
  image's own build time (`Created`), not the time the node pulled it; an old image pulled just
  now is protected only by the keep list, which holds every non-terminal deployment's image as
  soon as the run records it. The existing `node.disk_high` alert (off by default) is the
  notification; no second alert kind exists.
- `GET /nodes/resources` returns the disk figures.

Placement also prefers, among candidates that spreading treats as equal and that fit the memory
request (same replica count, and in region mode the same region rank), the node that runs the
service's current instance (`scheduler.Constraint.Prefer`, set by `run.place` from the old and
leftover instances), after the disk tie-break and ahead of the node with the most free memory.
It never overrides spreading, regions, memory fit or a pin, in `ReservePlace` as in `Place`.

A queued deployment records why it waits (`Orchestrator.noteQueued`: the global concurrency
limit with its numbers, another deployment of the same service running, or a stop/delete of the
service in progress), once per reason. In `starting` the timeline shows the pull
(start and end with the duration), the container creation and the wait for the health check.

BuildKit cache pruning visits each organization's idle daemons (production and preview) under its preparation lock,
skips active builds, and applies the configured per-daemon keep capacity (zero means all unused
cache). A stopped idle daemon is started temporarily and stopped again afterward. Temporary
directory cleanup is limited to `berth-src-`, `berth-plan-`, and `berth-app-` directories older
than 24 hours; the agent enforces a minimum six-hour threshold. Independent step failures are
returned as warnings so the other cleanup steps can finish.

Container log retention (`log_days`, default 30, and `log_mb`, default 30) applies per service
instance and job container. The panel passes the size to `RunContainer`, where it becomes the
json-file cap of new containers. Each cleanup run passes both limits; the agent inspects each
container's log path and, counting from the newest file, deletes rotated files past either
limit together with every older one, and empties the active file in place when it was last
written before the age limit or alone exceeds the size. Docker keeps appending to the emptied
file. Log files the agent cannot reach (Docker Desktop's VM, rootless daemons) are reported as
one warning.

Volumes are never deleted by scheduled or run-now cleanup. Only Berth service volumes whose
names match `berth-<org>-<service>-<environment>-<name>`, have no container mounts, and have no
currently valid service/environment prefix appear as orphan candidates. Deleting services
and archived/archiving/deleted environments do not contribute valid prefixes. BuildKit and
other platform volumes are excluded. A platform admin may delete a reported candidate only
by confirming its exact name. The panel rechecks the current scopes before sending the command;
the agent validates its service-volume form and checks all container mounts again under the
volume lock, then asks Docker to remove it without force. Docker provides the final in-use
check. Settings changes, explicit runs, and manual volume deletion are audited without secrets.
### Storage page

System settings → Storage reuses this package (`nodecleanup/storage.go`) and the agent's cleanup
code. Two agent commands were added (PanelMessage 58/59, CommandResult 32/33) instead of a dry-run
flag on `NodeCleanup`, so an older agent rejects a preview ("unknown command", shown as
`agent_too_old`) rather than ignoring the flag and pruning.

`StorageReport` is read only. The agent makes one Docker disk usage call (verbose: API 1.52 returns
items only on request), one container list and one inspect per container for its json-file log path;
buildkitd state volumes are the build cache, and BuildKit's own du API (through the existing
`dial-stdio` exec, five seconds per daemon) gives what is reclaimable on running daemons; a stopped
daemon is not started, its whole volume counts as reclaimable. Temp dirs are measured on disk; the
disk is `statfs` of Docker's data root, or the agent data dir when that is not reachable, and
`other` is the used space nothing else explains. Images are counted by unique size, in-use images as
the rest of Docker's layer total, so shared layers count once. Attribution: container
`berth.org`/`berth.service` labels, the `berth/<service>` tag and `berth.org` label of locally built
images, and the service volume name. Reclaimable figures use the same predicates as cleanup. The
agent caches a report for 30 s per protection list and serializes measurements on a mutex of their
own (the cache fields have a short-held one), so a cleanup holding the cleanup mutex never waits
for a measurement. The panel caches per node for a minute, answers expired entries at once and
measures again in the background (one measurement per node at a time, tracked by the manager's
wait group, always asking the agent for a fresh one); only a node never measured, or a forced
refresh, waits up to 15 seconds. A failed refresh keeps the last numbers with `refresh_error` and
is not retried for a minute unless forced. Both caches carry a generation that a cleanup bumps: a
measurement that started before the cleanup returns its result to its caller but does not store
it, and the agent dates a report by when its measurement started. A forced
refresh within ten seconds of the last measurement is answered from cache. Neither command takes
an ordinary command slot. Volumes of the project resources environment (`env_resources_prj_<id>`,
a three-part id) are attributed to their service but match neither the agent's nor the panel's
deletable service volume form, so they are never orphan candidates.

`StorageCleanup` runs the existing steps (`prunable` images, log retention, `PruneCache`,
`PruneTempDirs`) with a dry run that changes nothing and a service scope (org and service ids) that
filters images and container logs; build cache and temp dirs are node-wide only. The build cache
step keeps `build_cache_keep_gb` per daemon like scheduled maintenance, and its preview estimates
`min(unused, size - keep)` per daemon from the last report's state volumes. Image deletion keeps
every rule above (any container, running or stopped, keep list, pinned, one-hour grace, non-forcing,
no parent pruning). A real run takes the agent's cleanup mutex and the panel's maintenance guard; a
preview takes neither. Volume deletion is one named volume per request, confirmed by its exact name:
the panel rechecks current prefixes, the agent inspects the volume and checks the service volume
form, the scope, the buildkit label, the fresh prefix list and all container mounts, then removes
it without force. No container create path takes the agent's volume lock; Docker's reference count
(the non-forced remove fails for a volume any container uses) is what protects a volume a
deployment starts using meanwhile. The size comes from the last report (-1 if none). A refusal (not
an orphan) is 409; a Docker failure is 502. The panel's node timeout (11 minutes) exceeds the
agent's 10-minute cleanup budget. Database backups live in object storage and are never touched. Scheduled cleanup
stays the node maintenance schedule above; the page links to it.

## GitHub Actions build executor

[Actions build setup](ACTIONS_BUILDS.md) describes the operator configuration and current limits.
The remote executor is opt-in for GitHub-connected Git services. It dispatches trusted workflow
code on the default branch with a separately pinned source SHA. Two dispatch strings,
`berth_build_id` and JSON `config`, carry build parameters; panel variables and credential values
never enter them. Every preview disables cache and production secret mapping. The reusable
workflow separates the selected build runner from a fresh GitHub-hosted publish job. The latter
owns package-write/OIDC permission, does not run source code, and reports the image digest.

`remotebuild.Manager` exposes `Ensure`, `Poll`, `Cancel`, `Consume`, `Run`, `Handler` and
`WorkflowRun`. It inserts an org-scoped intent before dispatch, then records a correlated Actions
run. Recovery searches the exact build run-name/event/path/repository instead of redispatching
an ambiguous intent. The periodic reconciler also observes remote failure, deadline and local
deployment cancellation. Safe transient dispatch rejections are currently reconciled until the
deadline rather than retried; external-trigger builds are not implemented.

The orchestrator releases its execution slot while retaining service/environment serialization
for a remote build. Accepted callbacks produce `artifact_ready`; after durable image handoff,
`Consume` marks the remote record consumed and normal image deployment resumes. Images are
always pinned by digest. Private pull credentials are org-scoped and sealed, and only travel to
the agent. Updated agents must inspect `org.opencontainers.image.revision` and return matching
`verified_revision` for the requested `expected_revision`; missing proof fails closed. Current
orchestration requests `linux/amd64` because node architecture metadata is not yet available.

The public callback uses GitHub OIDC, not session authentication. After the system build-to-org
lookup, all tenant reads are scoped. JWT binding, current preview/deployment checks, replay-token
insertion and artifact acceptance are validated transactionally. A newer deployment, changed PR
head, pending approval or removed environment prevents handoff. The runner claim describes the
publish job and must be `github-hosted`; build-runner fork authorization is enforced at dispatch
and by the trusted reusable workflow. Tokens are retained through verifier clock skew. Exact
accepted duplicates are idempotent; failed/cancelled/timed-out/superseded records never revive.

Store updates currently use status CAS, with a fresh transactional row read and bounded local
build locks. One manager is shared by the process. A revision/attempt CAS is needed before
supporting independent concurrent panel writers. The migration sequence on this branch uses
0035 for DuckDB, 0036 for remote builds and 0037 for the feedback outbox.

## Platform accounts, invitations and Resend

Migration 0038 adds org-scoped `invitations` and system `password_resets`. Invitations are
email-bound and valid for seven days; reset links last one hour. Both store SHA-256 token
hashes only. Pending invites are unique per org/email; renewal rotates the token, revocation
and acceptance make it unusable. Public lookups use `Store.Org(orgID)` plus the token hash.
Account/membership creation and invite consumption commit atomically. Existing users must
verify their password and existing roles are not elevated by an old invitation.

The `account_policy` system setting disables public signup by default. Enabled signup creates
an ordinary user and a separate org using the existing default quota rules. It cannot run
before setup. Only first-org owners manage signup, platform users, password-reset links and
mail configuration. User-chosen password resets atomically consume the token and revoke all
sessions; login/session creation checks the authenticated password hash inside a transaction
so a login racing with a reset cannot recreate an obsolete session. Terminals recheck too.

`internal/panel/mailer` reads the `platform_mail` system setting at send time. Resend is the
only UI-managed provider. Its API key is sealed by `internal/panel/secrets` with the master key
and dedicated AAD (`system:resend-api-key`); no API reveals it. Requests go only to the fixed
Resend HTTPS endpoint, with timeout and redirects disabled. Errors discard provider bodies.
Enabled Resend configuration also serves org email notifications; existing SMTP flags remain
a compatibility fallback for notifications. Disabling UI mail does not alter legacy flags.

The sidebar separates infrastructure under Platform (domain, HTTPS/DNS and certificates)
from Git settings (platform App setup, installation and repository authorization, team binding,
and platform release access) and System settings (registration, users, email and node maintenance).
Git settings lives at `/o/$org/settings/git`; legacy GitHub settings URLs redirect there,
preserving callback outcomes. Creating an App never implies installation or repository access.
Platform and System settings use persistent tabs
and settings-shaped loading skeletons. The SPA uses `/invite` and `/reset-password` fragment links and removes their fragments after
reading. Tokens and generated links stay in local component state; no query cache or browser
storage persists them. Email links use the trusted configured public panel URL. Failed email
is distinct from successful link creation, and successful provider acceptance is not claimed
as inbox delivery. Authenticated writes retain CSRF, public actions share login abuse limits,
and sensitive admin actions are limited per user and audited without values.

## Account security

Migration 0069 adds `sessions.auth_at` and the system tables `webauthn_handles`, `passkeys`,
`sso_identities` and `auth_flows` (users are not tenant data, so these live in
`store.System()`). Every sign-in (password, passkey, SSO) marks its session authenticated; a
step-up (password or passkey) marks it again. Changing the sign-in email, adding or removing a
passkey and linking or unlinking SSO need an authentication within `auth.StepUpWindow` (10
minutes), else `reauth_required`. A password change proves the current password instead and, by
default, deletes the other sessions and revokes CLI grants in the same transaction as the hash
compare-and-swap. Removing a passkey or SSO identity counts the remaining sign-in methods
(password, passkeys, identities of enabled providers) inside the deleting transaction and refuses
to remove the last one.

Passkeys use go-webauthn. The RP ID is the request's hostname when it is one of the panel's
names (`panelurl.Provider` hosts/origins, `--panel-url`) or a `localhost` name; IP addresses have
no passkeys. Registration requires a discoverable credential with user verification, no
attestation. The user handle is 64 random bytes per user, never the id or email. Ceremony
challenges are single-use `auth_flows` rows (5 minutes) bound to the user and session where one
exists. Login is usernameless (conditional UI supported); the assertion's user handle selects the
account, then the login limiter applies to that account's email as for a password, and a sign
counter that does not advance is refused.

SSO (`internal/panel/sso`) supports Google (fixed issuer) and one generic OIDC provider, set by
platform admins in the `platform_sso` system setting. Client secrets are sealed with the master
key (AAD `system:sso-client-secret:<provider>`) and never returned; views show `last4`. Flows use
the authorization code with PKCE S256, state and nonce; the state's hash keys an `auth_flows` row
(10 minutes, consumed once) and an HttpOnly `berth_sso` cookie binds it to the starting browser.
The ID token's signature, issuer, audience/azp, expiry and nonce are verified. Identities are
keyed by (provider, issuer, subject) and are created only by a signed-in, recently authenticated
user linking one; sign-in never creates users or matches emails. Redirect URIs use the configured
panel URL, so flows started on another panel host are redirected there first.

### Two-factor sign-in (TOTP)

Migration 0097 adds `user_totp` (one row per user: the shared secret sealed with the KEK through
`Box.SealUserSecret`, AAD `berth-user-secret-v1|totp|<user>`; `enabled`; `last_step`, the newest
accepted time step) and `user_recovery_codes` (`(user_id, code_hash)`, `used_at`; hashes only,
`SHA-256` bound to the user, over 60 random bits). Both are system tables with `ON DELETE
CASCADE`. `auth/totp.go` implements RFC 6238 on the standard library (SHA-1, 30 s, 6 digits,
±1 step); every candidate step is compared in constant time and a step at or before `last_step` is
refused. `AcceptTOTPStep` is a single `UPDATE ... WHERE last_step < ?`, so concurrent requests cannot
both spend one code. An unconfirmed enrollment (`enabled = 0`) is replaced by the next start and never
takes part in sign-in.

Sessions come only from `startSession`. The first-factor-only paths (password, emailed code) call
`challengeIfTwoFactor` first: with two-factor on they store a `login_2fa` `auth_flows` row (5 minutes,
single use, carrying a fingerprint of the password hash and a miss counter) and answer with the
challenge instead of cookies; `POST /auth/login/2fa` consumes it, so guesses are serial, and puts it
back with `misses+1` after a wrong code (burned at five) or unchanged after a rate-limit refusal.
Code attempts are charged to a per-user limiter (10 per 15 minutes) and, for sign-in, to the login
limiter's client and email budgets. Passkey sign-in (user verification is required at
registration) and SSO (the identity provider's own MFA) deliberately skip the second step; invitation
acceptance by an existing account takes the code in the same request. A password reset keeps the
enrollment (an authenticator cannot sign in alone, and removing it would let a mailbox take over the
account) while still removing passkeys and SSO bindings. Disabling, regenerating and enrolling need a
recent authentication; disabling and regenerating also a valid code. A platform admin can remove
another user's enrollment (audited, step-up, not for their own account). No secret, code or recovery
code is logged or audited; audit entries carry only the user id.

## Template format additions

`category` (optional) is one of `templates.Categories`; the web picker filters by it and uses it
for the icon of a template whose `icon` is unknown. Variables may be derived: `generate: bcrypt`
with `from: <other variable>` (`Template.Resolve` resolves plain variables first, then derived
ones, so a typed password is hashed too). The built-in catalog and custom installs
(`POST .../custom-template`, platform admin) are decoded strictly; the remote catalog is decoded
without `KnownFields` (`loadWith(fsys, false)`) because its integrity is the signed pointer plus
the catalog sha256, and its content is already validated by the catalog repository's CI with the
strict loader. An older panel therefore ignores fields a newer catalog adds instead of rejecting
the whole catalog; a field with behaviour (not just metadata like `category`) still needs the
panel to ship first.

## Template databases

A compose template may declare more than one managed database (`internal/panel/templates`:
`Template.Databases`, each a `{name, kind, replicas, link_to, env_prefix, bind, pool_mode, image}`). The legacy
singular `database` field still works unchanged: `load` normalizes it into a one-entry
`Databases` with `env_prefix: DB, bind: new`, so every installer reads only `Databases` and the
existing catalog templates retain their installation semantics (same services, same `DB_HOST`/`DB_PORT`/
`DB_USER`/`DB_PASSWORD`/`DB_NAME`/`DB_URL`). `env_prefix` is a unique, uppercase identifier per
template that must not collide with a declared `variables`/`project_variables` key (or that
key's own derived `_HOST`/.../`_DB` suffix). `bind` is `new` (install always creates a fresh
database), `existing` (install must bind one of the project's own databases of the same kind)
or `either` (the caller chooses). Only postgres, redis and libsql (not D2) support `existing`/`either`; any
other kind is refused at catalog load, before it ever reaches a real install. `image` is
the API's `database_custom_image` for a template: the loader checks it with `core.ValidImageRef`
(the API's own image syntax check) and requires a digest (`name@sha256:...`) and a name outside
`berth/`; the installer sets `Source.DatabaseCustomImage` and `Source.Image` before
`databases.Normalize` and the API's `validateForImport` (which refuses the panel registry's
names), so `database_version` (the default) still decides the data directory, member script and
proxy. A template has no pull credential, so the image must be public. Binding an existing
database (`existing`, or `either` with an existing choice) ignores `image`: that database keeps
its own. A Git template's
D2 database keeps its own single-`database` path entirely (`git.go`); `databases` (plural) is
refused there.

A PostgreSQL entry may require `pool_mode: session` or `transaction`. New services store this
as `source.database_pool_mode`. An existing service must already select that mode. Before
provisioning its isolated database/role, the control isolator verifies the current configuration
of every healthy, routed proxy in each required environment, including the shared preview
scope. A settings change alone therefore cannot satisfy a session-pool binding. Select the
mode in the database settings and deploy it first. An explicit template `transaction` requirement
also verifies proxies when the saved service mode is empty (the transaction default). Omitted
template requirements and ordinary cross-project sharing do not verify proxy pooling mode,
even if the database has an explicit saved setting. Omitted requirements accept either mode
and preserve the previous default for new services.

**Variables.** `${<EnvPrefix>_HOST}`, `_PORT`, `_USER`, `_PASSWORD`, `_NAME` and `_URL` (redis
also `_DB`, the logical database index) are available to every template's compose file, for
every database regardless of bind mode. Whether `compose.Parse`'s `${...}` interpolation can
resolve to a *runtime* service variable was checked directly (`internal/panel/compose/compose.go`):
it cannot. Interpolation happens once, at parse/install time, over the raw YAML text; the
substituted value becomes a literal, static service variable, with no further resolution at
deploy time. A `new` database therefore keeps doing exactly what the single-database case
always did: its freshly generated credentials are substituted into `env` before `compose.Parse`
and baked into the application's variables once, at install (unchanged from before this field
supported more than one database). Baking would be wrong for an `existing` bind: the panel does
not own that database, its credentials are not regenerated at install, and baking them would
freeze the value forever (never picking up the database moving, or - for redis - its shared
password rotating). So an `existing` bind contributes nothing to the `env` map; any
`${<EnvPrefix>_...}` reference resolves to an empty string with an import warning, exactly like
any other missing compose variable. `databases.LinkExisting` then sets the real values as
ordinary `ServiceLink` variables on the application (the same mechanism `/services/{id}/links`
already uses), which `databases.PrepareDeploy` always recomputes on every deployment for a
bound link (`store.ServiceLink.EnvPrefix != ""`, the one and only marker of a template-bound
link; an ordinary link, or a "new" database's own compose bake, is never touched by this and
keeps every existing behaviour): the current host (it can move, or point at the preview
gateway) always wins, and for redis the instance's own current shared password always wins too
(its rotation is the database's, not the application's). A bound postgres link's own isolated
role password is the one exception: it is this application's alone, read back from its
existing variables and never regenerated by a refresh. `databases.LinkVariables`,
`LinkKeys` and `SharedLinkVariables` all take this `env_prefix` (`""` for every call site that
predates this field, which is every one of them outside the bind-existing path, keeping their
output byte for byte unchanged).

**Isolation.** Binding an existing postgres database provisions one dedicated database and
role per application, in every environment the bound database runs in (`databases.
LinkExisting`, `databases.PostgresIsolator`): never the instance's own admin credentials.  The
name (`databases.identifierFor`: `t_<template id>_<6-char random suffix>`, strictly whitelisted
by both the panel and the agent independently) is both the role and the database it owns.
Provisioning is the agent's fixed, argv-only `DatabaseControl` operations `provision_app_db` /
`deprovision_app_db` (`internal/agent/dbcontrol`), dispatched to the database's running primary
member exactly like every other member control command (`api.databaseMembers`'s "status"):
`CREATE ROLE`, `ALTER ROLE ... PASSWORD` (the new password travels through the exec's
environment via psql's `\getenv`, never argv or a shell), `CREATE DATABASE ... OWNER`, `REVOKE
ALL ... FROM PUBLIC` on the new database, and `REVOKE CONNECT ... FROM PUBLIC` on the instance's
main database (`POSTGRES_DB`; otherwise the role could connect there and list its tables). The
administrator, PgBouncer, replication and the backups connect as the `POSTGRES_USER` superuser,
and the login roles that exist by then get `CONNECT` by name first; a role someone creates later
needs its own `GRANT CONNECT`. Each is its own exec so an idempotent retry (`CREATE
ROLE/DATABASE` have no `IF NOT EXISTS`) can tolerate "already exists" on one statement without
skipping the next.
Deprovisioning runs `DROP OWNED BY` in the main database, `postgres` and `template1` (the role
can create objects, large objects included, in any of them, and `DROP ROLE` fails while it owns
one, which left its login alive), terminates the role's own backends, then `DROP DATABASE/ROLE IF
EXISTS`. No SQL
or shell string is built from a caller-supplied value anywhere in this path: `Target` is
re-validated against the pattern above (`appDBName`), independently, by the agent itself.
Binding an existing redis database instead allocates a logical database index (1-15; 0 stays
the instance's own default connection) none of the instance's other bound links already uses
(`databases.allocateRedisDB`), reusing the instance's own shared password (redis authenticates
the connection, not the index); the link's host resolution is the same
`serviceaddress.Hostname` every ordinary link already uses, which already resolves to the
proxy/primary for a replicated redis (§16b), so a multi-replica bind needs no special case.
Binding an existing libsql database is not isolated: a libSQL server is one database behind one
full-access token, so the application gets that database's `LIBSQL_URL` and
`LIBSQL_AUTH_TOKEN` (plus the `<EnvPrefix>_*` split keys), the same values an ordinary link
gives, refreshed on every deployment so a rotated token keeps reaching it. Bind a libSQL
database an application owns alone. A D2 libSQL database is refused: its links go through the
D2 gateway, not a container host.
Other kinds do not support binding an existing database in this release (refused at catalog
load, see above).

**Install.** The install request carries `databases` (`map[env_prefix]{mode, service_id}`),
resolving every declared database whose `bind` is not fixed to `new`
(`templates.DatabaseChoice`; `api.installTemplate`). The server never trusts a client-supplied
host, port or credential: it re-reads `service_id` through the org-scoped store and checks it
is a database, in the same project, of the declared kind, before binding it
(`templates.Installer.resolveDatabases`); role/permission checks are the installer route's
existing ones (member role). A dry run reports every database the install would create
(`Result.Databases`) or bind (`Result.Bound`) without creating or touching anything.

**Uninstall.** A bound database is never deleted or deployed by an install, and deleting it is
unaffected by this feature. Deleting the application that bound it drops its isolated
Postgres database/role (`databases.Manager.unbindApp`, wired into the existing
`deploy.Hooks.ServiceDeleting`, which already runs for every deleted service); redis needs no
such step (its allocated index is simply freed when the link row goes). Because that is a
second, less obvious destructive action, `api.deleteService` requires an explicit
`?confirm=<service slug>` first, the same shape `api.putNodeOffline` and `api.resetPreview`
already use for other one-way actions.

**Proven by**: `internal/panel/templates/templates_test.go`, `multidatabase_test.go` (catalog
validation: the `database`/`databases` conflict, `bind` enum, kind support, `env_prefix`
format/uniqueness/clashes, a Git template rejecting `databases`, the legacy field normalizing
unchanged; install: a two-database new install, binding an existing database end to end,
missing-choice/wrong-kind/non-database/cross-project/cross-org rejections, `either`'s default),
`internal/panel/databases/isolate_test.go` (`identifierFor`, `allocateRedisDB`, `LinkExisting`
for both kinds, failing closed without an `Isolator`, `unbindApp` dropping only the isolated
resource, `PrepareDeploy` always refreshing a bound link - redis's rotation propagates,
postgres's own password stays stable), `internal/agent/dbcontrol/control_test.go`
(`provision_app_db`/`deprovision_app_db`: no secret in argv, the new password only ever in an
exec's environment, idempotent tolerance, validation rejections). Not yet verified against a
real Postgres/Redis container (`make test-docker`) or in a lab environment; see the PR
description.

## Shared plugin host (`pluginhost`)

Berth exposes four optional platform plugins to platform administrators at `/o/$org/plugins`:
`berth-waf` (Coraza/CRS firewall, ingress nodes), `berth-moe` (MoeJS JavaScript extensions,
ingress nodes), `geoplugin` (DB-IP country lite read-only mmap inside ingress Edge), and
`berth-otel` (OpenTelemetry collector/aggregator, worker and ingress nodes). All four default to
disabled so unused plugins add zero binaries, processes, or idle memory.

The three executable plugins (`berth-waf`, `berth-moe`, `berth-otel`) share the same signed
distribution and Linux sandbox architecture (`internal/panel/pluginhost` and
`internal/agent/pluginhost`): the panel verifies minisign-signed `SHA256SUMS` for the matching
release tag, stages `berth-<name>-linux-<arch>` under `<DataDir>/plugins/<name>/<version>/`, and
serves `/downloads/plugins/<version>/berth-waf-linux-<arch>` for `berth-waf` and
`/downloads/<name>/<version>/<binary>` for `berth-moe` and `berth-otel` as immutable assets; root Linux agents verify
version equality and SHA-256 (max 64 MiB), supervise the process with zero idle timers when
disabled, and run the child as UID/GID `65534` in a minimal `chroot` with
`CLONE_NEWNET | CLONE_NEWPID | CLONE_NEWIPC | CLONE_NEWNS`, `Pdeathsig: SIGKILL`, cgroup v2
`berth-<name>` (`pids.max = 64`, `memory.max`), `GOMAXPROCS`/`GOMEMLIMIT`, and inherited private
`0600` Unix domain sockets (`--listen-fd 3`, plus `--egress-fd 4` for `berth-otel`).

## Optional ingress WAF

The optional `berth-waf` process contains Coraza/CRS; panel and agent binaries do not import
the engine. Platform policy is off by default. Signed versioned R2 assets are staged by
the panel and installed on demand by ingress agents; the release archive also bundles the
plugin (`plugins/berth-waf-linux-*`, installed to `<data dir>/plugins/bundled/<version>/`), which
the panel stages first, so a candidate or air-gapped panel needs no download. A bundled plugin has
the trust of the panel and agent binaries it ships with, verified at install time (WAF.md). A node
with no plugin at all is `rules_only`: custom rules are enforced by Edge, the CRS engine is not,
and it counts no inspections or failures. Edge performs request inspection
and optional response status/header phase 3 over an inherited private Unix socket.
The default visitor-IP policy handles direct and Cloudflare traffic together, trusting
CF-Connecting-IP only from official Cloudflare peers; custom proxies are configured separately.
Organization-scoped SQLite settings/events, failure behavior, resource bounds, isolation
and verification limitations are specified in [WAF.md](WAF.md).

Custom WAF rules (structured conditions over literals, log or block, codes 970000–979999) and the
versioned preset catalogue in `internal/core/wafpresets.go` extend it without touching the
engine: the edge judges the rules in Go (`internal/agent/edge/wafrules.go`) before it buffers the
body or asks the plugin, so rules hold when the plugin is down and a rule edit never recompiles
CRS (`WAFProfile.Rules` is outside the profile ID and is removed before the profile is sent to the
plugin). Applying a preset copies it into ordinary rules; nothing follows the catalogue. Rules are
stored in the project's WAF settings JSON; `Hello.waf_rules` gates them per agent (routing sends
older agents the profile without rules, and a fail-closed host that carries rules gets the static
503). Rules with `rate` are counted at the edge per client and per ingress node
(`internal/agent/edge/wafrate.go`: sharded in-memory table, two-window sliding approximation,
100,000 clients per node, fail-open when full; the answer is 429 with `Retry-After`), and
`Hello.waf_rate_limit` gates them separately from `waf_rules`. The node's event queue folds a burst
of the same rule codes, client, host and action into one event with a `count`
(`wafplugin.Manager.Event`), so a scanner cannot fill the queue or the organization's retained
events. The web UI is a later work package (`docs/proposals/waf-rule-presets.md`).

Rate counts belong to one environment (or to the host, where it has none): rule codes are numbered
per project, so the code alone is no key. The hosts of an environment share a rule's count, and a
route update keeps it.

**Attack detection** ([WAF.md](WAF.md) "Attack detection") scores clients over time at the edge
(`internal/agent/edge/detect.go`, `detect_bans.go`) and observes, limits or bans them for a while;
observing is the default. Decisions never wait for the panel. Nodes report detections as
`AgentMessage.waf_detections_json`; `internal/panel/waf/detections.go` validates them against
the organization's data, stores them (`waf_detections`, migration 0133) and keeps every ingress node's
bans equal to the stored ones with `SetWAFBans`: numbered differences within an epoch of the panel, the
full set when a node is out of step. Nodes refuse an older epoch and ignore repeats, and answer
what they hold (`CommandResult.waf_bans`), which is what the panel shows. A detection's `rev` orders its
states everywhere. Counts of one client travel between the nodes of its environment once a
minute. `Hello.attack_detection` gates it per agent.

Applications add one signal of their own: signed events to `/_berth/security-events`, taken by the
edge before the preview gate and the WAF (`internal/agent/edge/appevents.go`). The keys
(`waf_event_keys`, migration 0134, sealed with the org DEK) reach containers through
`internal/panel/envsecrets` and nodes in `EdgeHost.waf_detection_json`. Accepted events travel in the
detection report and back down to the other ingress nodes as `PanelMessage.waf_app_events_json`;
every node counts an event ID once.

Clients that go for the same kind of thing in a project travel the same two ways:
`WAFDetectionReport.sightings` up, `PanelMessage.waf_sightings_json` down (gate `waf_scan_groups`);
every node counts the last 24 hours itself (`internal/agent/edge/detect_groups.go`). The IP block
list (`waf_ip_blocks`, migration 0135) shares `SetWAFBans`, its numbering and the nodes' ban file
with the automatic bans, and is checked before everything else a host does
(`internal/agent/edge/ipblocks.go`, gate `waf_ip_blocks`).

**API routes and trusted gateways** ([WAF.md](WAF.md)). API routes and `path_match` on exclusions are
part of the WAF profile; a route that names a service gives its hosts a profile of their own. Gateway
keys live in `waf_gateway_keys` (migration 0136, sealed with the org DEK) and reach the edge as
`EdgeHost.waf_gateway_json`, never a container. The agent's `Hello.waf_api_routes` gates all three:
older agents get the profile without routes and matched exclusions, and no keys. The node's WAF
status in the heartbeat carries engine numbers and the last hour's inspection counts by service,
which the panel keeps nowhere.


## Optional JavaScript extensions

`berth-moe` is a separately signed official release artifact pinned to the agent/panel
version. MoeJS v0.1.0 is linked only into this executable. A root Linux ingress
agent starts it with a private inherited Unix listener, unprivileged identity, minimal
chroot and separate network/PID/IPC/mount namespaces. The panel uses the existing mTLS
command stream to select a connected ingress with a matching, isolated running runtime.
It never evaluates tenant JavaScript itself. No installer rerun is needed on supported
root Linux agents. Process GOMEMLIMIT and RSS supervision are approximate limits, not
cgroup guarantees; runtime deadlines and VM memory budgets provide additional bounds.

All hooks export a synchronous default function(input). No host I/O, environment, console,
module resolver, timers, eval or Function capability is installed. Per-call runtime state is
fresh. Source is capped at 64 KiB, input 128 KiB, output 32 KiB/4096 nodes, approximate VM
memory 16 MiB and invocation 250 ms (edge requests 50 ms). Compiler allocations are outside
the VM budget. The Unix protocol bounds total request/response sizes and admission slots.

OrgStore owns immutable project script versions, compare-and-swap active bindings and
immutable deployment policy decisions. Bindings apply to all project environments; scripts
are not inherited from repository content. Owners create/activate/test; members may inspect.
Source is code, not a secret store. Audit records hold IDs/kinds/hashes/results only. Test
inputs/results exist only for the request and browser component state, never audit or query
cache. Tests use the same isolated runner and cannot deploy or send notifications.

Request rules execute after gate and WAF approval, supporting allow/log/block, safe relative
redirects and bounded plain-text 4xx/5xx responses. They cannot change upstream destinations
or credential headers. Fail-closed rules return 503 if unavailable; fail-open rules pass.
Edge decodes a script profile and checks its source checksum once, when a host table is
applied, keyed by the profile bytes: hosts with the same profile share the copy, an unchanged
profile is reused by the next table, and a changed one is decoded again. Requests only read it.
Old agents incapable of script profiles receive static 503 for fail-closed rules. Global
disable removes request profiles; deployment bindings remain fail-deny until disabled too.

Admission runs before image resolution/build/secret resolution for manual, redeploy,
rollback, GitHub push/approved PR and automatic recovery operations. Platform-managed
services are exempt. Decision version/result are persisted before building and reused on
resumption. A rollback evaluates the current binding for its newly created deployment.
Existing gate/fork approval rules remain mandatory. Notification templates render once
before channel secret decryption, and retry the same rendered text; errors fall back to
built-in messages. Notification templates are org-wide and configured on the existing
notification settings page; they apply to every notification channel. Telegram widget cards
do not widen the template contract: templates still return plain title/message, which becomes
the widget caption, and the card itself is a fixed built-in HTML document fed only structured
event fields (`internal/panel/notify/widget.go`). It runs in the reader's Telegram app, offline.
Cards are edited in place (`editMessageWidgetData` and `editMessageCaption`): `deploy.Hooks.Progress`
reports a run's first building/starting status, its cancellation (also when a failure loses its
status update to a cancel) and restart recovery failing it; the notifier posts a quiet
"Deploying" card and settles it on every ending. Alert incidents edit their firing card,
including a card-only "closed" notice when the rule is turned off or the target removed.
Deliveries of one subject are serialized; any non-final notice that arrives after the subject
settled is dropped.
`notification_messages` (org-scoped, ids only, 30-day TTL, no foreign key to the channel rows
because saving channels replaces them) remembers which message to edit. Notification
versions/bindings have empty project scope, accepted only for notification kind. Project
kinds require a valid owned project. Scoped store transactions validate version bindings
against the organization, kind and project; organization deletion cascades, and a project
deletion trigger removes its script versions and bindings.

Generic inbound webhooks use a separate authenticated endpoint, prebound to a production
Git service/environment. HMAC covers timestamp + '.' + exact body; verification precedes
JSON decoding and conversion. Conversion cannot select ownership, service or environment;
preview targets are refused, so provider payloads cannot assert GitHub fork approval.
Replay hashes are org/webhook-scoped and deployment IDs deterministic; failed processing
releases a reservation, and crash reservations expire after two minutes. Only approved
metadata and bounded payload reach execution; raw payloads/results/signatures are never
logged. Script execution results are excluded from agent command replay cache.
A converter may return `{event:"ignore"}` (no ref/commit) for unrelated provider events;
the delivery is marked done and answered 200 without a deployment. Owners revoke an
endpoint by deleting it, which also drops its replay hashes; listing returns metadata
and the public path only, never the signing key.

## Optional geographic routing

The GeoIP plugin is a data-backed module inside ingress Edge. Signed agent code pins the
official DB-IP country archive and expanded checksum. SetGeoIP carries desired enablement,
data version and activation revision; current-connection heartbeats must match before
the panel publishes GeoProfile routes and reports activation after route confirmation.
No per-request remote query or plugin IPC is involved. One synchronized read-only mmap
serves all opted-in services. Region selection reuses existing weighted/healthy backend
pools, then defaults to the chosen node's same-service instance and other healthy replicas.
Node region is administrator-owned; service opt-ins are tenant scoped. Defaults are disabled.
Lifecycle, resources, rollout and data-update limitations: [GEO-ROUTING.md](GEO-ROUTING.md).

### Edge runtime log history

Ingress agents keep a 200-entry fixed ring of allowlisted Edge event messages. A slog wrapper
captures timestamp, level and fixed message only; attributes stay out of the ring. A random
boot ID and monotonic sequence identify events. `Hello.edge_log_history` advertises durable
collection support alongside `edge_logs`; snapshots bypass the Agent command-result cache.

`internal/panel/edgelogs` collects snapshots every five seconds with at most four concurrent
three-second RPCs. System-scoped `node_edge_logs` and `node_edge_log_cursors` persist history and
checkpoints transactionally. Repeated snapshots do not reinsert expired logs. A missing sequence
range creates a fixed gap diagnostic; the in-memory Agent ring is not a durable offline spool.
Request paths never write to SQLite. Node deletion cascades to both tables.

The collector reuses `node_cleanup.settings.log_days` and `log_mb`, default 30 days/30 MB per
node, even if the maintenance scheduler is disabled. Cleanup runs once a minute and upon policy
changes; age filtering applies on reads immediately. TTL uses first receipt by the panel, avoiding
clock skew. The byte budget counts payload plus 128 bytes metadata per record, excluding SQLite
indexes/pages, and may be exceeded briefly between sweeps. Checkpoints survive log expiry.

The admin-only endpoint pages stored history by node and ID (200 records), with a database-level
severity filter. Offline or older agents retain readable history. The UI uses temporary page state,
foreground-only polling and AbortController cleanup. Closing the viewer stops only UI reads;
collection continues until panel shutdown, which cancels and joins the collector before DB close.

### Application error provenance

Ordinary HTTP application domains use the edge proxy even without preview protection or a
 toolbar. All known unhealthy backends yield the platform `DEPLOYMENT_NOT_READY` 503 page.
Application responses, including 500/502/503/504, retain their original status and body.
S3 domains keep their dedicated routing; older ingress agents without an edge retain legacy
routing. Request-rule execution failures use `REQUEST_RULES_UNAVAILABLE` (503), while explicit
script responses remain as configured.

For requests that reach an application through Edge, `X-Berth-Client-IP` carries the visitor IP
resolved using the platform trusted-proxy policy. A verified Cloudflare peer (ranges from the panel's refreshed
list) takes precedence even under a custom policy, unlike WAF and request scripts; otherwise Edge
uses the configured policy. `X-Berth-Client-Country` carries a two-letter country
code from a verified Cloudflare request or, when available, the local GeoIP database. Edge strips client-supplied variants
before setting these headers and removes them from backend responses. Either header may be absent
when its value cannot be established. These headers are trustworthy only when the application
receives requests exclusively through a trusted Edge; direct backend connections and legacy or S3
routes do not have this guarantee. See [GEO-ROUTING.md](GEO-ROUTING.md) for proxy trust and
GeoIP availability, and [EDGE-CACHE.md](EDGE-CACHE.md) for personalized response caching.
When a platform admin turns the city setting on (`city` in `/platform/geo`, off by default),
Edge also sets `X-Berth-Client-City`, `-Region`, `-Latitude` and `-Longitude` (names
percent-encoded, coordinates at most 4 decimals, each only when known and valid) from the same
verified Cloudflare headers (`cf-ipcity`, `cf-region`, `cf-iplatitude`, `cf-iplongitude`) or
from DB-IP City Lite, which ingress nodes then load in addition to the country database (the
country always comes from the country database; `SetGeoIP.city`, `Hello.geo_city`); see [GEO-ROUTING.md](GEO-ROUTING.md#city-headers).

### Edge traffic analytics and path redirects

Every ingress node's edge proxy (`internal/agent/edge`) aggregates privacy-preserving hourly HTTP
traffic deltas per `(org_id, service_id, environment_id)` in memory and drains them on agent
heartbeats (`EdgeStatus.traffic_deltas`). No cookies, client IP addresses, or query strings are
stored.

- **4xx-gated probes and scans**: `4xx` responses matching known scanner paths (`/.env`, `/.git/`,
  `/wp-login.php`, `.php`/`.sql`/`.swp` probes, or exact `..` / `%2e%2e` path-traversal segments)
  are quarantined into `probe_requests` and `top_probes` without polluting page views or 404 broken
  links. Non-4xx responses (such as legitimate PHP/WordPress apps returning 200/302/500) are never
  quarantined.
- **Seven-class request classification**: Non-probe requests are classified in strict priority order
  into `api`, `asset`, `monitor`, `bot` (including empty `User-Agent`), `prefetch`
  (`Sec-Purpose`/`Purpose`/`X-Moz`/`Next-Router-Prefetch`), `page` (`Rsc: 1`, `Sec-Fetch-Dest: document`,
  or `GET` HTML with `Accept: text/html`), and `other`.
- **Page views, visitors, and route normalization**: Only `GET` `2xx` responses classified as `page`
  increment `pages`, `top_pages`, `top_referrers`, and the 1024-register HyperLogLog visitor sketch
  (`p=10`), automatically excluding API calls, static assets, HEAD/3xx responses, prefetches, bots,
  monitors, and WAF-blocked 403/429 responses. Visitor keys fold IPv6 addresses to `/64` before
  computing `HMAC-SHA256(dailySalt, foldedIP || 0x00 || UA)`. `top_pages` collapses dynamic path
  segments (numeric IDs, UUIDs/hex hashes, long tokens, digit-heavy segments) to `:id`, while
  `broken_links` retains raw normalized 404 paths for one-click redirects. Every bounded Top-K table
  tracks an exact overflow count (`*_other`) so items plus "Other" conserve totals across drains and
  merges.
- **Dual-day in-memory visitor salt rotation**: The panel generates random 32-byte keys strictly in
  memory for both the current and next UTC days (`ApplyEdge.visitor_salt` and
  `ApplyEdge.next_visitor_salt`, stripped before `StateFile` persistence so no salt touches disk)
  and refreshes routes after each UTC midnight, so multiple ingress nodes switch salts simultaneously
  without a deduplication gap. Restarting the panel generates fresh in-memory salts for the current
  UTC day (accepted by design to avoid persisting visitor hashing material). Multi-day report windows
  sum daily UTC visitor estimates.

The panel merges multi-node deltas into `edge_traffic_hourly` (SQLite and PostgreSQL, 30-day
rolling retention pruned alongside metrics) and overlays unflushed in-memory deltas on
`GET /orgs/{org}/services/{service}/edge-traffic`. Services may also configure exact-path HTTP
redirect rules (`service_edge_redirects`, pushed via `EdgeHost.redirects` for both container and
static hosts), evaluated at the edge after `/_berth/`, gate, WAF, and request scripts before
backend proxying or static serving. Upserts reject multi-hop loops, and redirect responses pass
through incoming query strings when the target has none after stripping `_berth_share` and
`_berth_sandbox_token`.

### Edge HTTP response cache

Each ingress node's edge keeps an RFC 9111 response cache for responses the backend marks
cacheable (`public` / `s-maxage` / `max-age`): memory LRU plus a disk tier under
`<agent data>/edge-cache/`, keyed by host and deployment id, with `stale-while-revalidate`,
`stale-if-error`, singleflight misses and conditional 304s. Platform setting `edge_cache`,
per-service `cache_off`, manual purges over `ApplyRoutes.edge.purge`, `X-Berth-Cache` and
`EdgeStatus.cache` are specified in [EDGE-CACHE.md](EDGE-CACHE.md).

The console's Edge page (`GET /platform/edge/overview`) shows every ingress node's edge,
control path, HTTP/3, compression, cache, WAF and geo state from its Hello and last heartbeat.
What each value comes from and when it is "unknown" is in [EDGE-OVERVIEW.md](EDGE-OVERVIEW.md).

## In-place worker to ingress promotion

Platform admins promote existing nodes through `/nodes/{node}/ingress`. Node identity,
worker/builder roles, containers, volumes and endpoints remain intact. Persisted node phases
are `preparing → plugins → routes → opening → verifying → activating → ready`, with
`rolling_back` before `failed` when a public attempt must be closed. The admin-owned `ingress`
flag is set together with `ready`, only after the Agent acknowledged the commit of the public
listener. Until then the node is a candidate: outside the scheduled ingress set, and a rollback
never has an early flag to revert. Hello/heartbeat updates cannot overwrite the flag.
A single background promotion runs at a time, with a ten-minute attempt budget; panel restarts
resume pending work by revalidating all preparation steps, `verifying` included. Offline intent
fences phase writes.

Two readiness definitions. *Ingress ready* (`ready`): the public TLS probe reached this node's
catch-all page with its `X-Berth-Id` and the panel relay health endpoint answered 200. It says
the node can take traffic. *A hostname can be switched*: the node reached the backends of that
hostname. Right after the public probe, still in `verifying`, the panel sends the candidate's
Agent one `CheckHealth{backend_addr}` per routed instance of every hostname the DNS view would
list (panel hostnames excluded, the relay check covers them). The Agent dials the address over
the mesh with the service's health path and answers ok, or why not. An instance published on a
loopback address of another node is reported as `loopback_on_node` without a dial: no node can
reach it, and the fix is the migrate-backend action (below) or a redeploy. The results are
persisted on the node row (`ingress_backends`, with the check time) and fold into one state per
hostname: `served`, `partial`, `unserved`, `unchecked`. The view offers served and partial
hostnames and lists the rest as blocked with the reason and a hint per instance. A wildcard is
offered only when every hostname it covers can be switched. A backend failure never rolls the
promotion back. The check runs again on `POST /nodes/{node}/ingress/recheck` and, debounced,
after every route push the node confirmed. A new attempt, a rollback or a failure clears the
results.

A current-connection `ingress_upgrade` capability gates commands, including after reconnects.
On Linux, the agent installs the shared digest-pinned Traefik image using the Docker API,
initially binding public HTTP/TLS entrypoints to loopback only. A durable `ingress-enabled`
marker enables Edge, relay and plugin managers after an agent-only restart. Existing application
containers continue running. Configured API/metrics/Edge/relay endpoints must be loopback;
occupied ports or an existing container without this node's promotion ownership label fail.
Retries never replace arbitrary containers or re-enroll a node.
Preparation rejects a remote candidate before installation when its rendered panel origin
is loopback-only; the operator must expose panel HTTP on the control node's mesh address.
A retry recreating a removed preparation marker reuses healthy Edge/relay listeners instead
of scheduling another Agent restart, and clears the old route confirmation before proceeding.

Preparing nodes receive mesh ingress permissions but remain outside scheduled ingress sets.
WAF/JavaScript reconciliation includes candidates; geographic readiness continues to count
only active ingress nodes, so installing a candidate does not disable existing geographic
routing. Enabled plugins must report the matching runtime/database revision before proceeding.
Certificates, Edge/relay tables and Traefik routes are pushed and confirmed before opening
ports. The agent independently requires route confirmation in its current process and enabled
plugin readiness. It replaces only its owned private Traefik container, preserving route files.
The temporary public container runs through the fixed image's BusyBox timeout (argv only),
with a two-minute lifetime, five-second termination grace and restart policy `no`. This bounds
exposure even if the Agent is killed. An Agent timer additionally restores private listeners;
Agent startup restores unfinished ingress privately without blocking the Worker's connection
on a recovery failure. The panel reconfirms routes, verifies public HTTPS/SNI by dialing the
candidate IP directly, checks this node's `X-Berth-Id` on the catch-all page, and checks the real
panel relay health endpoint. Redirects are not followed and private/metadata targets are rejected.
Commit replaces the temporary container with the regular restartable ingress, persists an
Agent activation marker, and reconfirms routes before `ready`. `ready` makes the node an
ingress member: from then on normal route, geo and plugin maintenance includes it. A lost
commit ACK keeps the node in `activating`, outside the ingress set, and resumes idempotently
after a restart until the activation retry budget rolls it back.

No DNS is changed automatically. Instructions become available only after verification.
DNS checks compare with this particular node, use fresh random wildcard names, and distinguish
Cloudflare proxy IPs from confirmed direct records. Proxy recognition is diagnostic, never
proof of origin configuration. Public-check failures persist rollback intent before closing
the listener. Disconnected rollback attempts retry; the container deadline still closes the
temporary public listener. DNS stays unchanged while an operator fixes connectivity and retries. This feature
prepares a panel entrance; it does not move SQLite, signing/encryption keys, Headscale, registry
state or the gRPC control-plane process. See deployment §7.4 and HANDOFF.md.

## Alerts and uptime monitors

`internal/panel/alerts` evaluates org alert rules every 30 seconds in the panel and sends
their events through the existing notification channels and templates (`notify.Event` with a
`State`). Rules, incidents, monitors and checks live in SQLite (migration 0068) and are reached
only through `OrgStore`; the prober and retention use `SystemStore.EnabledUptimeMonitors` and
`PruneAlertData` and write results back through `Org(m.OrgID)`.

- **Rules.** One built-in org-wide rule per kind is inserted on first use (`EnsureAlertRules`,
  `INSERT OR IGNORE` on the unique `(org, kind, project, service, environment)` scope), so
  edits survive. Overrides scope a project, a service or a service in one environment; the most
  specific matching rule decides, a disabled one silences. Org and project rules watch
  production only; previews need an environment-scoped rule. Scoped rules are deleted by
  triggers with their project, service or environment.
- **Evidence.** Crash loops and OOM kills come from agent container events (`die`, `oom`; a
  `stop` within a minute of a `die` takes it back, so Berth's and operators' stops are not
  crashes), kept in memory for at most 24 hours. Health comes from the orchestrator's runtime
  health state (`Orchestrator.UnhealthyInstances`). 5xx ratios read the ingress counters of
  services with an HTTP domain and need a minimum request count; CPU and memory read minute
  metrics against each instance's immutable limits and fire only when every point of the
  window is over the threshold. Both read through `alerts.MetricsSource`, which the panel
  points at the telemetry store (`telemetry/orgs/<slug>/hot.db`): agentsrv writes minute
  metrics there and nowhere else, so the main store's `http_metrics` and `metrics` tables are
  empty and an evaluator reading them sees an idle service without any error (v0.5.4 to
  v0.5.10 did; no 5xx, CPU or memory rule could fire). The 5xx window starts on a minute
  boundary, so it counts whole buckets. Node disk usage comes from the last heartbeat
  (`Heartbeat.disk_total_mb`, used + available as df counts it; older agents send none and
  are not evaluated) and only the platform admins' org has that rule. Uptime reads the
  monitor's consecutive failures.
- **Connectivity.** agentsrv stores every end of a node's control stream in
  `node_disconnects` (migration 0123: when it left, when it came back, why, and whether the
  close was orderly), because the log line and the in-memory record do not outlive the
  journal or the next connect. gRPC does not say which it was: a stream the agent reset, a
  connection that was reset or timed out and a context the panel cancelled all end the
  handler with `Canceled`. So an agent that stops (shutdown, restart, self-update) half-closes
  its stream and waits up to two seconds for the panel to end it (`agent.openStream`), and
  the panel (`agentsrv.recvEnd`) takes as orderly only that half-close, a stream it replaced
  or closed itself, its own shutdown, and a stream that ends within a minute of the agent
  answering an `UpdateAgent` command that restarts it (an older agent resets its stream when
  it restarts; the note is used once and dropped when the node is back). Everything else is
  a drop, a stream the panel cancelled over a stuck send included. `node_offline` and `node_flapping` (platform admins' org) read
  that history, so a drop shorter than the evaluation interval, or one that spans a panel
  restart, still counts; `node_flapping` counts drops only, `node_offline` every absence, a
  return of under a minute that ends in another drop included in the absence. The ingress edge keeps, per host, the periods in which its pool had
  backends but none it could use and reports them in `Heartbeat.edge.backend_outages`
  (ongoing ones and those that ended in the last ten minutes; periods less than a minute
  apart are one outage). `edge_no_backend` fires on them for services the panel sees as
  healthy: runtime health checks run on the instance's own node and cannot see a mesh link
  that is down between it and an ingress node. The same reports are on the service's
  environment status (`ingress_outages`). The incident keeps which ingress nodes it was, the
  hostname and the reason (`alert_incidents.detail`, migration 0124): the status lists only
  ongoing outages and a notice is read once, and which link it was is the question afterwards.
- **Mesh.** The five `mesh_*` kinds (platform admins' org) read `alerts.Config.Mesh`, the
  conditions `meshadmin` last judged; the rule adds the window or the days. The list is taken
  literally: a condition that cleared stays in it as inactive, which sends the recovery notice, and
  one that is no longer listed (a certificate host that was removed) closes its incident as a
  vanished target. Until its first check the source reports every condition as unknown, which
  keeps open incidents as they are.
- **State machine.** Per (kind, target) an incident row goes firing → resolved; a partial
  unique index allows one firing incident per target. A firing notice is sent only after the
  row is stored, a resolution notice when the condition clears, and a reminder after
  `repeat_seconds` if set. Process-local evidence cannot resolve an incident until the panel
  has watched a whole window, so restarts neither repeat nor falsely clear notices. Disabled
  rules and vanished targets close incidents silently. The legacy in-memory crash-loop notice
  of `notify` is replaced by the `crash_loop` rule (same event kind).
- **Acknowledgement.** Stored on the incident (migration 0125), which stays `firing` in the
  table: the evaluator and the unique index still treat it as open, and only views and filters
  call it `acknowledged` (`AlertIncident.ViewState`). It keeps a watermark, not a count:
  `evidence_at` is the newest drop the evaluator counted, the acknowledgement copies it (or the
  older one the caller had on screen) to `ack_evidence_at`, and a round that is firing on newer
  evidence sets `reopened_at` and sends a firing notice. Counts would miss a new drop that
  enters the window as an old one leaves it. Rounds and requests do not lock each other:
  `PutAlertIncident` never writes an acknowledgement, only `reopened_at` and `reopens`, and only while the
  stored acknowledgement is the one the round read; a drop a round stored in between is newer
  than the watermark, so the next round reopens. A reopening during a silence shows at once and
  is announced when the silence ends (`notified_at` before `reopened_at`).
- **Uptime probes** (`internal/panel/uptime`) run from the panel: a 5-second scheduler starts
  due probes (at most 16 at once, 12 of them one org's, one per monitor). The dialer's `Control` hook is
  `outbound.PublicGuard`, which runs after DNS on every connection, so redirects (at most 5,
  http/https only) and DNS rebinding cannot reach loopback, private, link-local/metadata,
  CGNAT/mesh, ULA, reserved, documentation or IPv6 transition ranges, and the panel host's own
  addresses are reachable only on 80/443 (its ingress, which answers the internet the same
  way). Keep-alives are off so every probe dials anew; no environment proxy, 64 KiB of headers
  and body at most. URLs are also resolved when saved for an early 422. Results keep only status,
  latency and an error class (7 days); messages and audit entries name the host, never the
  path or query. `--uptime-allow-private` lifts the address rules for development.


## In-place scaling and autoscaling

Code: `internal/panel/deploy/scale.go` (the scale), `internal/panel/autoscale` (decisions and the
controller), `internal/panel/api/scale.go` (routes), wiring in `cmd/berth-panel/scale.go`.
Migration 0089 adds `services.autoscale` (JSON) and `scale_events`. API contract in API.md
"Scaling and autoscaling".

- **A scale is a deployment.** `Orchestrator.QueueScale` queues a deployment with trigger
  `scale` that reuses the live image and the saved configuration; `execute` hands it to
  `run.scale` once the image and variables are resolved, before anything is placed. Running as a
  deployment gives it the service's slot, the journal, restart recovery and cancel. It adds
  instances (`place` and `startBatch` as a failover replacement does, then one route push) or
  takes instances out of the routes and drains them. The others are never touched.
- **It never becomes live and ends `superseded`.** The instances it starts are moved to the live
  deployment (`OrgStore.ReassignInstances`, all or none) once they are routed. Why: service
  status, failover and local-image pinning assume the live deployment holds every serving
  instance of its version. A scale that ended `live` would leave the old deployment with a
  fraction of them. `superseded` is also the end of a scale that found nothing to change. Cron,
  capabilities, notifications and commit statuses follow versions, so `finished`, `progress` and
  the pre-deploy job config skip scale deployments. A canary in progress refuses a scale when it is
  asked for (`QueueScale` returns `ErrScaleCanary`, the API answers 409, the autoscaler waits and
  records nothing); a canary that began after the scale was queued fails it (two versions serve).
  Scale-down removes from the node with the most copies, newest first.
- **One at a time.** `QueueScale` returns `ErrScaleBusy` while another deployment of the service
  and environment is queued or running (a release held for approval does not count: it can wait
  for hours) and `ErrNothingLive` when nothing is live. A scale waits its turn instead of
  queueing behind or cancelling a release. Only services that may run interchangeable copies
  qualify (`deploy.Scalable`: not databases, not services with volumes or DuckDB). Failover ignores
  scale deployments when it looks for a replacement.
- **The saved count is the truth.** Both the API and the autoscaler write `Service.Replicas`
  first (`OrgStore.SetServiceReplicas`, one column, so a scale never overwrites a setting saved
  at the same time) and then queue the scale; a refused queue puts the old count back. So every
  consumer of the replica count (deployments, failover, quota, the UI) keeps working with no
  autoscale branch. `execute` takes the count through `Service.ReplicasIn(kind)`: previews of an
  autoscaled service run one copy.
- **Signals are seconds old.** `agentsrv.Registry.RecentUsage` averages each instance's container
  samples from heartbeats in the last 30 s (kept 90 s, at most 32 per instance), only from the node
  the instance is recorded on. `DomainRates` is the per-domain request rate of each ingress's last
  scrape interval (at most 30 s long and not older than 30 s); no fresh interval is "unknown", never
  zero. Samples and intervals are stamped with the panel's receive time, not the agent's clock.
  Placeholder routers (wake, not ready) do not count as traffic.
  The edge's latency sample of a WebSocket (101) or an event stream is the time to its response
  headers, not the connection's lifetime; the connection still counts as in flight.
- **Decisions** (`autoscale.Decide`, pure and table-tested): for each target, wanted =
  ceil(current x measured / target); within 10 % of the target nothing changes; the largest
  wanted count wins. The controller looks every 10 s (the heartbeat period). A scale-up waits 30 s
  after the last one and at most doubles. A scale-down follows the peak demand of the last 5 min,
  removes at most a quarter, and waits a minute after any scale. Why asymmetric: a missing replica
  drops requests, a spare one only costs until the next look.
- **Never scale down on missing data.** CPU and memory count only when 60 % of the serving
  instances reported, and a scale-down also needs every instance to have reported (the silent one
  may be the busy one) and every configured signal to be known. State is in memory; after a panel
  restart nothing scales down until a whole 5 min was watched again. The controller does nothing
  while any deployment of the service is queued or running (two versions overlap in a switch).
- **Failure.** A scale deployment that failed or was cancelled puts the saved count back to what
  runs, and the next try waits 30 s doubling up to 10 min. Wanted scales that cannot happen are
  recorded as `scale_events` with `blocked` (at most one per service per 30 min), including a
  service that stayed at `max` for 15 min while the load asked for more; a request-rate target
  on a service with no domain in production is one too ("the request-rate target cannot be
  measured: the service has no domain in production"), because the rate is measured at the
  ingress and there is none to measure; no alert kind is
  involved. Events are pruned after 30 days. A saved count that differs from what runs (with no scale pending) is set to what runs.
- **Quota counts `max`.** `quota.footprint` uses max(`replicas`, `autoscale.max`), so a scale-up
  never fails on the quota; `POST .../scale` checks the quota with the new count first.
- **Not covered.** Release policies and the deployment policy script do not judge a scale
  (`Deployment.IsRelease` is false for it). Scale-to-zero and schedule-based scaling are not
  built; a member can pause a service instead ("Pausing a service"), which the autoscaler then
  leaves alone.

## Pausing a service

`internal/panel/deploy/pause.go` (orchestrator), `internal/panel/api/pause.go`. API contract in
API.md "Pause and resume".

A pause stops a service everywhere and keeps it stopped; it deletes nothing. It reuses what
deletes and preview sleep already do, so there is no agent command of its own: containers stop
through `StopContainer` (the moby client behind `internal/agent/engine`), and a resume is a
deployment.

- **The mark.** `services.paused_at` (migration 0091; `Service.Paused`, `PausedAt`), written only
  by `OrgStore.SetServicePaused`. Like the delete tombstone it is the one fact everything reads:
  `CreateDeployment` refuses a paused service in both stores (`core.ErrServicePaused`, which wraps
  `ErrConflict`; the API maps it to 409 `service_paused`), so no caller can queue work for it,
  whatever it is (the API, push and deploy webhooks, previews, scaling, failover, node moves).
  `UpdateService` never writes the mark, so a settings save made from a copy read before the
  pause cannot resume it.
- **Pause** (`PauseService`): set the mark; hold the service's (service, environment) pairs and
  cancel its running deployments, waiting for their failure handling (`stopRuns`, cause
  `errServicePaused`; a run that re-reads the service in `checkEnv` refuses too); cancel the
  queued ones; take every starting, healthy and draining instance out of the routes in every
  environment and stop it (`stopAll`: a node that cannot be reached gets a durable cleanup queue
  entry and the row stays draining). Volumes, networks, rows and the live deployment row are not
  touched, so no data removal is ever queued. It is idempotent, and it runs detached from the
  request like a delete.
- **A crash** between the mark and the stop leaves a paused service with containers. The startup
  sweep and every agent Hello stop them (`sweepPaused`, next to the sweep of closed and sleeping
  previews; it starts from `SystemStore.PausedServices`, so a Hello costs one query when
  nothing is paused).
- **Resume** (`ResumeService`): clear the mark, then queue one deployment per `active`
  environment that has a live deployment, with `Trigger: resume` and `RollbackOf` set to that
  deployment. The run takes the rollback path: the same image (a local image stays on its
  recorded node), the configuration saved now, no build. `IsRelease` is false for it, so release
  policies and freezes never hold a resume. Sleeping previews get nothing: their wake starts
  every service that does not run, and `deployPreview` skips paused ones. An environment that
  cannot be queued is logged and does not hold back the others: the caller gets the service,
  the queued deployments and a `*ResumeIncomplete` naming the environments left stopped (the
  API's `not_started`). When none can, the mark is put back and the resume fails, so a service
  is never left resumed with nothing started.
- **Turns.** Pause, resume and the sweep of one service exclude each other
  (`Orchestrator.pauseExclusive`): a pause or a resume that arrives during another answers
  `ErrConflict`, and the sweep skips the service and re-reads the mark once it has the turn.
  Otherwise a resume landing while a pause or the sweep still stops containers would have its
  new deployments cancelled by them.
- **After a resume** the API calls `previews.Manager.ServiceResumed` with the time the service
  had been paused. Previews opened during the pause never got the service (`deployPreview`
  skips it), so it is deployed there now, as `deployPreview` would have, one service only.
  `Push` skipped the service too but still recorded the branch's push head: when that push is
  newer than the pause and production has no deployment of its commit, it is queued as an
  ordinary push deployment (release freeze and audit as in `Push`). It supersedes the queued
  restart, unless that one already runs and it rolls out over it. A push from before the
  pause is left alone, so a rollback made then stays.
- **Automation.** Everything that starts containers on its own skips a paused service where it
  skips a deleted one or a sleeping preview: container recovery, runtime-health restarts (no
  live instance is left to check), node failover, drain and moves off a node, service node
  migration and take-offline (the volumes still move; nothing is restarted), automatic
  database failover (`cluster_promote.go`: a paused cluster's stopped primary is not replaced by
  a promoted replica) and the autoscaler (`AutoscaledServices` leaves it out). Cron reports
  `paused_reason: service_paused` and cancels a run in progress within its 15 s watch.
- **Databases.** A clustered database stops whole, members and proxies; member rows, roles and
  volume pins stay. The resume deployment is an ordinary cluster deployment over the existing
  volumes with the recorded primary, so no member is reseeded.
- **Routing.** `routing.Render` gives a paused public service's hostnames a placeholder router to the
  panel's `SERVICE_PAUSED` page (`errorpage.ServicePaused`, 503, no retry link) once no instance
  of it is routed, in place of the not-ready page and of a sleeping preview's wake page. It uses
  the not-ready router prefix, so it never counts as application traffic. Certificates of its
  domains keep renewing.
- **Clients.** `service pause` and `service resume` are entries of `cli/catalog`, which the CLI,
  `berth mcp` and the panel's `/mcp` share, so all three get them with the API's own scope and
  role checks; `service pause` is in the catalog's destructive list, and `service_paused` is one
  of the error codes the CLI and the MCP tools show with its message. The application SDKs
  have no management API and are unchanged.
- **Not covered.** A pause is per service, not per environment. Platform services (the project
  Valkey, D2, object storage) cannot be paused: they follow their capability. A service
  with no saved branch (it follows the repository's default branch) is not caught up with a
  push made during its pause: only a push event carries that branch's name.
  The quota still counts the service (configured limits, not running containers).

## Release controls

Code: `internal/core/release.go`, `internal/panel/releasepolicy` (rules, gate, timeout sweep),
`internal/panel/api/release.go`, `awaitApproval` in `internal/panel/deploy/scale.go`, wiring in
`cmd/berth-panel/scale.go`. Migration 0090 adds `release_policies`, `deployment_approvals` and
`deployments.awaiting_since` / `override_reason`. API contract in API.md "Release controls".

- **Policy storage.** One JSON policy per project and one org default (`project_id = ''`), through
  `OrgStore` (`ReleasePolicy`, `PutReleasePolicy`, `DeleteReleasePolicy`). `releasepolicy.Effective`
  reads the project's, else the org's, else none; a project's policy replaces the org's as a whole
  and there is no merge. No policy means no limits.
- **What it governs.** `Deployment.IsRelease()` is true for every trigger except `config`, `pr`,
  `wake`, `migrate` and `scale`: the platform re-running or previewing what is decided is not a
  release, so a freeze never stops a failover or a scale. The list names the non-releases on
  purpose: a trigger added later is a release until someone decides otherwise. Only production
  environments of application services are governed (`releasepolicy.Applies`: platform services
  and databases are exempt, their deployments are provisioning and member changes).
- **The gate is the only enforcement point.** `Hooks.Release` (`releasepolicy.Gate`) runs in
  `run.execute` before the project's deployment policy script (`Hooks.Admission`), for every
  deployment whatever queued it: API, push, promotion, webhook, retry, recovery. The check in
  `api.enqueue` (`releaseGuard`) exists only to answer the caller at once (`release_frozen`,
  owner-only deployers) and to take `override_reason`; skipping it would not skip the policy. The
  gate fails closed: an unreadable policy fails the deployment. A freeze fails the deployment with
  its reason; missing approvals call `awaitApproval`.
- **A held release stays `queued`.** `awaitApproval` sets `awaiting_since` and ends the run with
  `errAwaitingApproval` (not a failure). No new status: everything that cancels or supersedes a
  queued deployment (a user's cancel, a newer deployment, teardown, the sweep) applies to a held
  one unchanged. The queue
  skips rows with `awaiting_since` set (`deployments_awaiting` index). Code that waits for queued
  deployments to finish ignores held ones (`QueueScale`, failover `movedSince`, the autoscaler,
  `restoreOnSource`), since they may wait for hours. When a release goes live,
  `cancelHeldOlder` cancels held releases of the service created before it, so approving a stale
  release never puts an older version over a newer one.
- **Approvals.** `deployment_approvals` has one row per (deployment, user). Self-approval is
  allowed by default: whoever may approve (`CanApprove`) can approve a release they created, or
  leave it to someone else. The policy field `forbid_self_approval` (default false) turns that
  off: `CanApprove` then refuses the creator and `Approvals` leaves their row out of the count.
  Why this default: the owner asked that people with approval permission can approve on their own
  or have others approve. Enough approvals: `SetDeploymentAwaiting` with the zero time returns it
  to the queue and the orchestrator is kicked; the gate then runs again. If a freeze is active
  when the last approval arrives, `decide` leaves the release held (releasing it would only fail
  it at the gate) and writes "It deploys when the freeze ends" to the timeline. `GET .../approvals`
  uses `releasepolicy.Approvals`, so `required` and `approved` are real during a freeze. A
  rejection cancels with a CAS on `queued`. Changing or deleting a policy re-evaluates the org's
  held releases (`reevaluateAwaiting`: the ones the policy allows go to the queue). A sweep every
  minute (`releasepolicy.Sweeper`) cancels releases held longer than `approval_timeout_hours`,
  and, for the others, `releaseIfAllowed` returns to the queue each one `Check` now allows: that
  is how a release approved in a freeze goes out when the freeze ends. `Sweeper.Released` writes
  the timeline event and kicks the orchestrator.
- **Rollbacks pass freezes.** A rollback is the way out of a bad release, so freezes never refuse
  one. Approvals apply to it only with `rollback_needs_approval`.
- **Pushes in a freeze are not queued.** `previews.Manager.Push` asks `Deps.ReleaseFrozen` before
  it queues; during a freeze it queues nothing, the commit is still recorded as the branch head,
  and the skipped push is audited (`deployment.held`) and notified. Queueing it would only fail
  it at the gate. A push outside a freeze is audited `deployment.create` (actor `github`).
- **Who approves.** Roles come from the policy (`approvers`, default owner; the creator may
  approve their own release unless `forbid_self_approval` is set). `deploy:approve` is an OAuth scope that is not a default for any client,
  and is checked for approve, reject and `override_reason`. An agent that can `deploy` cannot approve
  its own release without that scope either. Owners can release past a policy with `override_reason`: the deployment is
  marked, audited (`deployment.override`) and announced.
- **Notifications.** One kind, `deployment.release_control`, with a `Phase`: awaiting, approved,
  rejected, expired, override, frozen (webhook bodies carry it as `phase`).
  `cmd/berth-panel/scale.go` installs `Hooks.Held` to send the awaiting notice from the
  orchestrator.

### Template image pull credentials

Template installation resolves image references before selecting pull credentials. Each image
service automatically uses the sole matching credential in the current organization; no match
pulls anonymously, and ambiguous matches require an explicit choice. The optional request map
`registry_credentials` is keyed by Compose service name; an empty value explicitly selects
anonymous access. The UI shows catalog-derived `images` metadata and the selection in both
normal and direct installation flows. It never handles a registry password.

Registry hosts are compared canonically: Docker Hub's aliases (`docker.io`, `index.docker.io`,
`registry-1.docker.io`, `registry.hub.docker.com`) are one registry and an explicit `:443` is
dropped. An attached image is rewritten to name the registry exactly as the credential does,
because deployment compares them verbatim.

Explicit credential attachment requires the installing actor to be an owner, matching ordinary
image-service creation. An automatic match for a member is not attached: the image is pulled
anonymously (as before automatic matching existed) and the install result carries a
`registry_credentials` warning for that service. The installer validates the chosen ID via OrgStore
and its host against the resolved image before provisioning databases or writing services.
The stored Source retains the credential ID for deployment and rollback; the existing deploy
path rechecks its registry host and decrypts it only for mTLS dispatch to the node agent.

## MCP (AI agents)

Berth serves AI agents over the Model Context Protocol in two forms, built from one package
(`cli/mcpserver`) and one command table (`cli/catalog`, the same table `berth help` prints):

- **`berth mcp`** (stdio, local): the CLI's own grant and HTTP client; every tool call is an
  ordinary `/api/v1` request from the user's machine.
- **`/mcp`** (Streamable HTTP, stateless, `internal/panel/mcp`): for agents that cannot run a
  local binary. Each request builds a server whose Doer dispatches tool calls **in-process into
  the `/api/v1` handler** with the caller's own `Authorization` header, a copy of the client
  address, and no cookie. Authentication, `bearerScopes`, roles, org binding, rate limits and
  audits all run unchanged; `internal/panel/mcp` never touches the store and adds no data path
  around the handler chain.

**Tools.** Seven tools share the command table, including `berth_context`, `berth_search` (offline,
over the table), `berth_read` (GET, batches up to 10), `berth_write`, `berth_deploy` (deploys
and follows the stream to the end), `berth_publish_static` (inline replacements, incremental patches or, on local stdio,
a local build directory, archive or file) and `berth_logs` (bounded). A few hundred routes as separate
tools would cost more context than most tasks use, and the split by read/write lets a client
auto-approve reads and confirm writes. Raw `{method, path}` calls are matched against the
table, so a hidden command is not reachable by its path either. A 2xx body is passed to the
model (cut at 24 KiB by default, still valid JSON); a non-2xx body is never passed on: only a
documented panel error (`catalog.ParsePanelError`) reaches the model, and anything else becomes
"panel returned HTTP n". Secret values in the `cli` echo are `<redacted>`.

**What is never offered.** Interactive shells, the SQL prompt, arbitrary storage file transfers,
`login`/`logout`/`panel`/`self-update`. On `/mcp`, also every command that needs `terminal` or
`platform:admin`, scopes a third-party client can never be granted.

**High-risk commands are hidden by default** (secret and credential reveal, database data and
SQL, KV/queue/storage contents, and the `node`, `platform` and `update` groups). They appear
only with `berth mcp --enable-high-risk` or `/mcp?high_risk=1`, and then still need the
grant's scope. The reason is prompt injection: anything a tool returns enters the model's
context, and text planted in a log line, a KV value or a repository can tell the agent to send
that context elsewhere. A revealed secret in the context is one instruction away from leaving.
Hiding the commands keeps that out of reach for the common case (deploy, read logs, change a
setting) and makes reaching it a deliberate choice for one task. Third-party grants add a
password step-up and a 1 h/24 h expiry to every high-risk scope.

**No JavaScript sandbox.** "Code mode" servers let the model write a script that calls many
routes in a sandbox. Berth does not: a sandbox (an embedded JS engine with resource limits) is
a large attack surface inside the control plane, every route it could reach would still have to
go through the same scope checks, and `berth_read` batches and `berth_search` already cover the
"many small reads" case that motivates it. Agents that want to script can call the CLI.

**Remote authorization.** `/mcp` accepts only bearer tokens. A third-party client finds the
authorization server through RFC 9728 protected resource metadata, identifies itself with a
client ID metadata document URL (fetched through the public-address guard and cached) or by
dynamic registration (`bdc_…`, unverified and shown as such), and signs the user in with
authorization code + PKCE and `resource=<panel>/mcp`. The consent page shows the client's name,
its ID domain and where the browser returns, and offers only what the policy allows. The grant's
audience is `mcp`: its tokens are refused by `/api/v1` itself and accepted only on `/mcp`, so a
leaked agent token cannot be replayed against the API or a cookie flow, and a CLI token keeps
working on both. CORS on `/mcp` and the OAuth endpoints is `*` without credentials, since only
an `Authorization` header authenticates and a browser never adds one on its own.

**Limits.** 120 tool calls per user per minute, 1 MiB requests, deploy follows capped at 10 min
remotely. Every change and high-risk read made through MCP is audited as `mcp.tool_called`
(tool and command, never arguments or results), next to the route's own audit.

Known gaps: loopback redirect ports are not compared (RFC 8252), even for metadata-document
clients; a registered client's name is whatever it said; a metadata-document client that is not
in the cache is listed under its host until it is next used; registered clients already in the
store keep working after `--mcp-dcr=false`; with `--mcp-scope-challenge`, one call lacking a
scope in a `berth_read` batch turns the whole response into a 403 challenge.

## Service kinds

`core.Service.Kind` (`services.kind`, migration 0083, default `http`) says what a service
serves. The name avoids "worker", which is a Project Worker (§26, `source.type: worker`, an
HTTP service).

- **Instances carry their kind.** A new instance records the service's kind
  (`instances.kind`), whether Berth set its Docker health check (`instances.healthcheck`) and,
  for grpc, `health.grpc_service` (`instances.grpc_service`), all fixed for the container's life. `routing.Render` and every health check (deploy wait,
  recovery, runtime loop, ingress check; `deploy.HealthProbe`) use those, never the service row,
  so editing the kind or the health command of a running service changes nothing until a
  deployment replaces its instances: a live HTTP/1.1 service switched to grpc keeps `http://`
  backends and HTTP probes, and is not restart-looped by gRPC probes it cannot answer. A
  (service, env) with instances of both kinds (a rollout across a kind change) gets one Traefik
  pool per (weight, kind), each with its own scheme and health check, weighted per instance;
  its routers use the gRPC-safe middleware set (below), which HTTP instances also survive.
- **http**: everything above, unchanged.
- **grpc**: a port is required. Its pools have `h2c://` backend URLs (cleartext HTTP/2 to the
  container; the `websecure` entrypoint negotiates HTTP/2 over TLS with clients) and a
  `healthCheck` with `mode: grpc`, which asks about the whole server (Traefik cannot name a
  service; the agent's probes ask about `health.grpc_service`). Its domain routers carry only the
  tenant response headers: the 502/504 HTML error pages, compression and the GET/HEAD retry
  router would break gRPC framing and trailers. The edge proxy is HTTP/1.1 to its backends, so
  gRPC never goes through it (`edgeOnly` leaves its backends in Traefik). A host on which the
  edge enforces anything (`EdgeHost.guarded`, decided from the full edge table, so a node
  without an edge proxy closes the same hosts; guarded means protection, a block-mode WAF (CRS and custom
  rules: a custom block rule only blocks where the profile blocks), or any script, whatever the fail mode) gets the `EDGE_UNAVAILABLE` page instead
  of a direct route, so a gRPC route is never silently unguarded. Long request streams:
  `websecure` keeps Traefik's 60 s `readTimeout` (API.md "kind"), deliberately: Traefik v3.8 has
  no header-read timeout, so it is also the slowloris bound for every tenant. gRPC-Web
  translation is out of scope.
- **background**: no port, not public, no domains (the API refuses them), no ingress routes
  and no HTTP check. Liveness is the container running under Docker's on-failure restart
  policy. With `health.command`, `RunContainer.healthcheck_command` becomes the container's
  Docker `HEALTHCHECK` in exec form (`["CMD", argv...]`, never `CMD-SHELL`: the argv is the
  user's and is never put through a shell), every second during a start period equal to
  `start_timeout_seconds`, then every `max(interval_seconds, 10 s)` (it execs in every replica,
  under gVisor too). The agent labels such containers `berth.healthcheck=1`; probe `container`
  reads Docker's status only for them, so an image's own `HEALTHCHECK` is never acted on. The
  deploy waits for `healthy` (`container_health_required`); the runtime loop treats a container
  without a Berth check as healthy while it runs and restarts one that stays unhealthy, without
  any traffic withdrawal (it has none). Agents advertise `Hello.container_healthcheck`; the
  registry refuses a `RunContainer` with a health command to an agent without it
  (`ErrHealthcheckUnsupported`), so a mixed fleet fails such a deploy with an upgrade message
  before any container is created. The probe's detail is redacted in full and only then cut to
  300 bytes on a rune boundary.
- **static** uses zero instances and port 0. The same service can accept direct uploads
  and Git builds when a repository is configured. See [the publishing API](API.md#zero-container-edge-static-sites).

### Static site lifecycle

A direct site uses `source.type: static`. Older static services with a Git source and no
repository follow the same path. Creating a public site allocates the production hostname
in the same transaction. Routing emits a waiting `EdgeStatic` until the first live bundle.
A missing edge capability fails closed. The additive protobuf fields let older agents
continue serving existing bundles. Agents without `Hello.static_waiting` retain the
not-ready page until a bundle is available. Upgrade ingress agents for waiting pages, viewers and
listings. On supported agents the waiting page polls the uncached `/_berth/static-ready`
endpoint and reloads when the site becomes live.

The browser and CLI pack directories without invoking a shell. Both apply the root
`.berthignore` before packing, matching Go path patterns per component and treating
a whole `**` component as zero or more directories. The API accepts raw files,
archives or JSON file arrays. All publish paths use project authorization, per-user
and per-org limits, quotas, release policy and one queue. A bearer grant needs `deploy`
for content and additionally `services:write` for site-wide settings. The packer validates normalized
paths, link types, expansion size and file counts before producing an immutable `.site`.
It sorts upload paths, precompresses eligible files and compiles repository rules together
with service redirects and header overrides. Optional wrapper removal and single HTML
promotion happen before packing. Git builds use the configured output directory.

The panel persists bundles locally, in a project storage bucket or in external S3, sealing
storage metadata per bundle with the org DEK. The live SHA-256 and compiled rules decide
whether an upload can reuse the current deployment. An explicit base version is checked
before packing and again inside the queue transaction. The transaction records the bundle,
deployment, initial log and timeline together. Failed transactions discard the new object.
The API resolves retained snapshots through the caller's OrgStore on every read, including
cache hits. It checks service, environment and digest against the requested deployment.
A bounded LRU stores manifests. Opening a bundle verifies its digest and uses a private,
size-limited temporary file for random access. The API never interprets visitor file
paths as panel filesystem paths.

Git runs `queued → building → staging → switching → live`. Direct uploads and rollback
skip building. The orchestrator stages each ingress copy, records timing, switches the live
pointer and refreshes routes. Rollback reuses a retained bundle and its rules. Web, CLI and
MCP use the same persisted deployment log, timeline and SSE stream. Build-log search works
independently of runtime log collection. The service sidebar keeps the usual navigation,
adds Artifact Studio for static sites and omits container-only views. Overview shows publishing and
the current deployment. History, logs, snapshot files and settings have separate views.

Edge serves assets with Brotli/gzip negotiation, clean URLs, SPA fallback and WAF response
inspection. Without an index, the opt-in viewer renders a single supported media asset,
PDF or escaped text (first 256 KiB). The opt-in directory listing is paginated. Generated
pages use escaped templates, a nonce-based CSP, `nosniff` and `no-store`. They do not
inherit uploaded response headers or toolbar scripts. When the production host has
an active Evumi collection profile, the template loads `/_berth/a.js` with the page
nonce and posts to `/_berth/a/e`. Both are aliases of the first-party proxy. The CSP
allows only scripts carrying that nonce and connections to the same origin. Waiting
pages use the readiness poll alone. The orchestrator scans expiry
at startup and once per minute. It rechecks the site under the pause lock and transaction,
records `service.static_expired` and uses the normal pause path to withdraw routes.
History and retained bundles survive. Clear or extend expiry before resuming.

### Berth Artifacts

Studio, the CLI and MCP patch the same live bundle. The packer reads retained entries
one at a time and records how many compiled rules came from files so that a later edit
can replace service rules without losing repository rules. Diff compares verified
manifest metadata. Fork streams the original verified bytes to the destination's storage.
Sandbox export reuses a node-bound, single-use upload on the mTLS agent channel. The
worker filters a tar stream rooted in the workspace, rejects links and special files and
applies sandbox redaction. The panel validates and packs the result before queueing.
Only the workspace transfer accepts raw content. Builder transfers still require a
validated site. New services, domains and deployment records commit together.

Each artifact is a standard static service. A fork gets its own ID, hostname and
deployment history. The quota checker charges static sites to `max_static_sites`
(default 100) and retained bytes to `max_static_mb`. Container slots, CPU and memory
remain independent. Direct uploads and Git builds share the organization lock and
recheck storage against the final object before committing its metadata.

Static sites live directly under their project's services view and remain visible on the
project canvas alongside other services and dependency edges. `GET /orgs/{org}/artifacts`
computes production targets from scoped projects, batches service status and groups
Edge totals by service and day once per telemetry shard. A warm day replaces pruned
hours. Coverage masks exclude duplicate legacy rows during backfill. The registry
snapshots pending counters in one pass. Visitors are a union of HLL sketches within
each UTC day, summed over the window. The seven-day chart always ends today.

An active provider and the site's `auto_evumi` / expiry policy control a background
job after creation, fork or settings changes. The job rechecks committed state and
tracks production through the analytics capability. Only a grant for this service
can supply its Evumi site. The OAuth callback schedules collection after consent.
Teardown and TTL pause drop the local binding before route withdrawal. Edge metrics
continue to work when Evumi is unavailable.

Studio shares the Worker workspace's
CodeMirror editor, file explorer, panel separators, toolbar and narrow-screen navigation.
Only panel dimensions persist locally. Studio holds edits in memory, reuses the lazy
Highlights tokenizer and Prettier worker and previews drafts in an opaque
`allow-scripts` iframe. A dedicated sandboxed document receives the draft through a
one-use message port. Its CSP blocks network access from draft scripts. Text comparisons
load only the selected pair of source files.

Edge uses local Markdown parsing and escaped templates for documents and data. Previews
read up to 256 KiB, tables show at most 200 rows and 32 columns, and galleries paginate
at 100 items. The panel resolves same-project proxy bindings to reachable numeric instance
addresses in the site's environment. Edge checks the longest prefix first and retains
the site's gate and WAF. State requests are limited by service and IP. The authenticated
ingress forwards them by mTLS to the panel, which checks the current site, domain,
environment and write policy and uses the existing project KV manager. Storage credentials
stay inside the platform. See [Artifact settings](API.md#artifact-settings-and-same-origin-endpoints)
for limits. Upgrade both ingress and sandbox agents when deploying these features.

## Public TCP/UDP port exposure

Non-HTTP TCP/UDP services can publish ports through two modes (`services/{service}/public-ports`,
enforcing per-org `max_public_ports` quotas and default allocatable range `20000–29999` plus
platform-allowlisted custom ports):

- **Phase 1 Direct (`mode: "direct"`)**: binds `host_port` on the service's worker node and
  applies per-port `allow_cidrs` (and optional per-IP UDP packet rate limits) in host firewall
  chains (Docker `DOCKER-USER` or Podman `mangle/FORWARD`), argv-only.
- **Phase 2 Forwarded (`mode: "forwarded"`)**: runs an L4 TCP forwarder on a designated ingress
  or listener node's `dataplane`, forwarding over the encrypted node mesh to the worker container
  with optional `PROXY` protocol and CIDR filtering, so services can expose stable public TCP
  ports without moving containers onto the ingress host. A node whose agent stream dropped keeps its backends for the same reconnect window as in
  the HTTP routes and the east-west proxies (`presence.Clock`).

## RBAC, project isolation, backup encryption and ChatOps

- **Capability RBAC & project isolation**: org roles are `owner`, `eng` (legacy `member`
  aliases `eng`), `qa`, and `viewer`, with `access_scope` (`all_projects` or `selected_projects`)
  and per-project grants/overrides (`admin`, `eng`, `qa`, `viewer`). Architecture mutations
  require `owner`/`admin`/`eng`, while `qa` can deploy, approve/reject when policy `approver_roles`
  permits, manage variables, triage errors, and manage alert silences/monitors. CI/CD machine
  tokens (`bmt_*`, `viewer`/`qa`/`eng`, never `owner`, optionally project- and CIDR-scoped) and
  production deploy hooks (`bdh_*`) authenticate headless pipelines without exposing personal
  sessions. GitHub Actions jobs can instead exchange their OIDC token for a 15-minute deploy grant
  (`bdg_*`, `api/deploy_trusts.go`) bound to one service and environment by a deploy trust; a route
  list and an `OrgStore` wrapper keep it there.
- **Backup envelope encryption, restore & volume backups**: optional per-org passphrase
  encryption derives an Argon2id KEK and seals database dumps, PostgreSQL PITR WAL/base archives,
  and application volume backups (`online` or `quiesce`, exclude globs) in framed
  XChaCha20-Poly1305 (`BERTHBK1`) with monotonic key versions so historical backups remain
  readable across rotations. One-click restores create a new database or perform
  generational volume swaps/clones (`service_volume_generations`) with rollback safety; owners
  can also prepare single-use audited raw/decrypted downloads.
- **ChatOps & incident hygiene**: paired account chat identities (Telegram, Slack, Feishu,
  Discord) let policy-authorized approvers approve/reject held production releases directly from
  interactive notifications (`POST /notify-interactions/{provider}/{org}/{channel}` with native
  signature verification). PagerDuty Events API v2 channels, per-channel `project_ids` routing,
  alert silences (suppressing outbound notices while recording `silenced: true` incidents),
  `p95_latency_ms` / `in_flight_per_replica` autoscale signals, platform SMTP mail UI, and
  public status pages complete the operational loop.

## Optional Service OpenTelemetry (`berth-otel`)

Service OpenTelemetry runs as the fourth optional platform plugin (`cmd/berth-otel`,
`internal/otelengine`, `internal/panel/otel`, `internal/panel/otelstore`,
`internal/agent/otelplugin`) with `internal/otelwire` isolating `berth-agent` from any OTLP
protobuf imports:

- **Dual-socket zero-network isolation**: `berth-otel` runs inside the `CLONE_NEWNET` + `chroot` +
  cgroup v2 sandbox with `--listen-fd 3` (`otel.sock`) for bridge OTLP ingestion and `--egress-fd 4`
  (`otel-egress.sock`, h2c multiplexed) for outbound export through `berth-agent`'s `EgressRelay`.
  External destination headers stay strictly in `berth-agent` RAM and never enter `berth-otel`.
- **Three-hop reporting**:
  1. App containers send OTLP/HTTP (`:7300/v1/otel`, protobuf/JSON + gzip ≤ 1 MiB) or OTLP/gRPC
     (`--otel-grpc-port`, default `:7303`) with deterministic per-instance Bearer token
     `botel_<hmac>` derived from `<DataDir>/otel.key`. The agent verifies bridge ownership,
     rate-limits (`50 req/s` / `2 MiB/s` per instance, `200 req/s` / `8 MiB/s` per org), and
     rebuilds token maps and container redactors from labels on restart. `berth-otel` locks
     `berth.*` attributes and redacts all strings via `redact.Redactor` (Hard Rule #5). Optional
     `edge_tracing: true` enables Traefik v3 loopback OTLP root spans demuxed by
     `traefik.router.name` with sensitive headers stripped; optional `browser_rum: true` exposes
     first-party `POST /_berth/otel/v1/traces` on bound service domains with strict `Origin`
     allowlist checks and per-IP/per-host rate limiting (`internal/agent/edge/otel_rum.go`).
  2. `berth-otel` aggregates 1-minute RED buckets (40-bucket log latency histogram, 200 ops/min
     cap overflowing to `__other__`) and smart-retains traces (100% errors & slow ≥
     `slow_threshold_ms`, default `10%` fast normal, max 64 spans/trace; at most 2048 traces and, in memory, a quarter of the process memory limit —
     32 MiB without one — evicting normal, then slow, then error traces), drained every 5 s via
     compressed `AgentMessage.otel_batch` (`OtelTelemetryBatch`, ≤ 512 KiB compressed) with
     `OtelBatchAck` (`throttle_ms` backpressure, 8 MiB RAM queue, 4 MiB `otel-state.json` spool,
     `+5m` / `-retention_days` clock-skew guard, cross-node W3C `trace_id` stitching).
  3. Optional org-scoped `otel_destinations` (filterable by `project_ids`) forward over `--egress-fd 4` to public
     `https://` OTLP/HTTP or OTLP/gRPC endpoints (`outbound.PublicGuard` + `DialDeny`, TLS 1.2+,
     no redirects) or same-org Berth services (e.g., built-in `otel-lgtm`, `jaeger`, and
     `victoriatraces` templates) resolved server-side by the panel.
- **Per-org isolated SQLite storage**: `<DataDir>/otel/<org-slug>/{traces.db,metrics.db,errors.db}`
  (lazy creation, immutable slug validation + `otel_meta.org_id` guard, bounded 32-org LRU pool
  with 5-minute idle TTL, WAL + `auto_vacuum = INCREMENTAL` + `wal_checkpoint(TRUNCATE)`).
  Dual-trigger FIFO retention enforces `retention_days` (default 90; 1m RED and 1m error buckets
  kept 7 days) and `max_storage_mb_per_org` (default 100 MB, evicting to 85% watermark while
  protecting `metrics.db` up to 20%).
- **Lightweight Error Tracking, hooks and alerts**: `berth-otel` extracts and fingerprints OTLP
  span exceptions and error logs across Go/JS/TS/Python (preserving oversized Python traceback
  tails and skipping framework frames for `culprit`), persisting grouped issues and 1m/1h
  occurrence buckets in `errors.db` with `open`/`resolved`/`ignored` triage and automatic
  regression reopen. Integrates with `berth-moe` for `otel_sampling` (60 s loop),
  `otel_alert` (alert enrichment/suppression), and `otel_error_group` (LRU-cached, ≤ 10/min/svc),
  and adds `otel_error_rate`, `otel_p95_latency`, `otel_dropped`, `error_new`, and `error_spike`
  alert rules. See [OTEL.md](OTEL.md) for the complete architecture, storage layout, and workflow.

## Tiered telemetry storage (hot / warm 3-year / cold Parquet)

High-frequency telemetry and analytics are physically isolated from `berth.db` (and PostgreSQL
control-plane databases) under `--data-dir`, keeping `CGO_ENABLED=0` static compilation and
bounded panel memory:

- **Hot working DBs (`internal/panel/telemetry`, `internal/panel/otelstore`)**:
  `<DataDir>/telemetry/system/hot.db` (node metrics `1m`/`1h`) and
  `<DataDir>/telemetry/orgs/<org-slug>/hot.db` (edge traffic hourly, service metrics `1m`/`1h`,
  HTTP metrics `1m`/`1h`, WAF events) use SQLite WAL (`synchronous=NORMAL`, LRU handle pool
  capped at 32 orgs / 5-minute idle TTL). On startup, `telemetry.Manager.BackfillFromMainStore`
  performs a one-time non-blocking backfill from legacy `berth.db` / PostgreSQL tables and
  records `telemetry.migrated_v1` in `system_settings`.
- **Warm 3-year yearly shards (`stats-<YYYY>.db`)**: completed UTC days roll up into yearly
  SQLite shards under `<DataDir>/telemetry/{system,orgs/<org-slug>}/stats-<YYYY>.db` and
  `<DataDir>/otel/<org-slug>/stats-<YYYY>.db` (up to `1095` days / 3 years). Every shard stores
  `telemetry_meta` (`scope`, `org_id`, `shard_kind`, `shard_year`, `sealed`). Prior years seal
  past Jan 1 + 24h (`VACUUM`, `journal_mode=DELETE`, `chmod 0400`) and open with `immutable=1`;
  expired years are removed cleanly via `os.Remove`. Warm shards are included by default in
  `.bdr` v2 backups and `panelmove`, and have dedicated `berth-panel telemetry-backup` /
  `telemetry-restore` commands for PostgreSQL panels.
- **Optional Cold Parquet archives (`internal/panel/coldarchive`)**: when enabled under Platform
  Settings → Telemetry storage (`mode`: `local`, `s3`, or `s3_only`), completed UTC days of raw
  `otel-traces` and `waf-events` — plus 100% full-fidelity raw `edge-events` micro-batches when
  `raw_ingest.enabled` is turned on — stream via pure-Go `parquet-go` (Zstd) into
  `<DataDir>/archive/orgs/<org-slug>/<dataset>/dt=YYYY-MM-DD/part-NNNN.parquet[.berth]`
  with optional XChaCha20-Poly1305 encryption (`disaster.NewEncryptedWriter`, data key sealed
  under `secrets.Box` in `system_settings`), atomic per-org `manifest.json`, Archive-Before-Prune
  watermarks (`pause_prune` compliance mode), incremental S3/R2 sync (a panel without its local
  index, or with the one of a backup, merges the bucket's into it before it archives or ingests;
  a restore marks the index for that), `panelmove` pre-copy
  (`/api/v1/panel-move/archive/`), `berth-panel archive status|export|sync-down`, and org-scoped
  Parquet download + single-day `trace_id`/`request_id` lookup APIs.
- **High-scale Edge hosting, 100% raw micro-batch ingest & Compaction (`internal/agent/edge`,
  `internal/panel/coldarchive/ingest.go`, `compact.go`)**: ingress nodes use a 32-shard traffic
  collector with configurable HyperLogLog precision (`p=10/12/14`, exact downfolding merge),
  `RWMutex` + singleflight static bundle pool with a 16-shard 128 MiB hot file cache, pooled
  32 KiB reverse-proxy copy buffers, and a 16-shard lock-minimal ring buffer + crash-safe local
  disk spool (`<DataDir>/edge/raw-spool/`) that encodes 100% of raw Edge HTTP events (zero
  sampling) into Zstd Parquet micro-batches. In plaintext S3/R2 modes, `berth-panel` issues
  single-use 5-minute presigned PUT URLs over unary mTLS gRPC (`RequestRawParquetUpload` /
  `CommitRawParquetUpload`) so S3 credentials never leave the panel while bulk uploads bypass
  panel bandwidth; in `local`/`encrypted` modes batches relay over mTLS. Every committed batch
  is verified for exact size, SHA-256, Parquet validity, and per-row `org_id` isolation. Background
  and on-demand compaction (`CompactOrg`) merges micro-parts into sorted, 65,536-row-group Parquet
  files (`compacted: true`) while scrubbing `pending_purges` and draining `pending_deletes`.
- **Optional isolated DuckDB read-only query plugin (`internal/panel/duckquery`)**: keeps
  `berth-panel` pure Go (`CGO_ENABLED=0`) and 0 B RAM when idle. Manages a pinned official
  `duckdb` CLI release (`v2.0.1`, SHA-256 verified, pure-Go tar/gzip extract, overridable via
  `--duckdb-bin` / `BERTH_DUCKDB_BIN` and `BERTH_DUCKDB_MIRROR`). `POST /orgs/{org}/telemetry/query`
  accepts only strictly typed structured queries (no raw user SQL), stages that org's verified,
  decrypted, purge-scrubbed partitions into a private `0700` directory (capped by `max_scan_mb`),
  and runs an argv-only transient DuckDB subprocess locked down with `allowed_directories`,
  `enable_external_access = false`, `autoinstall/autoload_known_extensions = false`, `memory_limit`,
  `threads`, `lock_configuration = true`, mandatory `org_id` predicate, and process-group kill on
  timeout. See [proposals/high-scale-parquet-duckdb.md](proposals/high-scale-parquet-duckdb.md).
- **Deletion purge & backup consistency**: deleting a service or project (`deploy.Hooks.ServicesDeleted`)
  synchronously purges all matching rows across hot SQLite (`hot.db`, `otel/{traces,metrics}.db`),
  active and sealed (`0400`) warm yearly shards (`PurgeSealedShard` checks existence read-only
  before unsealing, deleting, `VACUUM`ing, removing WAL/SHM, and re-sealing `0400`), and cold
  Parquet partitions (persisting `pending_purges` in `manifest.json` first for crash/S3-outage
  durability, filtering reads/exports immediately, rewriting mixed partitions, deleting exclusive
  partitions locally and on S3, and retrying on sweeps). Scheduled DR (`disaster.Config.BackupOnce`)
  invokes `telemetry.Manager.PrepareBackup` before snapshotting to flush completed daily warm
  rollups and pending cold purges, supports `--dr-include-hot-telemetry` (including `traces.db`)
  and `--dr-include-cold-archive`, records per-tier counts in `Manifest.Telemetry`, and verifies
  SQLite ownership plus cold Parquet SHA-256 digests against `manifest.json` on restore. See
  [proposals/tiered-telemetry-storage.md](proposals/tiered-telemetry-storage.md).

## PostgreSQL store (optional)

SQLite stays the default: `berth.db` in the data directory, WAL, `synchronous=FULL`. With
`--database-url postgres://...` (env `BERTH_DATABASE_URL`, or `--database-url-file`) the panel
keeps its own state in PostgreSQL instead. [POSTGRES.md](POSTGRES.md) is the operator guide; this
section is the design.

**One implementation, two engines.** `internal/panel/store/sqlite` implements `store.Store` over
`database/sql`; its package name is historical and it serves both engines (`DB.pg`). Queries are
written once, in the SQLite dialect with `?` placeholders. `sqlConn`/`sqlTx` (`dialect.go`)
rewrite a statement for PostgreSQL on its way to the driver (`?` to `$n`, `INSERT OR IGNORE` to
`ON CONFLICT DO NOTHING`, `instr` to `strpos`, scalar `max(a, b)` to `GREATEST`, `LIMIT -1`), and
`pgArgs` maps booleans to 0/1 and a nil `[]byte` to an empty blob, as SQLite stores them. The few
queries that read inside JSON columns (`sqljson.go`) and the email lookup branch on `DB.pg`.
Statements must stay in the common subset: PostgreSQL infers a parameter's type from its context,
so a parameter compared with an integer literal is `CAST(? AS BIGINT)`, and a column named in
`ON CONFLICT ... DO UPDATE SET c = t.c + excluded.c` is table-qualified. Time stays an integer
(nanoseconds, `BIGINT`), booleans stay integers, JSON stays `TEXT`.

**Schema per engine.** `migrations/` is SQLite's history. `migrations_pg/` is a baseline
(`0094_baseline.sql`: SQLite's schema at 0094 translated once: `BIGINT`, `BYTEA`, identity
columns, plpgsql versions of the five triggers, `lower()` unique indexes where SQLite used
`COLLATE NOCASE`) followed by one file per later migration under the same name. A migration
added for SQLite therefore needs a `migrations_pg/` twin; `TestMigrationHistoriesMatch` fails
without it and `TestSchemasMatch` (PostgreSQL run) compares every table and column of the two
schemas. SQLite's implicit `rowid`, used as the insertion-order tie-breaker in `ORDER BY ...,
rowid DESC`, is an identity column named `rowid` on the tables whose queries use it
(deployments, cron_runs, audit_log, scale_events, orgs, worker_versions, deployment_approvals).

**Transactions.** SQLite's `IMMEDIATE` transactions run one writer at a time and the store's
read-then-write sequences rely on that. On PostgreSQL every `Tx`/`atomic` takes
`pg_advisory_xact_lock` first, the same exclusion, also across panels. A bare failed statement
aborts a PostgreSQL transaction (SQLite continues), so a statement whose failure the code handles
runs in a savepoint (`DB.savepoint`, used by `CreateService`'s slug retry). Reads and
single-statement writes outside a transaction are not serialized. The lock is deliberately
conservative: it keeps both engines behaviourally identical and can be narrowed per method later.

**One panel per database.** The panel's loops assume they are alone. `DB.AcquireSingleWriter`
holds a session advisory lock for the life of the process; a second panel on the same database
fails at start with a clear error, and a panel whose lock connection breaks stops. This is not
active/active; the database is a place to keep state, not a failover mechanism for the panel.

**Features that work on `berth.db` as a file refuse with PostgreSQL**, loudly and before they
touch anything: control-plane backups (`--dr-*`, `berth-panel backup`), `--standby`, panel
moves (`panelmove.Config.Unsupported`: starting one is refused), `berth-panel retire`,
`move-headscale`, and the in-panel panel self-update (its safety net is the `VACUUM INTO` pre-upgrade copy; agent rollouts still work).
A `store-backend` marker file in the data directory (`internal/panel/store/backend`) lets the
offline commands refuse, and keeps a directory that belongs to a PostgreSQL panel from silently
starting an empty SQLite one. `master.key` and `ca/` still live in the data directory and still
have to be backed up with the database.

**Migration.** `berth-panel migrate-db --from <berth.db|data dir> --to <url>` snapshots the SQLite
file (`VACUUM INTO`, the original is untouched), migrates the snapshot to this binary's schema,
and copies every table into an empty PostgreSQL database in one transaction (tables in foreign
key order, batched multi-row inserts, identity sequences moved past the copied values), then
compares each table's row count on both sides. Any mismatch rolls everything back. A non-empty
target is refused. On success the data directory is marked as a PostgreSQL panel.

**Tests.** The store suite (`internal/panel/store/sqlite`, including every cross-tenant test)
runs on SQLite always and on PostgreSQL too when `BERTH_TEST_PG_DSN` is set: each test gets a
database cloned from one migrated template. Tests that rewrite the SQLite schema to replay an old
migration are SQLite-only (`skipPG`).

## Isolated sandboxes

Sandboxes (`internal/panel/sandboxes`, `internal/agent/docker/sandbox.go`, `internal/agent/sandbox.go`,
`docs/proposals/sandboxes.md`) are ephemeral, org-scoped containers for AI agents, code
interpreters and one-off scripts, isolated from production services and deployments:

- **Container & label isolation:** every sandbox carries `berth.managed=1`,
  `berth.sandbox=<sandbox_id>`, `berth.org=<org_id>`, and `berth.sandbox.deadline=<unix>`, never
  `berth.instance`, `berth.job` or `berth.system`. Production terminals (`ExecStart`), deployment
  recovery and log collectors ignore sandbox containers; `SandboxExecStart` and `SandboxFileOp`
  refuse any container whose `berth.sandbox` / `berth.org` labels do not match.
- **Runtime & hardening:** sandboxes require `runsc` (gVisor) by default and fail closed when no
  gVisor worker is available; `runtime_mode: "standard"` requires platform opt-in
  (`sandbox_settings.allow_standard_runtime`) and is audited. Containers run as UID/GID `1000:1000`
  in `/home/user` with `CapDrop: ["ALL"]`, `no-new-privileges:true`, `Privileged: false`,
  `MemorySwap == Memory` (swap disabled), bounded `PidsLimit` (default 256), `RestartPolicy: no`,
  and by default `ReadonlyRootfs: true` with size-bounded `tmpfs` mounts on `/home/user` (default
  256 MiB) and `/tmp`.
- **Network isolation:** `isolated` (default) uses `NetworkMode: "none"`. `internet` and
  `allowlist` lazily attach the node's single `berth-sandbox` bridge (`bsx-egress`,
  `enable_icc=false` / Podman `isolate=true`), governed by dedicated `BERTH-SBX-FWD` (mangle
  `FORWARD` on Podman, `DOCKER-USER` on Docker) and `BERTH-SBX-IN` chains that drop inter-sandbox
  ICC, tenant `bth-+` bridges, RFC 1918 / ULA / CGNAT / link-local / cloud metadata / host /
  backend / VIP addresses and all host ports except DNS 53 and (for `allowlist`) the lazily started
  node egress proxy (`internal/agent/sandbox_proxy.go`), while `SandboxBlockedFwdIPs` blocks
  direct forwarded egress from `allowlist` containers so traffic cannot bypass the domain proxy.
- **Exec & file I/O:** `SandboxExecStart` runs non-TTY exec (`Tty: false`, `stdcopy.StdCopy`) as
  `1000:1000` with per-stream `redact.Stream` secret redaction (hard rule 5), output budgets, and
  process-tree timeout termination (`exit_code: 124`). `SandboxFileOp` (`read`, `write`, `list`,
  `delete`) executes argv-only inside the container as `1000:1000` via `execio` rather than Docker's
  archive API, keeping gVisor/Podman compatibility and kernel permission enforcement.
- **Lifecycle & memory discipline:** default 5-minute inactivity timeout (refreshed by exec, file
  ops and `ExtendTimeout`) and an unbreakable 24-hour hard lifetime enforced both by the panel
  reaper (15 s tick) and by the agent's local deadline watchdog (sleeps with zero timers when 0
  sandboxes are active); `Hello.sandboxes_running` reconciles orphans on reconnect; draining a node
  destroys ephemeral sandboxes, and stops persistent ones, so they never block drains. Env vars are sealed per org with
  `secrets.Box` (`purpose = "sandbox-env"`) and cleared once a sandbox reaches a terminal state.
- **P1 capabilities:** dynamic agent-side TCP preview port forwarder (`SandboxExposePort`, max 2
  ports on non-isolated sandboxes, routed through Traefik + `edge` protection when `protected: true`
  with both org-member login and one-time `access_token` verified in constant time against
  `EdgeHost.sandbox_token_hash` via `X-Berth-Sandbox-Token`, `Authorization: Bearer`,
  `_berth_sandbox_token` → `__Host-berth_sandbox` cookie, stripped before reaching the sandbox),
  encrypted S3 workspace snapshots (`SandboxSnapshotOp`, reusing org backup S3 targets and
  `backupcrypto` subkeys, with best-effort S3 `RemoveObject` on `DeleteSnapshot`), and optional
  background template image pre-pull / warm empty container pool (`SandboxPoolSync`, warm pool
  default `0` so idle memory stays flat).
- **P2 Sandbox Platform (`docs/proposals/sandbox-platform.md`, P2a–P2f):**
  - *Real-engine baseline (P2a):* `//go:build docker` integration suite (`internal/agent/docker/sandbox_docker_test.go`, `internal/agent/eastwest/sandbox_iptables_docker_test.go`), host verification script (`scripts/verify-sandboxes-host.sh`), and `tmpfs` workspace cap (`≤ 75%` of `memory_mb`).
  - *Credentials & proxy secret injection (P2b):* `bmt_` machine tokens support `sandboxes:read`/`sandboxes:write` (org-wide or project-scoped via `/orgs/{org}/projects/{project}/sandboxes...`); short-lived Ed25519 single-sandbox tokens (`internal/sandboxtoken`, `bst_v1.*`) bind one `(org, sandbox, node, capabilities, epoch, jti)` with instant revocation via `SyncSandboxAuth`; `egress_secrets` keeps upstream API keys exclusively in the host-side allowlist proxy (`internal/agent/sandbox_proxy.go`), injecting headers on matching HTTPS targets while exposing only placeholders + local gateway base URLs inside the container.
  - *Persistence & memory pause/resume (P2c):* `storage_mode: "volume"` mounts a named volume (`berth-sbx-<org>-<sbx>`, never a host bind mount) at `/home/user`, unlocks `lifecycle_mode: "persistent"` (no 24h cap) and `stop`/`start`/`revert`/`fork`; `workspace_mode: "read-only"` mounts `/home/user` read-only while keeping `/tmp` writable; gVisor memory checkpoint/restore (`PauseSandbox`/`ResumeSandbox`, gated by `Hello.sandbox_checkpoint`, with optional encrypted S3 archive and `cold_start` / `fallback: "stop"` recovery) frees container RAM while preserving live processes and interpreter state.
  - *Volume ownership:* a row's `volume_name` is the claim on its volume. Only an explicit kill or delete, or `idle_action: "kill"`, destroys the volume. Each clears the claim, gives the row its final status, clears its secrets and records the removal in `sandbox_removals` (migration `0131`) in one transaction; the record goes only when the node confirms. Every `Hello` repeats what is left, and the reaper does every 10 minutes, so a delete outlives an offline node or a failed volume removal although the row is gone. Every other cleanup sends `StopSandbox{keep_volume: true}`: a failed idle stop or pause is retried with backoff (`volume_guard.go`) and leaves the row as it is, and a leftover container is removed without its volume on reconnect, also when the panel has no row for it (its database may be an older backup). A failed first create still removes its empty volume.
  - *Startup process:* `CreateSandbox.startup` is supervised by the agent (`internal/agent/docker/sandbox_startup.go`), not the container's entrypoint, which stays the keepalive. It is an exec like the managed processes, with ID `startup`; its restart policy and state live in a 0600 file in the agent's data directory, so a restarted agent adopts the running process by its tag instead of launching a second one. Exits back off from 1 s to 60 s. Stop sends TERM to the process tree and waits up to 20 s. `Hello.sandbox_startup` gates placement.
  - *Image change:* `PATCH` on a stopped volume sandbox swaps the image for the next start; the volume, ID and startup process stay.
  - *Nested sandbox (`CreateSandbox.nested_sandbox`):* since release-20261123.1 runsc applies the container's seccomp profile inside the sandbox, and Docker's default profile allows `unshare`, `mount` and namespace flags of `clone` only with `CAP_SYS_ADMIN`. That stops bubblewrap, which Codex runs its commands in. For the built-in `bosun-codex` image alone the agent sends Docker's profile plus one rule (`sandbox_seccomp.go`), and only under `runsc` on Docker: there the profile filters calls into gVisor's own kernel, while the filters between gVisor and the host do not change. Capabilities stay dropped.
  - *Direct worker data plane (P2d):* each worker with active sandboxes lazily binds `internal/agent/sandboxdata` on its backend IP (0 ports / 0 goroutines when idle), advertised via `Hello`/`Heartbeat.sandbox_data_port` and routed once per node by Traefik (`internal/panel/routing/sandbox_data.go`: `https://sbx.<base>/v1/n/<node_id>/sandboxes/<sbx>/...`, zero per-sandbox reloads), supporting streaming binary upload/download and `tar.gz` directory sync up to 1 GiB with automatic Panel fallback.
  - *Platform primitives & SDKs (P2e):* managed background processes (`SandboxProcessOp`, max 16/sandbox, 1 MiB redacted ring buffer), debounced SSE file watch (`/files/watch`, `inotifywait` with POSIX polling fallback), and an offline-capable stateful Python Code Interpreter (`code-interpreter` template + `/tmp/.berth-kerneld.sock` Unix-socket kernel daemon, redacted rich outputs), with parity across JS/TS (`sdk/js-berth`), Python (`sdk/python`), Go (`sdk/go`), and CLI (`cli/catalog/specs_sandbox.go`).
  - *Immutable usage ledger (P2f):* append-only `sandbox_usage_slices` + `sandbox_usage_daily` tables (migrations `0110`–`0111`, SQLite & PostgreSQL), settled idempotently every 60 s and on transitions (`internal/panel/sandboxes/metering.go`) with `external_user_id` attribution, decoupled from 7-day sandbox pruning and queryable/exportable as CSV or NDJSON.


## Unified cloud compute lifecycle & GitHub Actions runners

Migration `0117_cloud_machines_and_gh_runners.sql` (SQLite and PostgreSQL twins) adds platform-level
elastic cloud provisioning (`internal/panel/cloudprov`, `internal/panel/machines`) and cost-first
self-hosted GitHub Actions runners (`internal/panel/ghrunner`, `internal/agent/docker/runner.go`).

- **Pluggable cloud providers (`internal/panel/cloudprov`):** `Provider` abstracts VM creation,
  lookup, tag-filtered listing, idempotent deletion, catalog discovery, and billing capabilities
  (`BillingSecond` vs `BillingHour`, `SupportsSpot`, `SupportsLabels`, `SupportsUserData`).
  Built-in pure-Go REST drivers ship for **GCP Compute Engine** (`cloudprov/gcp`, RS256 Service
  Account OAuth2 JWT + Spot VM), **Vultr v2** (`cloudprov/vultr`, Snapshot/OS + hourly billing),
  **AWS EC2** (`cloudprov/aws`, SigV4 + Spot), **Hetzner Cloud** (`cloudprov/hetzner`, ARM64 `cax*`
  + hourly billing), and **Oracle Cloud OCI** (`cloudprov/oci`, RSA-SHA256 HTTP Request Signatures +
  `.Flex` shapes including Always-Free Ampere ARM); additional clouds register via
  `cloudprov.Registry` without changing core lifecycle logic. Provider credentials are sealed
  platform-wide with `secrets.Box.SealSystemSecret` (`purpose = "cloud-provider"`); list/write APIs
  return `last4` only. See [CLOUD-COMPUTE-SETUP.md](CLOUD-COMPUTE-SETUP.md) for provider config and
  Golden Image scripts (`scripts/golden-image/`).
- **Unified machine lifecycle & leases (`internal/panel/machines`):** All workloads (Berth builders,
  stateless workers, GitHub runners, sandboxes) share one Intent-First state machine
  (`intent → creating → booting → ready → draining → deleting → deleted`), durable `machine_leases`,
  per-pool/per-provider instance and hourly-creation rate limits, a persistent Kill Switch
  (`cloud_compute.kill_switch`), alert callbacks wired into `notify.Notifier.CloudAlert` (consecutive
  provision failures, orphan VM cleanup, emergency kill switch), and a periodic `Reconciler` that
  sweeps expired leases, stuck boots, past-`max_lifetime` VMs (draining busy Berth nodes first),
  idle VMs (protecting elastic workers serving `AllLiveInstances`), untracked cloud orphans (matched
  by `berth-panel` labels), and tops up enabled pools to `min_instances` when unpaused.
  Idle reclamation respects `billing_unit`: per-second clouds (GCP, AWS, OCI) reclaim after
  `idle_ttl_seconds`; per-hour clouds (Vultr, Hetzner) align teardown to 5 minutes before the next
  billable hour boundary.
- **Zero-secret cloud-init (`BootstrapBroker`):** Cloud-init `user_data` carries only the panel HTTPS
  URL and a 3-minute single-use `bootstrap_token` (SHA-256 hashed in DB). On boot the VM redeems
  `POST /api/v1/internal/bootstrap/exchange` once to obtain either a pre-bound `BERTH_JOIN_TOKEN`
  (`berth_node` mode) or a per-VM `runner_token` + initial GitHub JIT config (`standalone_runner`
  mode, which never installs `berth-agent` or joins the production Headscale mesh).
- **Scheduler & node guards (`internal/panel/scheduler`, `internal/panel/deploy`):**
  - `nodes` gains admin/enrollment-owned `runner`, `dedicated_ci`, `ephemeral`, `machine_id`, and
    `cost_tier` (default `0` for free/static nodes; elastic pools default to `10`). Agents cannot
    overwrite these columns.
  - Stateful deployments (volumes, databases, DuckDB) pass `scheduler.WithNoEphemeral` so they never
    land on `ephemeral` cloud nodes. The scheduler takes a node listed in `only` for one the work is
    bound to, so whoever passes a choice of nodes (database members, offline moves, restores)
    leaves cordoned and ephemeral ones out. Before automatic reclamation, `machines` checks live
    services and calls `OrgStore.DataNodeIDs` for each organization once per sweep. Volume pins
    and database member records protect even stopped services. If the check fails, the VM stays.
    A failed lookup of a provider instance also defers orphan cleanup until the next sweep.
  - `dedicated_ci` requires `worker=false` and `ingress=false` (enforced on `PATCH /nodes/{node}`,
    `Enroll`, and `Scheduler.Schedulable`) so CI workloads with native Docker never share a host
    with production services.
  - `BuildNode` sorts `CostTier` ascending before builds under way and free memory, and `deploy.Orchestrator` hooks
    `machines.BuilderScaler` to auto-provision an elastic builder or stateless worker when no
    online node exists. A deployment waiting for a new elastic worker gives up its concurrency
    slot (`parkSlot`) and retries placement until the scheduler accepts the node (the agent connects
    before the node has joined the mesh), for at most three minutes. For builds on `ephemeral` nodes with a Panel Registry the panel names an
    org/service/environment-scoped BuildKit remote registry cache (`Build.cache_ref`). It has no
    effect yet: the agent takes `Build.push` out of the request and pushes through dockerd, which
    trusts the registry's CA, and without a push target BuildKit does not use the cache.
- **Cost-first GitHub Actions runners (`internal/panel/ghrunner`):**
  - `internal/panel/github/webhook.go` dispatches `workflow_job` events to `ghrunner.Manager`.
    Public repositories and fork pull requests are rejected by default (Hard Rule 7). If GitHub
    cannot say whether a run comes from a fork, the job stays queued and unplaced, saying so, and
    the reconciler and dispatcher ask again (at most once per job per reconcile pass) before
    placing or rejecting it; meanwhile it counts as untrusted.
  - **Tier 1a (`static_free`, `sandbox`):** standard jobs run on free static `runner` nodes via
    `RunEphemeralRunner(mode="sandbox")`, strictly requiring gVisor (`runsc`) + `BERTH-SBX-FWD/IN`
    isolation, UID `1000:1000`, `CapDrop: ALL`, `Privileged: false`, no `docker.sock`, no host binds
    (Hard Rule 6), and JIT config passed via env only (never argv).
  - **Tier 1b (`static_free`, `dedicated_ci`):** jobs requesting Docker/Compose run on free
    `dedicated_ci` static hosts (`worker=false, ingress=false`, agent started with
    `--allow-dedicated-ci-runner` and optional `--dedicated-ci-runtime`, fail-closed).
  - **Tier 2 (`hourly_reuse` / `elastic_vm`):** overflow or VM-mode jobs run on isolated
    `standalone_runner` cloud VMs with full native Docker/Compose/Testcontainers. Pools on hourly
    clouds (Vultr, Hetzner) may enable `reuse_policy: "same_org_hourly"` to wipe `_work`/containers/volumes
    and reuse a warm VM strictly for the **same organization's private non-fork repos** until 5
    minutes before the next billable hour. A VM provisioned for any other job (fork, PR or public
    repo) is single-use from birth: its instance is `ephemeral_vm` with no bound org, whatever the
    pool says, so it is destroyed rather than offered to a later job however that job ends.
  - **A runner is its lease, and a job follows it:** GitHub does not give a job the runner made
    for it, only any online runner of the repository with matching labels. Each runner is named
    `berth-<lease id>`, and its container and VM report go by the lease too, since a job can be
    placed on the same machine twice. When `in_progress` or `completed` names another runner than
    the job's own, the two jobs exchange placements (node or VM, lease, container), so finishing,
    cancelling and VM callbacks always act on the machine the job is really on. A rejected job
    that takes a runner gets it stopped, and the job it was made for is queued again. A job
    without a record (its `queued` webhook was missed) is judged by the same rules when it starts:
    it is stopped, or it keeps the runner and the other job gets a new one. An allowed untrusted
    job (fork, PR or public repo) and one without a record make the VM they took single-use and
    the runner's cache token read-only (tokens carry the lease; the proxy keeps demoted leases in
    `index.json`). A runner that ended well while GitHub still has its job waiting ran another
    job: its own goes back to the queue, at once the first time and in the next reconcile pass the
    second. A third such runner fails the job, or an image that exits at once would be started for
    ever. The reconciler replays missed webhooks from the job's state at GitHub, `runner_name`
    included.
  - **One placement per job:** the webhook, the dispatcher and the reconciler make one attempt
    per job at a time, from the job as it is now. A runner made for a job that ended or got one
    meanwhile is given up, and finished job rows are never updated again. A stop also ends a
    container runner that still waits for a slot on the node or for its image.
  - **Actions Cache Proxy (`internal/panel/ghrunner/cacheproxy.go`):** HMAC-signed cache endpoint
    (`/api/v1/internal/runner/cache/*`) partitioned by `(org_id, repo_id)` with read-only
    enforcement for PR/public runner tokens, atomic `index.json` persistence across restarts,
    7-day TTL, and 10 GiB LRU disk-cap reclamation. An org keeps at most 1000 committed entries,
    dropping its own least recently used. The cap covers committed and uncommitted
    bytes (plus one 64 KiB buffer per active upload): uploads are charged the larger of the
    declared and claimed size before writing, and get it back if they fail. Uncommitted uploads
    may hold at most half of the cap and one org a quarter (never less than one maximum-size
    artifact or the whole cap), with 507 beyond that and 429 past 32 open reservations per org.
  - **CLI & MCP (`cli/catalog/specs_cloud_compute.go`):** `berth cloud` and `berth runner`
    commands mirror every platform/org route with `bearerScopes` parity (`cloud provider-create`
    and `provider-update` are marked `secretInputs` so credentials stay CLI-only).


## Demo mode (`internal/panel/demo`)

Opt-in single-VM public demo mode gated strictly at process startup (`--demo-mode` /
`BERTH_DEMO_MODE=true`, `--demo-ttl` / `BERTH_DEMO_TTL`, default `4h`, range `1h–24h`) so
production panels can never turn on automatic deletion from the UI:

- **Workspace & identity isolation:** Once `/setup` creates First Org (whose `owner`s are
  `platform_admin`), `demo.Manager.Ensure` creates a separate Demo Org (default slug `demows`,
  owned by First Org's owners) with tightened default quotas and a dedicated shared demo account
  (`demo@berth.demo`, empty `password_hash`, `eng` role with `all_projects` scope — never `owner`
  and never a member of First Org). Binding and runtime TTL override are persisted in
  `system_settings["demo_mode"]`.
- **One-click IP-rate-limited sign-in:** `POST /api/v1/auth/demo-login` skips argon2id password
  verification completely, rate-limits strictly per client IP (`30/min`), and issues a short
  `auth.DemoSessionTTL` (`6h`) session. Public registration (`/auth/register`) and invitation
  acceptance (`/auth/invitations/accept`) are force-disabled while demo mode is enabled.
- **Showcase protection (`projects.demo_protected`, migration `0118`):** Platform admins may pin
  projects inside the Demo Org via `PATCH /orgs/{org}/projects/{project}` (`demo_protected: true`,
  written only through `OrgStore.SetProjectDemoProtected`). Non-platform-admins are automatically
  downgraded to `core.RoleViewer` on protected projects (`loadOrgAccess`, `requireNonViewer`,
  `effectiveProjectRoleForUser`, and `/me`), preventing edits, deletes, deployments, terminal access,
  database queries, and variable reveals on showcase apps while allowing read-only inspection.
- **Shared account & resource guardrails:** The `blockDemoAccount` middleware normalizes paths
  with `path.Clean` and rejects unsafe mutations by the shared demo user on `/account/*`,
  `POST /orgs`, `/oauth/*`, `org-variables`, `status-pages`, `uptime`, `alert-silences`,
  `runner-jobs`, `github/connect`, custom sandbox templates, and sandbox snapshots; password resets
  for the shared demo user are also refused. Non-platform-admin services are capped at `1024 MB`
  RAM, `1000m` CPU, `1` replica, no autoscale, no custom service or object-storage domains
  (generated hostnames only), no public TCP/UDP ports, and no external database ports (enforced
  across service CRUD, compose import, template install, storage domains, and portable org import);
  portable org export refuses `include_values` on read-only/protected projects, and portable import
  refuses mutating `demo_protected` projects. Sandbox create, fork, and timeout extension are
  limited to `1h` / `512 MB` / `1000m` / `256 MB` tmpfs disk / `256` PIDs / `ephemeral` / `kill` /
  `runsc` (blocking template-default bypasses, snapshot restore/revert, pause, and standard runtime;
  a larger request is refused with `demo_limit`, never reduced). A platform admin may exempt one
  organization from these sandbox limits (`orgs.demo_sandbox_exempt`, migration `0130`), never the
  Demo Org,
  and org-level sandbox write/exec/terminal routes enforce per-project edit permissions on
  `demo_protected` projects including live WebSocket revocation. Pulling any public Docker image
  remains allowed. The demo account may delete unprotected temporary projects in Demo Org.
- **Two-tier TTL sweeper:** `demo.Manager.Run` sweeps every 5 minutes (skipping First Org and
  `demo_protected=true` projects unconditionally): expired services (`age >= TTL`) are torn down
  follower-first via `Orchestrator.DeleteService`; unprotected projects that are empty past `TTL`
  or older than `TTL + 1h` (hard cap) are deleted via `Orchestrator.DeleteProject` (reclaiming
  networks, KV/Valkey, D2, and storage); expired `sessions` rows are pruned (`DeleteExpiredSessions`);
  unprotected Demo Org sandboxes older than `TTL` (and all unprotected sandboxes on manual
  `CleanNow`) are killed and deleted (`SandboxesDeleted`); and
  `nodecleanup.Manager.RunNow` is triggered on cooldown to reclaim Docker images and BuildKit cache
  on the single VM. `Ensure` leaves `ttl_seconds = 0` until explicitly overridden via
  `PUT /platform/demo` so restarting with a new `--demo-ttl` flag takes effect automatically.

## Sentry SDK ingestion, Source Maps, migration importers, Scale-to-Zero & Edge PoW Attack Mode

- **Sentry SDK ingestion, breadcrumbs & Source Map v3 symbolication (`internal/panel/otel/sentry.go`, `internal/panel/otelstore/sourcemaps.go`, `sourcemap_vlq.go`):**
  SQLite/PG migration `0121` adds `otel_sentry_keys(project_num PK, org_id, project_id, service_id, environment_id, public_key, ...)` so official Sentry SDKs can target `https://<public_key>@<host>/api/v1/sentry/<project_num>`. Incoming `/envelope/` and `/store/` payloads (capped at `512 KiB`, rate-limited per IP and per `project_num`, authenticated in constant time) share the existing `otelstore` fingerprinting, alerting, and per-org `errors.db` storage, extracting up to 15 sanitized breadcrumbs (`berth.breadcrumbs`, URL query/fragment stripped) and `sentry.{browser,os,runtime,user}` context. Source Maps are stored gzip-compressed in per-org `traces.db` (`error_sourcemaps`), accept JSON, `multipart/form-data`, and `sentry-cli` compatible release-file uploads (`/sentry-compat/releases/{release}/files`), and are resolved at ingest via a zero-dependency ECMA-426 Base64-VLQ decoder for both Sentry and OTLP trace exceptions. Parsed maps are shared by the whole process, keyed by stored content and bounded to 24 MiB of decoded memory (a map over half of that is parsed per request but not kept); concurrent requests decode a map once, and at most 2 decodes run at a time.
- **Competitor-to-portable migration importers (`internal/panel/portable/migrate`):**
  `POST /api/v1/orgs/{org}/import` accepts `source_format` (`berth`, `auto`, `coolify`, `dokploy`, `caprover`, `vercel`, `railway`, `render`, `fly`, `heroku`, `compose`) and optional `project_name`, decoding JSON, YAML, TOML (`fly.toml`), and Heroku `Procfile` into validated `BerthExport` documents before running the standard transactional dry-run/apply importer. Plaintext env values are always stripped (`value: null`) with non-leaking warnings, sleep/auto-stop directives map to `scale_to_zero`, unmanaged database images trigger Berth Managed Database suggestions, shell commands split to argv without `sh -c`, and unsafe Docker primitives (host bind mounts, engine sockets, `privileged`, `network_mode: host`) are dropped with warnings.
- **Stateless service Scale-to-Zero (`internal/panel/scaletozero`, `internal/panel/deploy/scale_to_zero.go`):**
  Migration `0121` adds `services.{scale_to_zero, sleeping_at, last_active_at}`. Eligible stateless public HTTP services are tracked by traffic heartbeat deltas (`scaletozero.Manager`), scaled to zero production containers after `idle_minutes` (reusing `pauseExclusive` serialization; skipped by `autoscale.Controller`, failover, offline moves, startup restarts, and unhealthy `runtime_status` aggregation, with `sweepSleeping` cleaning up stale containers on node reconnect), routed via `routing.Input.SleepingServices` (`EdgeHost.auto_wake = true`) to the panel wake handler, and woken on first request using `TriggerWake` from the last live image with zero rebuild. Browser callers see an auto-refreshing wake page, while API/webhook callers hold synchronously up to `wake_timeout_seconds` (capped at 64 waiters/service and 256 globally, opt-out via `X-Berth-No-Wait: 1`) and transparently reverse-proxy to the newly healthy backend (`X-Berth-Woke: 1`) only when no Edge security controls (access protection, WAF, Attack Mode, request scripts, or edge redirects) apply — otherwise returning `503` + `Retry-After: 2` so traffic re-enters through Edge once awake.
- **Edge WASM Proof-of-Work Attack Mode (`internal/agent/edge/pow.go`, `pow_module.go`):**
  Configured per environment inside `WAFSettings` (`production.attack_mode` / `previews.attack_mode`, supporting both manual toggle and per-host 10-second sliding-window `auto_trigger_rps` burst activation for 10 minutes) without requiring Coraza WAF or CRS recompilation. `Gate` rotates daily 32-byte HMAC keys (`ApplyEdge.pow_key`, `prev_pow_key`, and pre-seeded `next_pow_key` for seamless UTC midnight rollover across multi-ingress nodes), `waf.Manager.EdgeInput` attaches `EdgeHost.AttackMode`, and Berth Edge enforces PoW before WAF/origin proxying using a ~1.7 KiB hand-assembled zero-dependency WebAssembly 1.0 SHA-256 solver (`/_berth/pow.wasm`, verified at `POST /_berth/pow/verify`) issuing IP+UA+host+difficulty-bound `__Host-berth_pow` cookies. Agents report `Hello.edge_pow = true` and `EdgeStatus.pow` heartbeat counters aggregated into platform-admin `pow_stats` alongside per-project `pow_warning` for older ingress nodes.
