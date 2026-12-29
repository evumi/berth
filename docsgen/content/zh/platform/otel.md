---
nav: OpenTelemetry（OTel）
summary: 看清一个请求慢在哪、错在哪：怎么打开、怎么让程序接入、怎么查慢请求和报错、怎么设告警，以及怎么发到 Grafana 等外部平台
---
# OpenTelemetry（OTel）

用户说“页面很慢”，日志里却看不出问题。OTel 会把一次请求走过的每一步画成时间图：先进了哪个服务，查了几次数据库，哪一步花了 3 秒。

打开之后，你能看到：

- 每个服务的请求数、错误率和响应时间
- 单个请求的完整过程，以及最慢的那一步
- 哪个服务在调用哪个服务
- 程序报的错，相同的错误自动归成一条

不需要另外部署 Grafana 或 Sentry，数据保存在你自己的面板里。

```diagram:sequence
title: 从一次访问到一张时间图
actors: 访客 | 你的程序 | 服务器上的 OTel 插件 | Berth 面板
访客 -> 你的程序: 打开页面
你的程序 -> 你的程序: 查数据库、调用其他服务
你的程序 --> 访客: 返回页面
你的程序 -> 服务器上的 OTel 插件: 发送每一步的耗时
服务器上的 OTel 插件 -> 服务器上的 OTel 插件: 去掉密钥，挑出慢的和出错的
服务器上的 OTel 插件 -> Berth 面板: 保存
note: 你在面板里打开，就能看到这次请求慢在哪一步
```

## 打开并接入 {#workflow}

### 1. 打开插件和项目开关

1. 平台管理员在**插件 → OpenTelemetry** 里打开插件。整个平台只需要做一次。
2. 在**项目设置 → 能力**里打开 OpenTelemetry。

项目顶部会出现 **OTEL** 标签页。

### 2. 让程序接入

安装对应语言的 OpenTelemetry SDK。**不用填地址和密钥**，Berth 会用环境变量自动传给程序。

:::tabs 选择语言
### Node.js

```bash
npm install @opentelemetry/sdk-node @opentelemetry/auto-instrumentations-node
```

```js
// telemetry.mjs
import { NodeSDK } from '@opentelemetry/sdk-node'
import { getNodeAutoInstrumentations } from '@opentelemetry/auto-instrumentations-node'

new NodeSDK({ instrumentations: [getNodeAutoInstrumentations()] }).start()
```

```bash
node --import ./telemetry.mjs server.mjs
```

### Python

```bash
pip install opentelemetry-distro opentelemetry-exporter-otlp
opentelemetry-bootstrap -a install
opentelemetry-instrument uvicorn app:app --host 0.0.0.0 --port 8000
```

### Go

```go
exp, err := otlptracehttp.New(ctx)
if err != nil {
	return err
}
tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp))
otel.SetTracerProvider(tp)
defer tp.Shutdown(ctx)
```
:::

### 3. 重新部署，然后访问几次

环境变量要重新部署后才会生效。打开网站点几下，几秒后在**项目 → OTEL → 服务总览**里，状态会变成“接收中”。

