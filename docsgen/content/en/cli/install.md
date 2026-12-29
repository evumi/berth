---
nav: Install
summary: Install with Homebrew, download the program directly, or build it from source
---
# Install the CLI

Once installed, the `berth` command lets you deploy, read logs and manage services from a terminal. Your panel must be version 0.0.34 or newer.

Homebrew is the easiest for most people. On Windows, [download it directly](#binary).

## Homebrew {#homebrew}

On macOS and Linux (arm64 and amd64):

```bash
brew install evumi/berth/cli
berth version
```

To upgrade later:

```bash
brew upgrade evumi/berth/cli
```

## Direct download {#binary}

First find the file for your computer:

| Computer | File |
|---|---|
| Mac (M series) | `berth-darwin-arm64` |
| Mac (Intel) | `berth-darwin-amd64` |
| Linux (x86) | `berth-linux-amd64` |
| Linux (ARM) | `berth-linux-arm64` |
| Windows (x86) | `berth-windows-amd64.exe` |
| Windows (ARM) | `berth-windows-arm64.exe` |

1. Download that file and `SHA256SUMS` from `https://releases.evumi.dev/berth/<tag>/`.
2. Compute the file's SHA-256 and compare it with `SHA256SUMS`, to be sure it is complete and unchanged.
3. Rename it to `berth` (`berth.exe` on Windows) and move it to a directory on your `PATH`. On Mac and Linux also run `chmod +x berth`.

Later it can update itself:

```bash
berth self-update --check
berth self-update
berth self-update --version vX.Y.Z
```

Updates check the signature and checksum for you. If downloads are slow, set `BERTH_UPDATE_RELEASE_URL` to an HTTPS mirror you trust.

## Build from source {#source}

You need Go installed. From the `cli` directory of the repository:

```bash
go build -o berth ./cmd/berth
```

Or from the repository root, `make build-cli`.

## Check the install {#check}

```bash
berth version
berth help
```

`berth help` lists the groups of commands, and `berth help service` shows one group in detail. You can also read the [command reference](/docs/commands) on the web.

## Complete commands with Tab {#completion}

Run the line for your shell. For bash, add it to `~/.bashrc` to keep it:

```bash
source <(berth completion bash)                                   # bash
berth completion zsh > "${fpath[1]}/_berth"                       # zsh
berth completion fish > ~/.config/fish/completions/berth.fish     # fish
```

Next: [sign in to your panel](/docs/cli/login).
