# @evumi/berth

Berth 项目 Queues（队列）和 Alarms（定时器）的客户端，用法照 Cloudflare Queues 和 Durable Object alarms。也负责处理平台推给应用的请求（队列批次、定时器、Cron HTTP 目标），并校验签名。零运行时依赖，支持 Node ≥ 18、Bun、Deno 和 edge 运行时。

项目开了 `queues` 或 `alarms` 能力后，Berth 会给容器注入 `BERTH_CONFIG_URL`、`BERTH_CONFIG_TOKEN` 和 `BERTH_SIGNING_SECRET`。环境是请求来源的那个环境：预览环境只会用到自己的队列和定时器。

此 SDK 用于服务端（包括 API 路由和 edge Worker）。平台 Token、签名密钥、Cron 密钥和 KV 连接凭据都不能下发到浏览器。前端通过应用后端操作，后端负责鉴权并只返回业务结果。不要把这些变量复制到 `NEXT_PUBLIC_*`、`VITE_*`、打包器环境变量映射或客户端 props，也不要把处理器收到的 `env` 快照返回给客户端。

## 发消息（producer）

```ts
import { queue } from '@evumi/berth';

const EMAILS = queue('emails'); // 放在模块顶层即可：环境变量到发请求时才读

await EMAILS.send({ to: 'a@example.com', template: 'welcome' });
await EMAILS.send({ to: 'b@example.com' }, { delaySeconds: 600, dedupId: 'welcome:42' }); // 24 小时内同一 dedupId 只存一次
await EMAILS.send('plain text', { contentType: 'text' });
await EMAILS.send(new Uint8Array(png)); // 自动用 bytes

const { ids } = await EMAILS.sendBatch([{ body: { n: 1 } }, { body: { n: 2 }, delaySeconds: 30 }], { delaySeconds: 5 });
```

`contentType` 是 `json`（默认，任意 JSON 值）、`text`（字符串）或 `bytes`（`Uint8Array` / `ArrayBuffer`）。`send` 返回 `{ id, deduplicated }`。

自己建客户端：

```ts
import { createClient } from '@evumi/berth';

const berth = createClient({ url: process.env.BERTH_CONFIG_URL, token: process.env.BERTH_CONFIG_TOKEN, timeoutMs: 10_000 });
const EMAILS = berth.queue('emails');
const trialEnd = berth.alarm('trial-end:42');
```

## 接收推送（consumer）

队列的消费者（push 模式）、定时器的目标服务和 Cron HTTP 目标都指向同一个处理器即可，靠 `Berth-Source` 区分。`createHandler` 会先用原始请求体校验 `Berth-Signature`（默认读 `BERTH_SIGNING_SECRET`，失败回 401），再调用对应函数：

```ts
import { createHandler } from '@evumi/berth';

export const handler = createHandler({
  async queue(batch, env) {
    for (const m of batch.messages) {
      try {
        await sendEmail(m.body);   // m.id, m.timestamp (Date), m.attempts, m.contentType
        m.ack();
      } catch {
        m.retry({ delaySeconds: 60 }); // 不传则按队列退避
      }
    }
    // 没 ack 也没 retry 的消息在函数正常返回后算确认；也可以 batch.ackAll() / batch.retryAll({ delaySeconds })
  },
  async alarm(info) {
    // info.key, info.scheduledTime (ms), info.data, info.retryCount, info.isRetry
    await endTrial(info.data);
  },
  async scheduled(controller) {
    // controller.cron, controller.name, controller.scheduledTime (ms)
    await cleanup();
  },
});
```

函数抛异常时回 500，平台会重试：队列是整批重试，定时器最多重试 6 次。某个来源没有对应函数时回 404。`env` 是 `process.env` 的快照；第三个参数 `ctx.waitUntil(promise)` 会让响应等这些 promise 结束。

Next.js（App Router）、Hono、Bun、Deno：处理器就是 `(request: Request) => Promise<Response>`：

```ts
// app/api/berth/route.ts
import { handler } from '@/lib/berth';
export const POST = handler;
```

Node `http` / Express：用 `toNodeHandler`。它直接读原始请求流，不依赖 body parser。前面如果已经用了 `express.raw()`，它会用 `req.body`（Buffer 或字符串）。不要把它挂在 `express.json()` 后面：

```ts
import express from 'express';
import { toNodeHandler } from '@evumi/berth';
import { handler } from './berth.js';

const app = express();
app.post('/berth', toNodeHandler(handler)); // 放在 app.use(express.json()) 之前
```

只想自己校验签名时用 `verifySignature(secret, header, rawBody, { toleranceSeconds = 300 })`。它是同步的，返回布尔值，不抛异常。`checkSignature(...)` 返回失败原因：`'missing' | 'malformed' | 'expired' | 'mismatch'`，通过时返回 `null`。

## 拉取（pull 队列）

和 Cloudflare 的 HTTP pull 一样：

```ts
import { queue } from '@evumi/berth';

const JOBS = queue('jobs');
for (;;) {
  const { messages } = await JOBS.pull({ batchSize: 10, visibilityTimeoutMs: 60_000 });
  if (messages.length === 0) {
    await new Promise((r) => setTimeout(r, 1000));
    continue;
  }
  const acks: string[] = [];
  const retries: { leaseId: string; delaySeconds?: number }[] = [];
  for (const m of messages) {
    try {
      await handle(m.body); // m.id, m.leaseId, m.attempts, m.timestamp (ms), m.contentType
      acks.push(m.leaseId);
    } catch {
      retries.push({ leaseId: m.leaseId, delaySeconds: 30 });
    }
  }
  await JOBS.ack({ acks, retries }); // → { acked, retried, dead }
}
```

`visibilityTimeoutMs` 内没 ack 的消息会换一个新 `leaseId` 再发一次。过期的 lease 会被忽略。

## 定时器（Alarms）

每个 key 一个，作用范围是整个环境，和 Durable Object 的 `storage.setAlarm` 一样：再设一次就是改时间，删掉就是取消。

```ts
import { alarm } from '@evumi/berth';

const trialEnd = alarm(`trial-end:${userId}`);
await trialEnd.setAlarm(Date.now() + 14 * 86_400_000, { data: { userId } }); // ms 或 Date；最多 365 天后
const when = await trialEnd.getAlarm();   // ms，没有则为 null
const pending = await trialEnd.get();     // { key, scheduledTime, data } 或 null
await trialEnd.deleteAlarm();             // 没有也不报错
```

## 错误

请求失败抛 `BerthError`，带 `status`、`code`、`message`（429 时还有 `retryAfterMs`）。`code` 取服务器返回的值：`unauthorized`、`capability_disabled`、`not_found`、`bad_request`、`conflict`、`too_large`、`rate_limited`、`quota_exceeded`、`unavailable`、`queue_full`。客户端自己的 `code`：`timeout`、`network`、`invalid_response`、`missing_env`。错误信息里不含令牌。

## 开发

```sh
pnpm install
pnpm typecheck
pnpm test   # 先构建，再跑 vitest（含 sdk/testdata 的共享签名向量）
```
