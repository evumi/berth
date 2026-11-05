# 已有 Evumi 部署的升级

适用于在 P4 之前已经在 Berth 上部署的 Evumi（通常由 `evumi` 模板安装）。升级后，这些实例会自动成为
站内实例。原有的账号、团队、站点、数据、MCP 授权和 API Key 都保持不变。

## Berth 升级时的自动回填

Berth 面板升级到支持服务分析的版本时，迁移会识别已有的 Evumi 部署，并给其 app 服务加上
`Integration=evumi` 标记：

1. 找出 DuckDB 配置为 `handoff: evumi-v1` 的服务（`evumi` 模板的 analytics 服务都有这个配置，
   见 `internal/panel/duckdb`），以确定所在的项目。
2. 在同一项目中，找出镜像仓库为 `ghcr.io/evumi/evumi`（含 object-storage 变体），并且自身不是
   DuckDB 服务的那个服务。
3. 恰好找到一个时，打上标记。找到零个或多个时不打标记，在项目页向 owner 提示
   「检测到可能的 Evumi 实例，是否启用站内连接」，由 owner 在服务设置中手动标记。

回填只写入标记，不改变任何变量、部署或数据。它也不会建立连接：连接要等 Evumi 主动注册，
并且团队 owner 在同意页批准之后才会生效。

回填只覆盖已有 `handoff: evumi-v1` 的项目。手动以普通镜像部署的 Evumi（`source.type=image`，
`duckdb` 和 `integration` 都为空）不会被回填，需要按下一节接管。

## 手动部署的 Evumi：识别与接管

这类部署在服务设置里只会看到「添加 DuckDB」。**不要用它**：它会按默认路径 `/data/duckdb` 新建卷，
并用平台值覆盖 `ANALYTICS_DATA_DIR`、`DUCKDB_STORAGE` 等变量，下次部署会打开一个空库。Berth 现在对
已部署的 Evumi 镜像拒绝这个操作，改为在 Evumi 服务的设置中显示「Evumi 安装」卡片：

| 状态 | 含义 |
|---|---|
| 已识别 | app 已标记、analytics 已有 DuckDB 配置，多节点升级可以直接使用 |
| 待接管 | 已核对完毕，owner 可以接管 |
| 升级被阻塞 | 存在歧义或不安全的情况，逐条列出原因、所在服务和变量名（不显示值），解决前不做任何修改 |

识别时核对：

1. **镜像与入口。** 项目中恰好一个 `ghcr.io/evumi/evumi` 服务运行 analytics 入口，另有恰好一个 Evumi 服务作为 app，且没有其他服务被标记为 Evumi。
2. **项目关系。** app 的 `ANALYTICS_URL` 指向这个 analytics 服务。
3. **运行状态。** analytics 在生产环境有当前镜像的在线部署，没有正在进行的部署。
4. **数据位置。** analytics 的生产 `ANALYTICS_DATA_DIR` 必须是规范的绝对路径，并且**正好等于**某个卷的挂载路径（例如 `/data/analytics` 对应 `analytics-data`）。没有设置时数据在容器内，设在卷的子目录下时会读到卷根目录，这两种情况都会阻塞。
5. **写入协议。** 没有设置 `EVUMI_HANDOFF`/`EVUMI_OWNERSHIP` 时是单写入者；`EVUMI_HANDOFF=1` 是 evumi-v1 文件交接，需要：已审核的版本（0.2.10、0.2.12-object-storage、0.2.21 及其 -object-storage；以版本 tag 运行时会固定为该版本发布时推送的 digest，即同一个镜像），卷重叠且 1 个副本；`EVUMI_HANDOFF`、`EVUMI_HANDOFF_COMPATIBILITY`、`INTERNAL_API_SECRET` 是项目级生产变量，analytics 没有覆盖，app 也没有覆盖密钥和兼容标识（app 用这个密钥调用 analytics）；兼容标识只含字母、数字、`. _ -`，密钥至少 32 个字符，`EVUMI_HANDOFF_BOOTSTRAP` 若设置只能是 0 或 1；任何值的 `EVUMI_OWNERSHIP`（不只是 `redis`）、`EVUMI_MIGRATION_MODE`、`EVUMI_HANDOFF_HOST` 都会阻塞，因为这些情况只能通过升级流程处理。
6. **对象存储。** `DUCKDB_STORAGE=s3` 时需要 bucket、endpoint 和凭据；`DUCKDB_S3_PREFIX` 必须以 `/production` 结尾（Berth 记录的是去掉 `/production` 的基础前缀，之后会自动追加回去），不能设置 `DUCKDB_S3_USE_SSL=false`。
7. **一致性。** 用待写入的配置算出 Berth 将注入的变量，与当前值逐一比较；任何一项不同都会阻塞（`env_mismatch`）。

接管（owner，「核对并接管」）给 app 加上 `Integration=evumi`；给 analytics 写入与当前完全一致的 DuckDB 配置（同一个卷、同一路径、同一存储和写入协议）。单写入者同时改为 recreate、1 个副本，确保旧实例停止后新实例才打开数据库。evumi-v1 保持蓝绿 + 卷重叠，另外按协议要求：固定镜像 digest、健康检查改为 `/_evumi/ready`、停止宽限至少 60 秒；`EVUMI_HANDOFF_BOOTSTRAP` 未设置时新增项目变量 `EVUMI_HANDOFF_BOOTSTRAP=0`（Evumi 对未设置本来就按 0 处理，而 Berth 部署要求它存在）。**不会部署，不会修改卷，不会替换已有变量**，下次部署仍打开原来的数据。请求必须带上界面显示的服务和修改清单，提交时在服务更新锁下重新检测；状态变了就返回 409，因此可以安全地重复执行。接管后卡片变为「已识别」，多节点升级卡片可以使用。

## 操作步骤

1. **升级 Berth。** 回填自动执行。在服务设置 → 分析中可以看到「Evumi 集成：已启用，等待实例注册」。
2. **升级 Evumi。** 模板按摘要（`ghcr.io/evumi/evumi@sha256:…`）锁定镜像，`EVUMI_VERSION` 只是说明性变量，
   修改它不会换镜像。在 app 和 analytics 两个服务的设置中，把镜像换成第一个支持注册的版本的摘要
   （发布说明和更新后的模板会给出），同时更新 `EVUMI_VERSION` 以保持一致，然后按平时的方式重新部署。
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