默认只采集 10% 的请求，所以刚接入时可能要多访问几次才看得到。想在测试时看到每一个请求，见[调整采集多少](#sampling)。

## 查一个慢请求 {#slow}

1. 打开 **OTEL → 跨服务 Trace**，选**慢请求**，或者填最小耗时。
2. 点开一条，会看到时间图。最长的那一条就是最慢的步骤。
3. 点**查看关联日志**，直接跳到这次请求的日志。要在程序的日志里带上 `trace_id` 才能对应起来。

用户报错时，请他把响应头里的 `X-Berth-Id` 发给你，就能找到那一次请求。需要先在服务设置的 OTEL 里打开**边缘根 Span 与 Request-ID 关联**。

想知道服务之间怎么互相调用，看**服务依赖图**。

## 查程序的报错 {#errors}

打开 **OTEL → 异常追踪**。相同的错误会归成一条，写明出现了多少次、第一次出现在哪个版本、出错的代码在哪一行。

处理完点**已解决**。同样的错误再出现，会自动重新打开。也可以指派给同事，或者忽略。

**已经在用 Sentry 的 SDK？** 不用改代码。在服务的 **OTEL → 异常追踪**里点**生成 DSN**，把程序里的 `SENTRY_DSN` 换成它。

**前端代码压缩过，看不懂报错位置？** 上传 Source Map，会自动还原成原来的代码行：

```bash
berth otel sourcemap-upload --service svc_example --release v1.4.0 \
  --file-path /assets/main.js --map-file dist/assets/main.js.map
```

## 出问题时通知我 {#alerts}

在**告警 → 规则**里打开，默认都是关闭的：

| 告警 | 默认什么时候触发 |
|---|---|
| 错误率过高 | 5 分钟内错误超过 5%，且至少有 20 个请求 |
| 响应变慢 | 5 分钟内 P95 超过 1 秒，且至少有 20 个请求 |
| 出现新的错误 | 出现没见过的错误，或已解决的错误又回来了 |
| 错误突然变多 | 5 分钟内出现 50 次 |
| 数据被丢弃 | 5 分钟内丢弃 10 条 |

P95 的意思是：95% 的请求都比这个时间快。

通知发到哪里，见[通知渠道](/docs/platform/notifications)。

## 调整采集多少 {#sampling}

在**服务 → 设置 → OTEL** 里修改：

| 设置 | 默认 | 说明 |
|---|---|---|
| 采集模式 | 跟随项目 | 可以单独为这个服务打开或关闭 |
| SDK 头部采样率 | 0.1 | 程序上报多少请求，`0.1` 是 10%。调试时改成 `1` |
| 正常请求瀑布留存比例 | 0.1 | 上报的正常请求里，保存多少条时间图 |
| 慢请求阈值 | 500 毫秒 | 上报的请求里，超过这个时间或出错的全部保存 |
| 包含预览环境 | 关 | 默认只采集生产环境 |

注意：没有被采样的请求不会上报，所以默认设置下，偶尔出现一次的错误可能看不到。访问量不大的服务，可以把采样率设成 `1`。

也可以写进代码仓库的 `berth.json`：

```json
{
  "otel": {
    "mode": "on",
    "service_name": "checkout",
    "traces_sampler_ratio": 0.5,
    "slow_threshold_ms": 300,
    "store_normal_ratio": 0.2,
    "signals": ["traces", "metrics", "logs"],
    "include_previews": false,
    "edge_tracing": false
  }
}
```

或者用命令行：

```bash
berth service update --service svc_example --otel-mode on --otel-slow-ms 300
```

## 数据存在哪、存多久 {#storage}

- 详细数据默认保存 **90 天**，每个组织最多 **100 MB**。先到哪个限制，就从最旧的开始清理。
- 每天的汇总数据（请求数、错误率、耗时）默认保存 **365 天**，最长 3 年。
- 每个组织的数据分开存放，互相看不到。

100 MB 对访问量大的服务不太够，平台管理员可以在插件设置里调大：

```bash
berth platform otel-set --enabled=true --retention-days 90 --max-storage-mb-per-org 2048
```

变量里的密钥在离开服务器之前就会换成 `***`。

## 发到 Grafana 等外部平台 {#export}

已经有别的监控平台，可以同时发一份过去。组织所有者在**项目 → OTEL → 外发目标**里添加：

- **云服务**：Grafana Cloud、Axiom、Datadog、Honeycomb、Better Stack、New Relic、SigNoz 都有预设，选好后填密钥就行。其他支持 OTLP 的平台可以自己填地址。
- **自己部署的**：可以用[模板](/docs/apps/templates)一键装 Grafana LGTM、Jaeger 或 VictoriaTraces，再选它作为目标，不用开放到公网。

```bash
berth otel-destinations list
berth otel-destinations test --destination otd_example
```

## 从浏览器收集 {#browser}

想知道用户的浏览器里慢在哪，在服务设置里打开**浏览器 RUM 边缘上送入口**，再让网页里的 OpenTelemetry SDK 把数据发到同域名的 `/_berth/otel/v1/traces`。不需要密钥，只接受来自你自己域名的请求。

## 用脚本调整 {#hooks-alerts}

打开 [JavaScript 扩展](/docs/platform/plugins#moe)后，组织所有者可以写三种脚本，在服务的 OTEL 设置里选用。脚本出错或超时，会自动改用默认行为。

| 类型 | 什么时候运行 | 能做什么 |
|---|---|---|
| `otel_sampling` | 每 60 秒 | 按访问量和错误率调整采样，比如刚发布时多采一些 |
| `otel_alert` | 告警触发或恢复时 | 改写标题、内容和级别，或者不发送 |
| `otel_error_group` | 出现新的错误时 | 自己决定哪些错误算同一个 |

## 看不到数据怎么办 {#troubleshooting}

| 现象 | 怎么办 |
|---|---|
| 状态是“尚无数据” | 确认已经重新部署、程序装了 SDK，然后多访问几次 |
| 状态是“插件离线” | 请平台管理员在**插件 → OpenTelemetry** 里看这台服务器的状态 |
| 状态是“已限流” | 发得太多了，调低采样率 |
| 有的请求找不到 | 默认只采集 10%，见[调整采集多少](#sampling) |
| 不确定程序拿到了什么 | 看服务设置里的**当前生效环境变量预览**，或运行 `berth otel env-preview --service svc_example` |
| 没有 OTEL 标签页 | 项目设置的能力里还没打开 |

## 常用命令 {#cli-mcp}

AI 工具也能用这些命令，所以可以直接问它“为什么 web 服务变慢了”。

```bash
berth otel overview --project prj_example
berth otel traces --service svc_example --status error --range 24h
berth otel trace --trace 0123456789abcdef0123456789abcdef
berth otel errors --service svc_example --status open
berth otel service-map --project prj_example --range 1h
```

全部命令见[命令参考](/docs/commands/otel-overview)。

## 参考：内部是怎么工作的 {#architecture}

想了解安全设计，或者排查插件本身的问题时再看。

```diagram:otel-architecture
容器 --(:7300/v1/otel 或 :7303 gRPC)--> berth-agent
                                        (鉴权/限流，零 OTLP 依赖)
                                           │
      --listen-fd 3 (otel.sock: 原始 OTLP + 校验后的 X-Berth-* 头)
                                           ▼
                                       berth-otel
                          (CLONE_NEWNET 断网 + chroot + UID 65534)
                          解析 protobuf/JSON/gzip · 锁定 berth.* · 脱敏
                          1 分钟 RED 直方图 · 智能留存 Trace · 批处理
                                  │                        │
        紧凑 RED 桶 + 留存 Trace 包│                        │--egress-fd 4
                                  │                        │(otel-egress.sock)
                                  ▼                        ▼
                     berth-agent 批量上送队列     berth-agent 出站中继 (h2c)
                    (OtelTelemetryBatch + Ack)  (内存 Header + PublicGuard)
                                  │                        │
                                  ▼                        ▼
                      berth-panel 按组织分库       外部或同组织 OTLP 后端
                 <DataDir>/otel/<org-slug>/*.db  (Axiom/Grafana/Jaeger/VT)
```

- **程序到服务器**：程序把数据发给本机的 `berth-agent`，端口是 7300（HTTP）或 7303（gRPC），不经过公网。每个容器有自己的令牌，不能冒充别的服务。
- **处理**：由单独的 `berth-otel` 程序完成。它没有网络，只能通过两个 Unix 套接字和 `berth-agent` 通信。收到恶意数据最多让它自己重启，不影响你的网站。
- **到面板**：每 5 秒压缩上传一次。连不上面板时先存在服务器上，恢复后补传。存满了会先丢正常的快请求，尽量留住错误。
- **到外部平台**：由 `berth-agent` 发出，密钥只在它的内存里，`berth-otel` 看不到。

## 参考：自动传给程序的变量 {#reporting}

| 变量 | 内容 |
|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | 本机的接收地址 |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | `http/protobuf`（默认）或 `grpc` |
| `OTEL_EXPORTER_OTLP_HEADERS` | 这个容器的令牌，日志里会隐藏 |
| `OTEL_SERVICE_NAME` | 服务名 |
| `OTEL_RESOURCE_ATTRIBUTES` | 组织、项目、环境和服务的 ID |
| `OTEL_TRACES_EXPORTER`、`OTEL_METRICS_EXPORTER`、`OTEL_LOGS_EXPORTER` | `otlp` 或 `none` |
| `OTEL_TRACES_SAMPLER`、`OTEL_TRACES_SAMPLER_ARG` | 采样方式和比例 |

每个容器每秒最多 50 次请求、2 MB 数据；每个组织在一台服务器上最多 200 次、8 MB。单次请求解压后最大 1 MB。超出会返回 `429` 或 `413`。
