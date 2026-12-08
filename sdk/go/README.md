# config（Go）

读取 Berth 项目 Config 的 Go 客户端，只用标准库。第一次读取拉整份配置，之后从内存读；后台一个 goroutine 长轮询保持最新。

> **不要放机密。** Config 对组织成员可读。

```go
import config "github.com/evumi/berth/sdk/go"

cfg, err := config.New(config.Options{FallbackFile: "config.local.json"}) // 默认读 BERTH_CONFIG_URL / BERTH_CONFIG_TOKEN
if err != nil { log.Fatal(err) }
defer cfg.Close()

var enabled bool
if err := cfg.Get(ctx, "newCheckout", &enabled); errors.Is(err, config.ErrNotFound) {
	enabled = false
}

cfg.Watch(ctx, func(doc config.Document) { log.Printf("config v%d", cfg.Version()) })
```

`Watch` 不阻塞；回调在轮询 goroutine 里调用，`ctx` 结束即取消。错误都是 `*config.Error`，可以用 `errors.Is(err, config.ErrUnauthorized)` 等判断。

测试：`GOTOOLCHAIN=auto go test -race ./...`。说明见 [docs/sdk-config.md](../../docs/sdk-config.md)。
