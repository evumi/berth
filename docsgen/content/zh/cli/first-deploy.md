---
nav: 第一次部署
summary: 排入一次部署，并用 --wait 跟到结束
---
# 第一次部署

本页假设你已经[安装](/docs/cli/install)了 CLI 并[登录](/docs/cli/login)。

## 找到 ID {#ids}

命令使用 ID，不使用显示名。先列出你能访问的内容，`--table` 输出表格而不是 JSON：

```bash
berth projects --table
berth services --project prj_example --table
```

先设好默认值，之后就可以省掉这些参数：

```bash
export BERTH_ORG=org_example
export BERTH_SERVICE=svc_example
export BERTH_ENV=env_example
```

## 部署并跟随 {#deploy}

```bash
berth deploy --service svc_example --env env_example --ref 0123abc --wait
```

不带 `--wait` 时，`deploy` 把构建排入队列并打印部署的 JSON。带 `--wait` 时，它把构建日志写到 stderr，直到部署到达最终状态，然后打印最终的部署 JSON；没有上线则退出码非零。日志流中断会自动重连，从断开的位置继续。Ctrl-C 只停止跟随，不取消部署。

`--ref` 指定提交 SHA（7 到 40 位小写十六进制）；分支名和标签要先解析成 SHA。`--mode redeploy` 复用线上镜像，不能和 `--ref` 一起用。

全部参数见 [berth deployment create](/docs/commands/deployment-create)。

## 之后再跟随 {#watch}

```bash
berth deployment watch --deployment dep_example --plain
berth logs --service svc_example --env env_example --follow --plain
```

`watch` 和 `logs` 为每个服务器推送事件打印一个 JSON 对象，加 `--plain` 则输出文本。

## 回滚 {#rollback}

```bash
berth deployment rollback --deployment dep_example --wait
```

## 从 agent 部署 {#agent}

通过 MCP 连接的 agent 可以用 `berth_deploy` 工具部署。见[连接 MCP](/docs/mcp/connect)。
