# 服务分析（Evumi）

状态：设计稿（2026-11-04），尚未实现。

把一个服务的网站分析交给某个 Evumi 实例：可以是部署在同一组织中的**站内**实例，也可以是任意地址的**站外**实例。
两者都通过 OAuth 授权，然后在服务页的「分析」标签中，用 `@evumi/analytics-react` 展示当前网站的数据。

| 文档 | 内容 |
|---|---|
| [PLAN.md](PLAN.md) | P0–P5 总计划、依赖、验收，以及与需求「验证和交付」的逐条对照 |
| [BERTH-INTEGRATION.md](BERTH-INTEGRATION.md) | Berth 侧的数据模型、接口、OAuth 客户端、受管注册服务端、发现与采集注入 |
| [UPGRADE.md](UPGRADE.md) | 已有 Evumi 部署的升级与回填 |
| [MULTINODE-MIGRATION.md](MULTINODE-MIGRATION.md) | 手动部署的 Evumi 迁移到多节点模式：发布顺序、原生迁移、写入屏障、回退 |

契约（以 Evumi 仓库为准，路径 `docs/analytics-sdk/`）：

| 契约 | 文件 |
|---|---|
| 总览、术语、设计决策 | `README.md` |
| Report API v1 | `report-api-v1.md` |
| 集成 OAuth 与团队级授权 | `integration-oauth.md` |
| Host Contract v1（SDK ↔ Berth 后台） | `host-contract.md` |
| 受管实例注册（Evumi → Berth） | `host-enrollment.md` |
| SDK 包、组件、样式与 CSP | `sdk.md` |
| Evumi 侧实施计划 | `plan.md` |

## 一张图

```
Berth Web（服务 → 分析）                Berth panel                            Evumi（站内或站外）
<EvumiAnalytics> ── cookie+CSRF ──→  /orgs/{org}/services/{svc}/analytics ──Bearer──→ /api/sdk/v1/...
   │ 未连接时：实例选择 / 填地址          │ connect → 授权事务（state、PKCE）
   └─ 整页跳转 ─────────────────────────┼────────────────────────────────→ /oauth2/authorize
                                         │ ←── /api/v1/analytics/oauth/callback ── 同意（团队、站点）
                                         │ 加密保存令牌，自动绑定站点
受管 Evumi 启动 ── BERTH_CONFIG_TOKEN ──→ /api/v1/integrations/evumi/enroll（建立客户端信任，不授予数据权限）
```
