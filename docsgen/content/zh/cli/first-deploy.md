---
nav: 第一次部署
summary: 排入一次部署，并用 --wait 跟到结束
---
# 第一次部署

先[安装](/docs/cli/install) CLI 并[登录](/docs/cli/login)。之后只要三步：找到服务的 ID，关联目录，部署。

关联以后，平时最常用的就是这几条：

| 命令 | 作用 |
|---|---|
| [`berth link`](#link) | 记住这个目录对应哪个服务，以后不用再写 ID |
| [`berth deploy --wait`](#deploy) | 部署，等到上线 |
| [`berth status`](#status) | 看服务现在是否正常 |
| [`berth logs --follow --plain`](#watch) | 实时看日志 |

想按 Tab 自动补全这些命令，见[命令补全](/docs/cli/install#completion)。

## 第一步：找到 ID {#ids}

命令里用的是 ID，不是显示名称。先列出你的项目，再列出项目里的服务：

```bash
berth projects --table
berth services --project prj_example --table
```

## 第二步：关联目录 {#link}

在你的代码目录里运行一次：

```bash
berth link --org org_example --service svc_example --env env_example
```

以后在这个目录里，就不用每次都写这些 ID 了。

它们保存在 `.berth/project.json` 里，只有 ID，没有密钥，可以提交到仓库，让同事也用同一套。

```bash
berth link            # 查看现在关联的是哪个服务
berth link --unlink   # 取消关联
```

临时要操作别的服务，在命令里写上 `--service` 就行，它比关联优先。`service delete` 这类会修改或删除东西的命令，不会使用关联，必须写明目标，以免误删。

在脚本里可以改用环境变量 `BERTH_ORG`、`BERTH_SERVICE` 和 `BERTH_ENV`。

## 第三步：部署 {#deploy}

```bash
berth deploy --wait
```

终端会显示构建日志，直到新版本上线。没有上线时，命令以失败结束，所以也能放进脚本。按 Ctrl-C 只是不再看日志，部署会继续。

不加 `--wait`，命令排好队就结束，部署在后台进行。

其他常见情况：

| 你想做的事 | 加上 |
|---|---|
| 部署某一个提交 | `--ref 0123abc`（提交的 SHA，不能写分支名） |
| 不改代码，重新部署一次 | `--mode redeploy` |
| 部署已经打包好的镜像 | [`--image`](#image) |

整个过程的图和全部参数见 [berth deploy](/docs/commands/deployment-create#flow)。

### 部署已经打包好的镜像 {#image}

如果 CI 已经构建并推送了镜像，Berth 可以直接运行它，不用再构建一遍：

```bash
berth deploy --image ghcr.io/acme/web@sha256:<64 位十六进制> --wait
```

- 镜像要来自这个服务已经设置好的镜像仓库。
- 要写 `@sha256:` 开头的那一串，不能写 `:latest` 这样的标签。标签会变，这一串不会，这样上线的一定是你指定的那个。
- 需要面板 v0.5.21 或更新的版本。

## 看日志 {#watch}

```bash
berth logs --follow --plain
```

这是程序运行时的日志。想接着看某次部署的构建日志：

```bash
berth deployment watch --deployment dep_example --plain
```

去掉 `--plain` 会输出 JSON，适合给程序读取。

## 看服务是否正常 {#status}

```bash
berth status
```

一次显示正在运行的实例、最近的部署和域名。脚本里可以加 `--json`。

## 回滚 {#rollback}

```bash
berth deployment rollback --deployment dep_example --wait
```

## 从 CI 部署 {#ci}

想在测试通过后自动部署，运行 [`berth ci setup`](/docs/cli/ci)，或使用 [GitHub Action](/docs/cli/action)。

## 从 agent 部署 {#agent}

通过 MCP 连接的 agent 可以用 `berth_deploy` 工具部署。见[连接 MCP](/docs/mcp/connect)。
