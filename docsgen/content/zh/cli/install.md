---
nav: 安装
summary: 用 Homebrew 安装，或者直接下载程序，也可以从源码构建
---
# 安装 CLI

装好后，你可以在终端里用 `berth` 命令部署、看日志、管理服务。面板版本需要 0.0.34 或更新。

大多数人用 Homebrew 就行。Windows 请[直接下载](#binary)。

## Homebrew {#homebrew}

适用于 macOS 和 Linux（arm64、amd64）：

```bash
brew install evumi/berth/cli
berth version
```

以后升级：

```bash
brew upgrade evumi/berth/cli
```

## 直接下载 {#binary}

先看你的电脑要哪个文件：

| 电脑 | 文件 |
|---|---|
| Mac（M 系列芯片） | `berth-darwin-arm64` |
| Mac（Intel） | `berth-darwin-amd64` |
| Linux（x86） | `berth-linux-amd64` |
| Linux（ARM） | `berth-linux-arm64` |
| Windows（x86） | `berth-windows-amd64.exe` |
| Windows（ARM） | `berth-windows-arm64.exe` |

1. 从 `https://releases.evumi.dev/berth/<tag>/` 下载对应的文件和 `SHA256SUMS`。
2. 算出文件的 SHA-256，和 `SHA256SUMS` 里的对一下，确认文件没有损坏或被改过。
3. 改名为 `berth`（Windows 是 `berth.exe`），放到 `PATH` 里的目录。Mac 和 Linux 还要运行 `chmod +x berth`。

以后可以自己更新：

```bash
berth self-update --check
berth self-update
berth self-update --version vX.Y.Z
```

更新时会自动检查签名和校验和。下载慢的话，可以用 `BERTH_UPDATE_RELEASE_URL` 指定一个你信任的 HTTPS 镜像。

## 从源码构建 {#source}

需要先安装 Go。在仓库的 `cli` 目录里：

```bash
go build -o berth ./cmd/berth
```

或者在仓库根目录运行 `make build-cli`。

## 检查安装 {#check}

```bash
berth version
berth help
```

`berth help` 列出有哪些类命令，`berth help service` 看某一类的详细用法。也可以在网页上看[命令参考](/docs/commands)。

## 按 Tab 自动补全 {#completion}

运行你用的 shell 对应的那一行。bash 需要写进 `~/.bashrc` 才会一直生效：

```bash
source <(berth completion bash)                                   # bash
berth completion zsh > "${fpath[1]}/_berth"                       # zsh
berth completion fish > ~/.config/fish/completions/berth.fish     # fish
```

下一步：[登录面板](/docs/cli/login)。
