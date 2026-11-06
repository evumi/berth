# 已有 Evumi 部署的升级

适用于在 P4 之前已经在 Berth 上部署的 Evumi（通常由 `evumi` 模板安装）。升级后，这些实例会自动成为
站内实例。原有的账号、团队、站点、数据、MCP 授权和 API Key 都保持不变。

## Berth 升级时的自动回填

Berth 面板升级到支持服务分析的版本时，迁移会识别已有的 Evumi 部署，并给其 app 服务加上
`Integration=evumi` 标记：

1. 找出 DuckDB 配置为 `handoff: evumi-v1`（现在是 `writer: handoff-v1`）的服务（`evumi` 模板的 analytics 服务都有这个配置，
   见 `internal/panel/duckdb`），以确定所在的项目。
2. 在同一项目中，找出镜像仓库为 `ghcr.io/evumi/evumi`（含 object-storage 变体），并且自身不是
   DuckDB 服务的那个服务。
3. 恰好找到一个时，打上标记。找到零个或多个时不打标记，在项目页向 owner 提示
   「检测到可能的 Evumi 实例，是否启用站内连接」，由 owner 在服务设置中手动标记。

回填只写入标记，不改变任何变量、部署或数据。它也不会建立连接：连接要等 Evumi 主动注册，
并且团队 owner 在同意页批准之后才会生效。

回填只覆盖已有 `handoff: evumi-v1` 的项目。手动以普通镜像部署的 Evumi（`source.type=image`，
`duckdb` 和 `integration` 都为空）不会被回填，需要按下一节手动配置。

## 手动部署的 Evumi：手动配置

Berth 没有 Evumi 专用的识别或接管流程，DuckDB 按通用的写入协议配置（docs/API.md「DuckDB writer protocols」）：

1. 在 app 的服务设置中打上 Evumi 集成标记。
2. 给 analytics 设置服务变量 `DUCKDB_DATA_DIR`，值等于数据卷的挂载路径（Evumi 0.2.24 起读取它，
   旧版本读取 `ANALYTICS_DATA_DIR`，两者保持一致）。
3. 在 analytics 的 DuckDB 卡片中添加 DuckDB：挂载路径填数据卷的挂载路径，存储与当前一致；
   正在使用文件交接时写入协议选 `handoff-v1`（镜像必须带 `dev.berth.duckdb.writer` 标签）。

服务已经部署过时，Berth 只在不会换库的情况下接受第 3 步：挂载路径上已有卷，`DUCKDB_DATA_DIR` 已设置，
并且 Berth 将注入的每个变量都与服务当前的值一致；否则返回 422 并列出键名（不显示值）。**不要在这些检查通过前
改用默认路径 `/data/duckdb`**，那会新建卷，下次部署打开一个空库。迁移到多节点见 MULTINODE-MIGRATION.md。

## 操作步骤

1. **升级 Berth。** 回填自动执行。在服务设置 → 分析中可以看到「Evumi 集成：已启用，等待实例注册」。
2. **升级 Evumi。** 模板按摘要（`ghcr.io/evumi/evumi@sha256:…`）锁定镜像。在 app 和 analytics 两个服务的设置中，
   把镜像换成第一个支持注册的版本的摘要（发布说明和更新后的模板会给出），然后按平时的方式重新部署。
   声明了 DuckDB 写入协议的服务，新镜像必须带 `dev.berth.duckdb.writer` 标签并列出该协议，否则部署失败。
   `EVUMI_HANDOFF_COMPATIBILITY` 等交接相关变量按该版本的发布说明处理。注册不需要新增或修改任何机密变量。
3. **等待注册。** app 就绪后，Evumi 会自动向 Berth 注册（通常在一分钟内）。服务设置中的状态会变为
   「已注册」，显示实例地址和注册时间。
4. **关联团队。** 在任意服务的「分析」标签中选择这个站内实例，由 Evumi 团队的 owner 或 admin 登录，
   选择团队和站点并同意。这是唯一需要人工完成的一步，它保证 Berth 只能读到 owner 明确授权的团队和站点。

## 常见情况

| 现象 | 原因与处理 |
|---|---|
| 状态一直是「等待实例注册」 | Evumi 版本过低，或者 app 访问不到面板的公开地址。查看 Evumi 实例管理页中显示的注册错误 |
| `instance_unverified` | `APP_URL` 不是该服务在生产环境中已生效的域名，或者域名证书尚未签发。修正 `APP_URL` 或域名后，会在下次重试时恢复 |
| `instance_conflict` | 同一项目中有两个服务被标记为 Evumi 集成，只保留一个 |
| 连接变为「需要重新连接」 | 实例的控制库被换成了空库（`instance_id` 变了），或者授权在 Evumi 一侧被撤销。重新连接即可 |
| 预览环境中的 Evumi 没有出现 | 这是预期行为：预览环境不会注册，也不继承生产环境的客户端或授权 |

## 回退

- 把 Evumi 回退到不支持注册的版本：实例不再续期注册，已有连接仍可继续使用，直到令牌失效。
  Berth 在超过 `refresh_after` 的 4 倍时间没有收到注册后，把提供方标记为 `unreachable`，但不删除。
- 在服务设置中取消 Evumi 集成标记：不再注入 `BERTH_ENROLL_URL`，下一次注册会得到 `not_integration`。
  已有的连接和绑定不受影响；要断开它们，在组织的「分析服务」页面中移除提供方。
