# Config SDK

读项目 Config 的三个客户端。接口描述见 [`openapi/config.yaml`](openapi/config.yaml)，背景见 [`PLATFORM-SERVICES.md` §4](PLATFORM-SERVICES.md#4-config)。SDK 是可选的，任何语言直接调 HTTP 都行。

| 语言 | 位置 | 包 |
|---|---|---|
| JS/TS（Node ≥ 18、Bun、Deno、edge） | [`sdk/js`](../sdk/js) | `@evumi/berth-config` |
| Go（只用标准库） | [`sdk/go`](../sdk/go) | `github.com/evumi/berth/sdk/go/config` |
| Python ≥ 3.9（只用标准库） | [`sdk/python`](../sdk/python) | `berth-config` |

**不要放机密。** Config 对组织成员可读。机密用变量。

## 共同行为

- 读 `BERTH_CONFIG_URL`（不带 `/v1`；带了也会去掉）和 `BERTH_CONFIG_TOKEN`。
- 第一次读取时拉一次 `GET /v1/config`，之后从内存读。并发的第一次读取共用一个请求；失败了下次读取重试。
- 每个客户端只有一个后台长轮询：`GET /v1/config?wait=55`，带 `If-None-Match`。200 时更新缓存并通知订阅者，304 时继续。
- 两次轮询之间至少隔 1 秒，防止服务器不支持 `wait` 时空转。
- 出错按指数退避重试：1 秒起，翻倍，最长 30 秒，抖动 50%–100%。429 按 `Retry-After` 等（最长 5 分钟）。
- 本地开发用 `fallback`（JSON 文件或对象）：环境变量缺失时直接用；启动时服务器连不上（网络错误、超时、5xx、429）也用，并继续轮询，恢复后替换。401/400 不回退，直接报错。
- 返回给调用方的是副本。
- 不打日志。后台错误交给 `onError` / `OnError` / `on_error` 回调。错误里不含令牌。
- Node 里长轮询的连接和定时器都 `unref`；Go 是 goroutine；Python 是 daemon 线程。都不会挡住进程退出。

## 接口

| | JS | Go | Python |
|---|---|---|---|
| 建客户端 | `createClient(opts)`、默认导出 `config` | `New(Options)` | `Client(...)`、模块级 `get`/`get_all`/`subscribe` |
| 读一个键 | `get<T>(key)` → `undefined` 表示没有 | `Get(ctx, key, &v)` → `ErrNotFound` | `get(key, default=None)` |
| 读全部 | `getAll(keys?)` | `All(ctx)` → `Document` | `get_all(keys=None)` |
| 是否存在 | `has(key)` | `All` 后查 map | `has(key)` |
| 版本 / 摘要 | `version()`、`digest()` | `Version()`、`Digest()` | `version()`、`digest()` |
| 订阅 | `subscribe(cb)` → 取消函数 | `Watch(ctx, fn)`，ctx 结束即取消 | `subscribe(cb)` → 取消函数 |
| 关闭 | `close()` | `Close()` | `close()` / `with` |

错误码：`unauthorized`、`not_found`、`bad_request`、`unavailable`、`rate_limited`、`timeout`、`network`、`invalid_response`、`missing_env`、`fallback`、`closed`。

## 测试

```sh
cd sdk/js && pnpm install && pnpm test && pnpm build
cd sdk/go && GOTOOLCHAIN=auto go test -race ./...
cd sdk/python && python3 -m unittest -v
```

`sdk/go` 是独立 module，主仓库的 `go test ./...` 不包含它。
