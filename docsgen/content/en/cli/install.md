---
nav: Install
summary: Homebrew, a release binary, or a build from source
---
# Install the CLI

The Berth CLI is a single binary, `berth`. It talks to your panel's public `/api/v1` API and needs a panel version 0.0.34 or newer.

## Homebrew {#homebrew}

On macOS and Linux (arm64 and amd64):

```bash
brew install evumi/berth/cli
berth version
```

Upgrade with `brew upgrade evumi/berth/cli`. Homebrew verifies the pinned SHA-256 checksum of the signed release.

## Release binary {#binary}

Tagged releases include `berth-{linux,darwin,windows}-{amd64,arm64}` (Windows binaries end in `.exe`) and their checksums in `SHA256SUMS`.

1. Download the binary for your system and `SHA256SUMS` from `https://releases.evumi.dev/berth/<tag>/`.
2. Verify the checksum.
3. Rename the binary to `berth` (or `berth.exe`) and put it on your `PATH`.

An installation made this way updates itself:

```bash
berth self-update --check
berth self-update
berth self-update --version vX.Y.Z
```

`self-update` verifies the minisign signature and the SHA-256 checksum. `BERTH_UPDATE_RELEASE_URL` can select a trusted HTTPS mirror.

## Build from source {#source}

From the `cli` directory of the repository:

```bash
go build -o berth ./cmd/berth
```

Or from the repository root, `make build-cli`.

## Check the install {#check}

```bash
berth version
berth help
```

`berth help` lists the command groups and `berth help <group>` lists every command of a group with its route, flags and the OAuth scope it needs. The same commands are documented in the [command reference](/docs/commands).

## Shell completion {#completion}

Run the line for your shell. For bash, add it to `~/.bashrc` to keep it:

```bash
source <(berth completion bash)                                   # bash
berth completion zsh > "${fpath[1]}/_berth"                       # zsh
berth completion fish > ~/.config/fish/completions/berth.fish     # fish
```

Next: [sign in to your panel](/docs/cli/login).
