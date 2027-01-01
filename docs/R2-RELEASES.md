# Public Berth releases

The dedicated `berth-releases` bucket in your Cloudflare account holds only
public installation artifacts. Its custom domain is `releases.evumi.dev` and the
Berth prefix is `berth`. Do not upload backups, source archives, logs or credentials.

```
berth/latest.json                    compatible stable manifest, Cache-Control: no-store
berth/next.json                      prerelease manifest, Cache-Control: no-store
berth/vX.Y.Z/release.json            immutable schema-1 manifest
berth/vX.Y.Z/SHA256SUMS
berth/vX.Y.Z/SHA256SUMS.minisig       when signed
berth/vX.Y.Z/install.sh
berth/vX.Y.Z/berth_vX.Y.Z_linux_{amd64,arm64}.tar.gz
berth/vX.Y.Z/berth-{panel,agent,builder}-linux-{amd64,arm64}
berth/vX.Y.Z/berth-{linux,darwin}-{amd64,arm64}
berth/vX.Y.Z/berth-windows-{amd64,arm64}.exe
```

The versioned files use `public, max-age=31536000, immutable`. Do not configure a
Cloudflare cache rule that overrides `no-store` on the channel manifests. No `r2.dev`
endpoint, Worker, public bucket listing, or client-side R2 key is required.

GitHub Actions variables:

- `R2_ACCOUNT_ID`: `<your-cloudflare-account-id>`
- `R2_BUCKET`: `berth-releases`
- `R2_PUBLIC_URL`: `https://releases.evumi.dev`

Secrets `R2_ACCESS_KEY_ID` and `R2_SECRET_ACCESS_KEY` must belong to an R2 Object Read
& Write token scoped only to this bucket. The existing `MINISIGN_SECRET_KEY` remains
in GitHub Actions; only its signature is public. R2 never receives the signing key.
The runner requires Python 3 and AWS CLI. The publisher passes credentials via
environment variables, never argv or logs.

The release workflow continues to publish GitHub Release assets and additionally
runs `scripts/ci/publish-r2.py`. It hashes the exact public files, uploads them,
checks every public download, and only then promotes the channel. Re-running uses
the already published GitHub bytes. If R2 fails, GitHub remains available and the
previous R2 channel stays active unless promotion itself succeeded before verification
failed. Inspect the live channel before retrying; versioned bytes cannot be changed.

Use **Mirror existing release to R2** (`mirror-releases.yml`) with an existing tag to
backfill or recover without building, tagging or deploying. Empty input selects the
latest stable GitHub Release. Backfills never downgrade latest/next. Run publication
through these workflows so the shared concurrency group serializes promotion.
Channel manifests list only the original panel/agent/archive/CLI/installer/checksum assets.
Optional component binaries remain uploaded, signed and listed in the full versioned
`release.json`; never add them to the channel allowlist, since old updaters reject unknown
names. Re-running the mirror for the current tag repairs the mutable channel without
changing any immutable versioned bytes.

The release and mirror workflows copy GitHub Release Markdown (`body`) and its HTTPS
page (`html_url`) into the mutable channel via `--release-metadata`. The JSON file must
match the published tag and timestamp and must not describe a draft. Notes are display
metadata, not download URLs. They can be edited or backfilled by rerunning the mirror;
immutable versioned manifests and signed binaries retain their original bytes. Panels
read notes from R2 without contacting GitHub. Older panels ignore these optional fields.

R2 keeps the newest 3 versions, pre-releases included, the newest 2 stable versions, and whatever
`latest.json` and `next.json` point to. After each release the workflow deletes older version directories with
`scripts/ci/prune-r2.py`; a version without a published GitHub Release is never deleted, and
GitHub Releases keep every version. A panel whose own version is gone from R2 can still
upgrade, but until then it cannot download agents or the WAF, JavaScript and OpenTelemetry
plugins for that version. Mirroring that tag brings it back until the next release.

Older releases may omit the entire six-platform CLI set; a partial CLI set or missing panel/agent/installer files is rejected.

Before releasing the first R2-enabled panel, mirror at least the current stable release
and verify anonymous manifest and binary access. Existing installed panels continue to
use their old GitHub updater until upgraded once to the new code. New panels use only R2, including when the configured source is empty. Changing
`BERTH_UPDATE_RELEASE_URL` selects another trusted HTTPS release root. No automatic
fallback occurs, and invalid signatures remain fatal.

The control-node installer defaults to R2. Download the versioned `install.sh` for a
published tag and run it with `--version vX.Y.Z`. `--from-dir` remains available for offline installation.
The old GitHub/token flags and credential APIs have been removed. Migration 0050 clears
stored upgrade credentials. Historical release files retain their original bytes and behavior.

## Homebrew

`brew install evumi/berth/cli` uses the public `evumi/homebrew-berth` tap. The formula
supports macOS/Linux amd64 and arm64 and downloads from the same immutable R2 paths.
`scripts/ci/update-homebrew.py` is the canonical formula generator; the tap carries a
copy as `scripts/update.py`. Keep them in sync when changing release format or trust keys.
The tap's scheduled workflow checks every 15 minutes (GitHub scheduling may delay runs),
verifies minisign and all four binaries, then commits new stable versions with its own
repository-scoped Actions token. No cross-repository PAT or R2 write key is needed.
After a release, run `gh workflow run update.yml --repo evumi/homebrew-berth` to refresh immediately.
Homebrew-owned binaries use `brew upgrade evumi/berth/cli`, not in-place self-update.

### Optional builder and plugin artifacts

`berth-builder-linux-amd64` and `berth-builder-linux-arm64` are the on-demand build helper
binaries spawned by `berth-agent` during image/static builds and cache pruning. They are
bundled inside the release tarballs (as `berth-builder` and `agent-binaries/berth-builder-linux-*`)
and also published as signed standalone assets in the versioned `release.json` manifest (omitted
from mutable channel manifests so older updaters remain compatible). Publishing permits older
releases without them but requires both architectures if either is present.

`berth-waf-linux-amd64` and `berth-waf-linux-arm64` are standalone signed release assets
under the same version directories as panel/agent. They are excluded from install tarballs
and fetched on demand. Publishing permits older releases without them but requires both
architectures if either is present. SHA256SUMS includes both; existing manifest signing
and public verification apply. See [WAF.md](WAF.md).


The optional JavaScript executor is published as `berth-moe-linux-amd64` and
`berth-moe-linux-arm64` beside the WAF artifacts, covered by SHA256SUMS/minisign.
Both architectures must be present together when included. Agents verify the panel-provided
signed checksum and require an exact release-version match. Neither normal panel nor agent
binary includes the MoeJS engine.

The optional Service OpenTelemetry collector/aggregator plugin is published as
`berth-otel-linux-amd64` and `berth-otel-linux-arm64` alongside `berth-waf` and `berth-moe`,
covered by SHA256SUMS/minisign and listed in the versioned `release.json` manifest (omitted from
mutable channel manifests so older updaters remain compatible). Both architectures must be
present together when included. See [OTEL.md](OTEL.md).
