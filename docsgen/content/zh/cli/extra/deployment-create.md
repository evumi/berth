## 部署过程 {#flow}

带 `--wait` 运行时，从敲下命令到上线会经过这几步：

```diagram:sequence
title: berth deploy --wait 的过程
actors: 你的终端 | Berth 面板 | 你的服务器
你的终端 -> Berth 面板: berth deploy --wait
Berth 面板 --> 你的终端: 已排队，返回部署 ID
Berth 面板 -> 你的服务器: 构建并启动新版本
Berth 面板 --> 你的终端: 实时显示构建日志
你的服务器 --> Berth 面板: 健康检查通过
Berth 面板 -> 你的服务器: 把访问切到新版本
Berth 面板 --> 你的终端: 已上线，命令成功结束
note: 不带 --wait 时，命令在第 2 步之后就结束，部署在后台继续
```

## 示例 {#examples}

部署指定提交并跟到结束：

```bash
berth deploy --service svc_example --env env_example --ref 0123abc --wait
```

不重新构建，复用线上镜像：

```bash
berth deploy --service svc_example --env env_example --mode redeploy
```

运行 CI 已经构建并推送的镜像：

```bash
berth deploy --service svc_example --env env_example --image ghcr.io/acme/web@sha256:<64 位十六进制> --wait
```

镜像必须来自服务已配置的那个镜像仓库，并且用 digest 指定，不能用标签。加上 `--ref` 指明构建它的提交后，镜像的 `org.opencontainers.image.revision` 标签必须与之一致，否则面板拒绝部署。需要面板 v0.5.21 或更新。

所有者越过发布策略：

```bash
berth deploy --service svc_example --env env_example --ref 0123abc --override-reason "修复线上故障"
```

排队之后再单独跟随：

```bash
berth deployment watch --deployment dep_example --plain
```

## 行为 {#behavior}

- 不带 `--wait` 时，命令把部署排入队列，打印部署的 JSON 后返回。
- 带 `--wait` 时，最后打印最终的部署 JSON；没有上线则退出码非零。
- 日志流中断会自动重连，从断开的位置继续。
- Ctrl-C 只停止跟随，不取消部署。
- 被发布策略拦下的部署保持 `queued`，并带有 `awaiting_since`。

## 最终状态 {#status}

- `live`：已上线，`--wait` 的退出码为 0。
- `failed`：失败，退出码非零。
- `rolled_back`：已回滚，退出码非零。
- `superseded`：被更新的部署取代，退出码非零。
- `cancelled`：已取消，退出码非零。

## 通过 MCP {#mcp}

`berth_deploy` 接受上面的参数，另外多四个：

| 名称 | 说明 |
|---|---|
| `rollback_of` | 改为回滚到这次部署。此时除 `org` 外不接受其他参数。 |
| `wait` | 默认 `true`，跟到部署结束。 |
| `timeout_seconds` | 跟随的最长时间。 |
| `log_lines` | 返回的构建日志行数，默认 80。 |

## 错误 {#errors}

| 错误 | 含义 |
|---|---|
| `409 service_paused` | 服务已暂停。先运行 `berth service resume`。 |
| `409 release_frozen` | 处于发布策略的冻结窗口内。所有者可以用 `--override-reason` 越过。 |

## 相关命令 {#related}

- [berth deployment watch](/docs/commands/deployment-watch)：跟随一次已有的部署
- [berth deployment rollback](/docs/commands/deployment-rollback)：回滚，同样支持 `--wait`
- [berth deployment approve](/docs/commands/deployment-approve)：批准被发布策略拦下的部署
