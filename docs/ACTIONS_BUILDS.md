# Build images with GitHub Actions

GitHub Actions can build images for Git services connected through the Berth GitHub App. Berth still controls deployment: it pulls a digest-pinned image, verifies its revision, checks health and switches traffic. Existing services keep using the node build executor unless an owner selects `github_actions`. Actions failures never silently fall back to node builds.

## Configure trust and the caller workflow

The panel needs a public HTTPS URL reachable from GitHub-hosted runners and the GitHub App needs `actions:write`. Existing installations must approve that permission. Publishing to GHCR uses the workflow's `GITHUB_TOKEN`, not a panel-held push credential.

Set `--actions-workflow-refs` to a comma-separated list of exact trusted reusable workflow OIDC references. An empty value disables remote builds. For a tag, the format is `OWNER/REPO/.github/workflows/build.yml@refs/tags/EXISTING_TAG`; the caller's `uses` value uses `@EXISTING_TAG`. A reviewed commit SHA can also be used, with the exact matching OIDC reference. These are reference formats, not claims that a release tag already exists. Publish and review the reusable workflow at the chosen reference before enabling it.

The effective public panel URL comes from its bound public domain or the `--panel-url` fallback. Startup requires HTTPS for remote builds. The audience is `berth:<public URL host>`; the workflow receives it in the dispatch configuration. The current executable uses GitHub.com's OIDC issuer and JWKS endpoint. Custom GHES OIDC wiring is not exposed by these flags.

An org owner can request:

- `GET /api/v1/orgs/{org}/services/{service}/build/workflow` for the caller's `{path,content}`. Commit that file to the repository's default branch through the repository's normal review process.
- `GET /api/v1/orgs/{org}/services/{service}/build/integration` for repository/workflow integration information, whether remote builds are enabled, whether a reusable reference is trusted, and production build-secret **names**. This does not expose secret values or prove that a build has succeeded.

The caller must use `run-name: berth ${{ inputs.berth_build_id }}` and accept exactly two string dispatch inputs: `berth_build_id` and `config`. The generated caller maps these inputs to the trusted reusable workflow and grants `contents:read`, `packages:write` and `id-token:write`. It does not automatically map secrets.

`config` is JSON with `sha`, `context`, `dockerfile`, `builder`, `railpack_version`, `image`, `runs_on`, `berth_url`, `audience`, `cache`, `platform`, `preview` and integer `timeout_minutes`. `runs_on` is a JSON string, array or group object, not another encoded JSON string. The manager sends `builder:auto` and Railpack `v0.43.0`. It resolves and records the source SHA before dispatch. The workflow itself is always dispatched from the repository's default branch; source code is checked out at the recorded SHA.

## Service settings

The service's `build` object selects `executor:github_actions` and its `actions` configuration:

| Field | Meaning |
|---|---|
| `trigger` | `dispatch`; `external` is deferred and rejected |
| `workflow` | Caller path, default `.github/workflows/berth-build.yml` |
| `runs_on` | Object with `labels` and optional `group`; default labels `ubuntu-latest` |
| `image_repository` | Untagged image repository; default `ghcr.io/<owner>/<repo>/<service slug>` |
| `registry_credential_id` | Optional org credential used only for pulling |
| `timeout_minutes` | Default 60, range 5–360; panel build deadline |
| `allow_fork_on_self_hosted` | Explicit opt-in; default false |

The bundled workflow requires a Linux runner with Docker and targets GHCR. The general registry credential API can represent other registries, but that does not make the bundled workflow publish to them. The manager also passes the validated timeout to the reusable build job; queue time still counts toward the panel deadline.

`production_deploy:manual` suppresses automatic production deployments on push. Members can still start a deployment manually. Preview creation and updates retain their own policy; manual production mode does not disable previews. Fork previews still require approval, and a new fork head invalidates the prior approval.

Forks default to known GitHub-hosted runner selections. Custom labels and groups are treated conservatively as potentially self-hosted. Explicit self-hosted opt-in means untrusted PR code can execute on that machine; use dedicated isolated builders. Fork authorization is enforced before dispatch, and the trusted reusable workflow receives the selected build runner in the fixed dispatch inputs. The publish job always uses a fresh GitHub-hosted runner. OIDC `runner_environment` and the recorded runner field attest that publish job, not the machine that built the image; callbacks require `github-hosted`.

Every preview sets `preview:true` and `cache:none`. No runtime variables or panel build-secret values are dispatched. The reusable workflow gates its optional explicitly mapped production `NPM_TOKEN` on `preview:false`; additional secret support requires deliberate workflow changes. Production builds can read/write the workflow's GHA cache scoped by image repository. Cache behavior has not been verified against live Actions; previews request no cache reads or writes.

