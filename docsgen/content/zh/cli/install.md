---
nav: 安装
summary: Homebrew、发布目录的二进制，或从源码构建
---
# 安装 CLI

Berth CLI 是一个单文件程序 `berth`。它通过面板公开的 `/api/v1` 接口工作，要求面板版本为 0.0.34 或更新。

## Homebrew {#homebrew}

适用于 macOS 和 Linux（arm64、amd64）：

```bash
brew install evumi/berth/cli
berth version
```

用 `brew upgrade evumi/berth/cli` 升级。Homebrew 会校验已签名发布版本的固定 SHA-256。

## 发布目录的二进制 {#binary}

每个标签的发布包含 `berth-{linux,darwin,windows}-{amd64,arm64}`（Windows 的文件以 `.exe` 结尾），校验和在 `SHA256SUMS`。

1. 从 `https://releases.evumi.dev/berth/<tag>/` 下载适合你系统的二进制和 `SHA256SUMS`。
2. 校验校验和。
3. 把二进制改名为 `berth`（Windows 为 `berth.exe`），放进 `PATH`。

这样安装的程序可以自我更新：

```bash
berth self-update --check
berth self-update
berth self-update --version vX.Y.Z
```

`self-update` 会校验 minisign 签名和 SHA-256。`BERTH_UPDATE_RELEASE_URL` 可以指定受信任的 HTTPS 镜像。

## 从源码构建 {#source}

在仓库的 `cli` 目录里：

```bash
go build -o berth ./cmd/berth
```

或者在仓库根目录运行 `make build-cli`。

## 检查安装 {#check}

```bash
berth version
berth help
```

`berth help` 列出命令组，`berth help <group>` 列出该组的每条命令及其路由、参数和所需的 OAuth 权限范围。同样的命令在[命令参考](/docs/commands)中逐条说明。

## Shell 补全 {#completion}

运行对应 shell 的那一行。bash 需要写进 `~/.bashrc` 才会一直生效：

```bash
source <(berth completion bash)                                   # bash
berth completion zsh > "${fpath[1]}/_berth"                       # zsh
berth completion fish > ~/.config/fish/completions/berth.fish     # fish
```

下一步：[登录面板](/docs/cli/login)。
