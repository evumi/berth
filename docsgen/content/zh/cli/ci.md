---
nav: 从 CI 部署
summary: 一条命令接入 GitHub、GitLab 和 Gitea 流水线
---
# 从 CI 部署

让 Git 平台跑测试，Berth 负责部署。在仓库的本地克隆里运行：

```bash
berth ci setup
```

命令根据 `origin` 识别平台，找到从这个仓库构建的服务，并填好面板地址和所有 ID。它先显示计划，你确认后才会：

1. 写入一份流水线：先跑测试，再部署到生产；
2. 在 GitHub 上，允许这个仓库的这个分支免密钥部署；
3. 如果服务目前由 push 自动部署，把生产部署改为手动，避免一次 push 部署两次。这一步需要组织所有者权限。

它不会提交或推送。检查文件后由你推送；在此之前，push 不会部署到生产。`--dry-run` 只打印计划和文件，不做任何修改。

只有多个服务使用这个仓库，或者一个都没有时，才需要从列表里选。直接上传的静态站点和镜像服务不记录仓库，所以总是要选一次，或者用 `--org` 和 `--service` 指定。

在 GitHub 上，流水线使用 `evumi/berth-deploy` Action。想自己编写 workflow 或调整它的行为，见 [GitHub Action](/docs/cli/action)。

## 平台 {#platforms}

| 平台 | 文件 | 登录方式 |
|---|---|---|
| GitHub | `.github/workflows/berth-deploy.yml` | [部署信任](/docs/commands/service-deploy-trust-create)，不保存令牌 |
| GitLab | `.gitlab-ci.yml`；已有流水线时为 `.gitlab/berth-deploy.yml`，由你 include | `BERTH_TOKEN` |
| Gitea | `.gitea/workflows/berth-deploy.yml` | `BERTH_TOKEN` |
| Forgejo、Codeberg | `.forgejo/workflows/berth-deploy.yml` | `BERTH_TOKEN` |

部署信任只适用于 github.com 上的仓库。GitHub Enterprise Server 请加 `--use-token`，并保存 `BERTH_TOKEN`。

需要 `BERTH_TOKEN` 时，命令会打印创建项目级[机器令牌](/docs/commands/org-machine-token-create)的命令，以及保存它的设置页地址。在 GitLab 上请把变量设为 masked 和 protected。

GitLab 和 Gitea 的 job 会下载固定版本的 Berth CLI。运行 `ci setup` 时会用发布签名验证校验和，并写进文件。要换新版本，带 `--force` 重新运行一次。

## 部署内容 {#kinds}

| 服务 | 流水线 |
|---|---|
| Git 仓库、Git Worker | 测试后由 Berth 构建测试过的提交 |
| 没有仓库的静态站点 | 测试并构建，再上传输出目录（`--static-dir`） |
| 镜像 | 测试、构建并推送镜像，再按 digest 部署 |

面板只接受服务已配置的那个镜像仓库。使用 GitHub、GitLab 自带镜像仓库以外的仓库时，还要保存 `REGISTRY_USERNAME` 和 `REGISTRY_PASSWORD`。

## 测试 {#tests}

测试命令来自 `package.json`、`go.mod` 或 `Makefile` 的 `test:` 目标，可用 `--test-command` 替换。什么都没找到时，流水线里会有一个必定失败的步骤，等你填好，以免部署没有测试过的提交。已有的 GitLab 流水线保留自己的测试，Berth 在最后的 `.post` 阶段部署。有 job 失败就不部署，但设了 `allow_failure` 的 job 除外；也不会等待可选的手动 job。

## Pull request {#pull-requests}

这些流水线只在生产分支上运行。需要预览环境时，请在 Berth 里连接仓库；运行 fork 的代码之前会先请求审批。