The current orchestrator passes `linux/amd64`: agent Hello messages advertise architecture, but `core.Node` does not persist it for deployment selection. The manager/workflow can validate `linux/arm64`, but automatic selection for ARM nodes is not implemented.

## Credentials and deployment

Public GHCR images need no pull credential. For private GHCR, create an org registry credential with server `ghcr.io`, a machine username and a classic PAT with `read:packages` and access to the package. The implementation does not rely on installation tokens for private GHCR pulls: GitHub documents the container registry with a classic personal access token (or the Actions `GITHUB_TOKEN`), and a GitHub App installation token is refused. Authorizing the Berth GitHub App therefore does not let Berth pull a private image; add the token under Settings → Registry credentials (the credentials dialog links to GitHub's token page with `read:packages` ticked), then choose it on the service. For an organization that enforces SAML SSO, authorize the token for the organization.

The new-service wizard warns early: for a Docker image on any registry that asks for a login while the org has no credential for that host, it shows a short warning under the image field (`POST /api/v1/orgs/{org}/registry/check`, see the API reference). An owner can pick a saved credential for the image's host in the wizard. If a pull is refused anyway, the deployment's error names the registry, says whether a credential was used and links to the credentials page. An owner can create, list, fetch metadata, update and delete credentials through `/api/v1/orgs/{org}/registry-credentials`. Passwords are sealed with org/credential-bound authenticated data and are never returned. Referenced credentials cannot be deleted until services stop referencing them.

Pull credentials go only to the node agent over the authenticated agent channel. Runner callbacks cannot choose a registry credential. Deployment uses `image_repository@sha256:<digest>`, never a mutable tag.

Update agents alongside the panel before using this executor. Pull requests carry `expected_revision`; an updated agent checks the pulled image's `org.opencontainers.image.revision` label and returns `verified_revision`. The panel requires that proof before deployment continues. An older agent that supplies no proof fails closed.

The deployment POST accepts `mode:rebuild` (default), `mode:redeploy` or `mode:image`, which deploys a digest that another workflow pushed to `image_repository` ([API](API.md#deploy-an-image-by-digest)). Redeploy reuses the live image and rejects an explicit ref; it does not rebuild. Rollback also reuses a historical image. Deleted registry artifacts or unavailable credentials cause explicit pull failure.

## Authentication, recovery and limits

`POST /api/v1/builds/callback` requires a GitHub OIDC bearer token; session cookies do not authenticate it. The body limit is 64 KiB, with bounded IP and build rate limits. The callback confirms a preregistered build's repository/owner, dispatch ref, caller workflow, trusted reusable workflow, run and attempt, image repository and source SHA. Success requires a lower-case SHA-256 digest. A token's `jti` and the accepted artifact commit in one transaction.

Cancelled, failed, timed-out or superseded builds cannot be revived. Closed or approval-pending environments, moved preview heads and newer deployments also refuse results. The same artifact and attempt can be acknowledged again after acceptance without another deployment. A higher attempt is accepted only while waiting; stale attempts cannot overwrite newer ones.

Dispatch intent is stored before calling GitHub. A restart or ambiguous dispatch response searches for an exact matching run and never blindly redispatches. Known 403/404/422 dispatch rejections fail explicitly. Other dispatch errors, including a possibly safe 429 rejection, currently retain the intent and reconcile until the deadline rather than retry dispatch. This favors avoiding duplicate runs and can require a new deployment after a failed/expired intent. The periodic reconciler also checks remote failures, cancellation and deadlines. An artifact accepted before the deadline is not discarded merely because deployment handoff takes longer.

The store currently provides status-only CAS. Use one manager per panel; manager updates reread state in a transaction and serialize build operations locally. Multiple independent panel writers require a stronger revision/attempt CAS contract.

## Verification and rollout status

Local Go tests cover the manager, callback binding, replay rollback, cancellation, recovery and races. The changed panel/core package tests passed. Web verification passed 37 files / 357 tests, typechecking and the production build. The full Go suite did not pass on the macOS verification host: existing host-network assumptions failed in agent `TestExternalPortGuardHostListener`, dbexternal `TestWildcardBindBlocksLoopbackListen`, and configsrv `TestKVProxy`, `TestKVHTTP`, `TestServerIsolation`, and `TestServerLongPollAndOffline`. These failures mean the full suite cannot be reported green. This implementation has not been verified with a live GitHub Actions run or a live deployment. No production upgrade or test-application repository change was performed as part of the implementation. A separate authorized staging run must validate runner dispatch, publishing, OIDC callback, revision proof and deployment.

SQLite migration `0035_service_duckdb.sql` remains unchanged. Actions builds use `0036_remote_builds.sql` and `0037_github_outbox.sql`, following DuckDB without reusing its migration number.
