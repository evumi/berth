# berth（Go）

Berth 项目 Queues（队列）和 Alarms（定时器）的 Go 客户端，用法照 Cloudflare Queues 和 Durable Object alarms。也负责处理平台推给应用的请求（队列批次、定时器、Cron HTTP 目标），并校验签名。只用标准库，Go ≥ 1.22。

```sh
go get github.com/evumi/berth/sdk/go/berth
```

项目开了 `queues` 或 `alarms` 能力后，容器里有 `BERTH_CONFIG_URL`、`BERTH_CONFIG_TOKEN` 和 `BERTH_SIGNING_SECRET`。

## 发消息

`berth.Queue` / `berth.Alarm` 用默认客户端。默认客户端从环境变量建，第一次调用时才建；环境变量缺失时返回 `ErrMissingEnv`，下次调用再试。

```go
import "github.com/evumi/berth/sdk/go/berth"

emails := berth.Queue("emails")
res, err := emails.Send(ctx, map[string]any{"to": "a@example.com"}, nil) // res.ID, res.Deduplicated
emails.Send(ctx, job, &berth.SendOptions{DelaySeconds: 600, DedupID: "welcome:42"})
emails.Send(ctx, "plain text", &berth.SendOptions{ContentType: berth.ContentText})
emails.Send(ctx, pngBytes, nil) // []byte 自动用 bytes；json.RawMessage 按 JSON 原样发送

// 项目的 KV 是 regional（每个地域一个 Valkey）时，消息默认存进本实例所在地域的单元。
emails.Send(ctx, job, &berth.SendOptions{Region: "sgp"})  // 发到新加坡的单元；不在项目的单元里是 invalid_region
emails.Send(ctx, job, &berth.SendOptions{Spill: true})    // 本地域单元不可达时改发下一个地域（默认关：消息会离开本地域，可能重复投递）
// res.Region 是实际存进的单元，res.SpilledFrom 是 spill 前本该去的地域；dedup 只在同一个单元内

batch, err := emails.SendBatch(ctx, []berth.BatchMessage{{Body: j1}, {Body: j2, DelaySeconds: 30}}, nil) // batch.IDs
```

自己建客户端：`c, err := berth.New(berth.Options{Timeout: 10 * time.Second})`（URL 和 Token 默认读环境变量；`berth.FromEnv()` 也一样），然后用 `c.Queue("emails")` 和 `c.Alarm("key")`。

## 接收推送

队列的消费者、定时器的目标服务和 Cron HTTP 目标可以共用一个 `berth.Handler`。它先用原始请求体校验签名，失败回 401；`Secret` 为空时读 `BERTH_SIGNING_SECRET`。校验通过后，按 `Berth-Source` 调用对应函数：

```go
h := berth.Handler(berth.Handlers{
	Queue: func(ctx context.Context, batch *berth.MessageBatch) error {
		for _, m := range batch.Messages { // m.ID, m.Timestamp, m.Attempts, m.ContentType
			var job Job
			if err := m.Decode(&job); err != nil || send(job) != nil {
				m.Retry(berth.RetryOptions{DelaySeconds: 60}) // DelaySeconds 0 = 按队列退避
				continue
			}
			m.Ack()
		}
		return nil // 没 Ack 也没 Retry 的消息算确认；也可以 batch.AckAll() / batch.RetryAll(berth.RetryOptions{})
	},
	Alarm: func(ctx context.Context, a *berth.AlarmInfo) error {
		// a.Key, a.ScheduledTime, a.Data (json.RawMessage), a.RetryCount, a.IsRetry
		return endTrial(a.Key)
	},
	Scheduled: func(ctx context.Context, c *berth.ScheduledController) error {
		return cleanup(c.Cron, c.Name, c.ScheduledTime)
	},
})
http.Handle("POST /berth", h)
```

`m.Body` 的内容取决于 `ContentType`：`json` 时是 JSON 原文（可以用 `m.Decode(&v)` 解码），`text` 时是字符串的字节，`bytes` 时是解码后的字节。

函数返回错误或 panic 时回 500，平台会重试：队列整批重试，定时器最多重试 6 次。某个来源没有对应函数时回 404。

只想校验签名时用 `berth.VerifySignature(secret, header, rawBody) bool`。要知道失败原因或指定时间，用 `VerifySignatureAt(secret, header, body, now) error`，返回 `ErrSignatureMissing` / `ErrSignatureMalformed` / `ErrSignatureExpired` / `ErrSignatureMismatch` 之一。`SignatureMiddleware(secret, next)` 只做验签，并把请求体还原给 `next`。

## 拉取（pull 队列）

```go
jobs := berth.Queue("jobs")
for {
	msgs, err := jobs.Pull(ctx, berth.PullOptions{BatchSize: 10, VisibilityTimeoutMs: 60000})
	if err != nil || len(msgs) == 0 {
		time.Sleep(time.Second)
		continue
	}
	var req berth.AckRequest
	for _, m := range msgs { // m.ID, m.LeaseID, m.Body, m.Attempts, m.Timestamp
		if handle(m) != nil {
			req.Retries = append(req.Retries, berth.Retry{LeaseID: m.LeaseID, DelaySeconds: 30})
			continue
		}
		req.Acks = append(req.Acks, m.LeaseID)
	}
	jobs.Ack(ctx, req) // → AckResult{Acked, Retried, Dead}
}
```

## 定时器（Alarms）

每个 key 一个，作用范围是整个环境：再设一次就是改时间，删掉就是取消。

```go
a := berth.Alarm("trial-end:42")
a.Set(ctx, time.Now().Add(14*24*time.Hour), map[string]any{"userId": 42}) // data 可以为 nil
at, ok, err := a.Get(ctx)   // ok == false 表示没有
state, err := a.State(ctx)  // 带 Data；没有则为 nil
a.Delete(ctx)               // 没有也不报错
```

## 错误

请求错误都是 `*berth.Error`，带 `Code`、`Status`、`Message`、`RetryAfter`。用 `errors.Is(err, berth.ErrQueueFull)` 这类写法判断。错误信息里不含令牌。

测试：`GOTOOLCHAIN=auto go test -race ./...`（含 `sdk/testdata` 的共享签名向量）。
