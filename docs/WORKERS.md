# 轻函数 Worker

在新项目中选择 **Worker / 轻函数**，进入「函数」工作台：左边管理源码和 npm 依赖，中间编辑 TypeScript，右边发送 HTTP 请求，底部查看日志和部署记录。不需要 Git 仓库。一个项目环境的每个副本运行一个容器，默认其中只有一个 Bun 进程（可用 `WORKER_PROCESSES` 增加），同一副本内的多个函数共享该进程；项目和环境之间沿用 Berth 的容器、网络、变量和存储隔离。同项目的函数不是相互隔离的安全主体。

工作台使用独立的全屏布局，文件树、编辑器和调试区分别滚动。日志面板位于编辑器下方，可以收起；顶部可以切换环境、保存或发布，也可以返回项目。窄屏通过「文件 / 代码 / HTTP 调试」切换面板。

已有项目从服务列表进入 Worker，再点击「云函数」（位于「日志」后、「终端」前）或「打开工作台」。项目总览不重复显示云函数导航。

服务页的「日志」和「终端」同样适用于 Worker。选择与工作台相同的环境后，日志显示该环境运行实例的 stdout/stderr，终端进入该实例的容器；未部署的环境没有可连接实例。工作台下方的简易日志与服务日志复用同一日志接口。终端沿用现有权限：所有者可用，成员需要团队开启终端权限，只读成员不可用。终端内修改容器文件不会更新编辑器草稿或保存版本；发布仍以工作台保存的源码为准。

## Git 全栈 Worker

创建 Worker 时选择 Git 仓库，可以连接团队授权的 GitHub 仓库或填写公开 HTTPS 仓库地址。源码由仓库管理，工作台显示仓库、分支、子目录和已部署 commit，不提供编辑器保存；HTTP 调试、日志、终端、部署历史和预览晋升仍可使用。已有 Worker 不能切换源码模式或替换仓库，分支和子目录可以在服务设置中调整。

仓库的构建目录必须提交 `package.json`、`bun.lock`（或 `bun.lockb`）和 `berth.json`：

```json
{
  "worker": {
    "framework": "tanstack-start",
    "build": ["bun", "run", "build"],
    "entry": "dist/server/server.js",
    "assets": "dist/client"
  }
}
```

`tanstack-start` 默认使用以上构建命令、入口和静态目录；自定义框架使用 `framework: "custom"` 并指定 `entry`。`build` 是 argv 数组，不经过 shell。可选 `events` 和 `interceptor` 指向仓库内的事件与生命周期模块；路径必须是相对路径，不能包含 `..` 或使用平台保留的 `.berth` 目录。Git 模式的 HTTP 路由由框架入口负责，不扫描编辑器的 `functions/` 目录。

构建在 BuildKit 中使用固定版本 Bun 执行 `bun install --frozen-lockfile` 和构建命令。项目的安装/构建脚本可以执行，构建变量通过 secret mount 注入，不作为 build args。不要在构建脚本中把机密值写进产物。平台加入独立的 `.berth` runner 和 SDK，仓库不能预先包含这个目录。框架入口由 runner 加载，不应自行监听端口。

运行时先处理平台健康检查和签名事件，再对 GET/HEAD 提供静态文件，其余请求交给框架 fetch。静态文件和框架请求经过同一个拦截器；整个 `/__berth` 命名空间保留给平台。静态文件名包含内容指纹时使用 immutable 缓存，其余文件要求重新验证。识别的指纹有两种：至少含一个字母的 8 到 64 位十六进制串（纯数字视为日期或版本号）；JS 和 CSS 文件名中 Vite 默认的 8 位大小写混合哈希，读起来像单词的（如 `UserList`）和含 `-` 的不算。路径嵌套编码超过 8 层的请求直接返回 404。静态目录本身不能是符号链接，目录中的符号链接不提供服务。

Git Worker 默认资源为 500m CPU / 512 MiB，固定端口 3000。Git Worker 没有本地卷，副本数和发布策略按服务设置，可使用 predeploy 命令；选择 libSQL 时，启动前需在目标环境绑定或配置 libSQL。托管 libSQL 绑定会等待同环境的数据库健康后再执行迁移和启动；外部连接由应用自行验证。数据库存储模式创建后不能修改。

发布时留空 commit 会构建配置分支的最新提交，也可以指定 commit SHA。自动重启必须沿用已上线 commit；尚无上线版本时不会自动构建分支。预览晋升复用已验证的镜像和 commit，使用生产环境自己的变量和数据。Git Worker 暂不支持推送自动部署或 GitHub PR 自动预览。

## 从模板创建（可编辑的全栈应用）

在「新建云函数」中选择 Blog、Image generation 等模板时，面板在创建那一刻从模板仓库拉取一次源码（固定到分支当时的 commit），把全部文件复制进本项目的 Worker，作为可编辑的应用（`mode: "app"`）。之后源码只存在于面板：在工作台中查看、修改、保存和发布，与模板仓库不再关联，模板后续更新也不会自动同步。

- 创建后直接部署到**生产环境**，向导中填写的设置保存到生产环境，不再自动创建预览环境（需要时可以自行创建预览环境并发布）。
- 模板声明数据库时同时开启 D2 并绑定到这个 Worker：先部署 D2，再部署 Worker，`berth.json` 的 predeploy（如 `bun run db:migrate`）在首次启动前建表。示例数据（seed）不会自动写入。
- 构建方式与 Git 全栈 Worker 相同：根目录必须有 `package.json` 和带 `worker` 段的 `berth.json`，发布时缺少它们会返回 422。依赖在 `package.json` 中修改，工作台不显示依赖面板。
- 锁文件：某个保存版本第一次构建时不使用 `--frozen-lockfile`（编辑后无法在浏览器里重新生成 `bun.lock`），构建得到的 `bun.lock` 记录到该版本；之后重建、回滚和预览晋升都按记录的锁文件 frozen 安装。`package.json` 与 `bun.lock` 都未改动的保存会沿用上一版本的锁文件。
- 限制：最多 1000 个文件，单个文件 1 MiB，合计 8 MiB；只接受文本文件；路径不能包含 `.berth`、`.git` 或 `node_modules` 段。模板中的符号链接不会复制。
- 模板仓库是私有仓库时，面板需要配置 git token（`BERTH_GIT_TOKEN` 并允许 `--git-token-hosts github.com`，必要时用 `--git-token-orgs` 限定团队）；拉取失败返回 502 `template_fetch_failed`，不会留下任何服务或变量。
- 节点 agent 需要升级到同一版本：应用源码随部署请求发送，agent 的 gRPC 接收上限提高到 16 MiB。

已有的 Git 模式 Worker 和「连接自己的 Git 仓库」不受影响。

## 编辑器类型提示

编辑器使用 TypeScript 官方 Language Service，在浏览器的独立 Web Worker 中分析当前项目，包括尚未保存的文件。服务器不运行额外的语言服务进程；分析不会执行函数源码，也不会从 CDN 或 npm 自动获取类型。

- 输入成员名或 `.` 显示补全，`Ctrl+Space` 主动触发；补全面板显示参数和返回类型。
- 语法和类型错误显示下划线，悬停查看原因；悬停符号查看类型及文档。类型签名使用与平台代码展示相同的 Highlights 引擎和主题配色，保留多行结构。
- `F12` 或 `Cmd/Ctrl+点击` 跳转到本项目内的定义，支持 `@/` 导入和未保存的跨文件修改。悬停本项目的导入路径也会显示「打开文件」按钮，可直接点击；普通单击仍用于定位编辑光标。
- `Cmd/Ctrl+S` 保存草稿。类型检查只是编辑辅助，不替代运行测试，也不阻止保存或发布。

内置类型包括标准 Web API、与运行时版本对应的 Bun 类型，以及从本仓库 SDK 源码生成的 `@evumi/berth` 类型，覆盖函数上下文、生命周期、Queues/Alarms 和文档数据库。`Bun.env` 会提示平台变量名称，但值始终是可缺省的字符串；提示不表示该项目已经启用相应能力，也不会读取变量值。显式添加 `@evumi/berth-config` 依赖后可获得配置 SDK 提示。

平台 SDK 的导入路径和符号可以打开只读类型声明，查看方法、参数和返回值；关闭后回到原源码，未保存内容保持不变。声明不是 SDK 运行源码，不加入项目文件或发布版本。Bun 和标准库仍通过悬停查看类型。

目前不加载其他 npm 依赖的类型，因此第三方包即使能正常安装运行，编辑器也可能报告找不到模块，也不会提供虚假的文件跳转。退出项目会终止分析 Worker；语言服务加载或分析失败时可重试，基础编辑和保存仍可使用。

## 文件与请求

| 文件 | HTTP 路径 |
| --- | --- |
| `functions/index.ts` | `/` |
| `functions/hello.ts` | `/hello` |
| `functions/users/index.ts` | `/users` |
| `functions/users/[id].ts` | `/users/:id` |
| `functions/api/auth/[...path].ts` | `/api/auth/*`，`ctx.params.path` 是剩余路径 |
| `lib/*.ts`、`lib/*.js`、`lib/*.json` | 共享代码，没有路由 |
| `__interceptor__.ts` | 请求拦截器和生命周期 |
| `events.ts` 或 `events.js` | 已有 SDK 的 Cron / Queue / Alarm 事件处理器 |

`[...name]` 是 catch-all，只能作为文件名（最后一段），匹配前缀下的一段或多段：`/api/auth/sign-in/email` 得到 `path = "sign-in/email"`，`/api/auth/` 得到空字符串，`/api/auth` 本身不匹配，需要另写 `functions/api/auth/index.ts`。值是解码一次后的路径，`%2F` 会变成 `/`；不合法的编码原样传入。同一前缀下精确路由和 `[id]` 优先于 catch-all，同一目录只能有一个 catch-all。better-auth 这类挂在 `/api/auth/*` 下的库可以直接写成 `export const GET = (ctx) => auth.handler(ctx.request)`。

每个路由文件至少导出一个 `GET`、`POST`、`PUT`、`PATCH`、`DELETE`、`HEAD` 或 `OPTIONS`。选择最具体路径后，不支持的方法返回 405 和 `Allow`；不会继续匹配较宽泛的动态路径。HEAD 未定义时使用 GET 的状态和响应头并丢弃响应体；OPTIONS 未定义时默认返回 204 和 `Allow`。CORS 由应用的拦截器设置。

```ts
// functions/users/[id].ts
import type { FunctionContext } from '@evumi/berth/worker'
import { db } from '@/lib/db'

export async function GET(ctx: FunctionContext) {
  const user = await db.collection('users').findOne({ _id: ctx.params.id })
  return user ?? Response.json({ error: 'Not found' }, { status: 404 })
}

export async function PATCH(ctx: FunctionContext) {
  const { name } = await ctx.request.json()
  if (typeof name !== 'string') return new Response('Invalid name', { status: 400 })
  return db.collection('users').updateOne({ _id: ctx.params.id }, { $set: { name } })
}
```

`ctx.request` 是标准 Request，`ctx.params` 是路由参数，`ctx.query` 是 URLSearchParams。返回对象会变成 JSON，字符串变成文本，undefined 变成 204；Response 和流可以直接返回。请求体上限 10 MiB。

`@/` 固定指向本项目根目录，例如 `import { GET } from '@/functions/hello'`。这是普通模块调用，不会再次经过 HTTP 或拦截器；可直接传递当前 ctx，也可把共享业务逻辑移入 `lib/`。没有跨项目源码导入接口。容器只包含该版本的源码与依赖；访问其他公开 HTTP 服务仍是普通应用网络请求。

## 请求前后与生命周期

```ts
// __interceptor__.ts
import type { FunctionContext, Next, WorkerRuntime } from '@evumi/berth/worker'

export function onStart(runtime: WorkerRuntime) {
  runtime.state.set('requestCount', 0)
}

export default async function (ctx: FunctionContext, next: Next) {
  const started = performance.now()
  ctx.state.set('requestId', crypto.randomUUID())
  ctx.runtime.state.set('requestCount', Number(ctx.runtime.state.get('requestCount')) + 1)
  // 可直接返回 Response，拒绝或提前完成请求。
  const result = await next(ctx)
  const response = new Response(result.body, result)
  response.headers.set('X-Request-Id', String(ctx.state.get('requestId')))
  response.headers.set('Server-Timing', `app;dur=${performance.now() - started}`)
  return response
}

export function onError(error: unknown, ctx: FunctionContext) {
  // 不把异常栈或变量值返回给访问者。
  return Response.json({ error: 'Request failed', requestId: ctx.state.get('requestId') }, { status: 500 })
}

export async function onStop(runtime: WorkerRuntime) {
  // 关闭本进程连接；不能用这个钩子保证关键业务数据落盘。
}
```

- `next(ctx)` 最多调用一次，防止同一请求重复产生副作用。
- `ctx.state` 每次请求新建，不在并发请求之间共享。
- `ctx.runtime.state` 是该进程共享的 Map；重启、发布、崩溃后清空。不要把它当持久数据库，也不要用它承诺跨进程锁或计数。
- 所有用户 HTTP 请求（含 404、405、默认 OPTIONS）经过拦截器。平台健康检查和签名事件走独立入口，不经过 HTTP 拦截器。
- 模块顶层在启动 import 时执行，早于 onStart。onStart 成功后才开始监听；失败则启动失败。SIGTERM/SIGINT 开始后，包括旧 keep-alive 连接在内的新请求返回 503，已开始的请求继续排空，再调用 onStop。排空和 onStop 共用 8 秒上限；仍有请求或事件流未结束时，onStop 在第 7 秒开始执行；SIGKILL/断电不会执行 onStop。
- 异常会写入容器日志并经现有 agent 脱敏；默认 HTTP 500 不返回堆栈。onError 自己失败时也返回通用 500。

### 响应之后的工作

`ctx.waitUntil(promise)` 让任务在响应返回之后继续执行，不拖慢响应。失败只写日志。Worker 停止时会等待这些任务，但与请求排空、`onStop` 共用 8 秒上限；不能丢失的工作应放进队列。Git 全栈 Worker 的自定义框架从 `fetch(request, env, ctx)` 的第三个参数取得同一个方法，TanStack Start 可以在拦截器的 `ctx` 上使用。

```ts
export async function POST(ctx: FunctionContext) {
  const order = await ctx.request.json()
  ctx.waitUntil(fetch('https://example.com/hook', { method: 'POST', body: JSON.stringify(order) }))
  return { accepted: true }
}
```

### WebSocket

`ctx.upgradeWebSocket(handlers)` 把当前请求升级为 WebSocket，并返回要交还的响应：

```ts
// functions/ws.ts
export function GET(ctx: FunctionContext) {
  if (ctx.request.headers.get('origin') !== Bun.env.BERTH_PUBLIC_URL) return new Response('Forbidden', { status: 403 })
  return ctx.upgradeWebSocket({
    open(socket) { socket.send('ready') },
    message(socket, data) { socket.send(data) },
    close(socket, code, reason) {},
  })
}
```

- 先检查用户身份和 `Origin`，再升级：浏览器从任何网站发起 WebSocket 都会带上 Cookie。
- 升级发生在调用的那一刻。拦截器要在 `next(ctx)` 之前拒绝请求；之后修改响应不再有效，需要的响应头用第二个参数 `{ headers }` 传入。
- 普通 HTTP 请求得到 426，非 GET 的升级请求得到 405，握手不完整得到 400。
- 单条消息最多 1 MiB。客户端读得太慢、积压超过 1 MiB 时会被断开，不会悄悄丢消息。
- 处理函数抛错时写日志并以 1011 关闭连接。异步的 `message` 不会互相等待，需要顺序时由应用排队。
- 发布、缩容或重启时连接以 1001 关闭，客户端应自动重连。连接只属于一个进程，向其他副本或进程的连接广播需要经过 KV、队列或数据库。

## 依赖和版本

Bun 直接运行 TS，无需先编译 JavaScript 或生成可执行二进制。部署时由平台生成固定 Dockerfile、package.json、tsconfig 和路由清单，使用固定版本和 digest 的 Bun 镜像。依赖在隔离的 BuildKit 中通过 `bun install --ignore-scripts` 安装；应用请求期间使用 `--no-install`，不会临时下载包。依赖安装脚本未开启，因此依赖必须支持这种安装方式。

编辑器支持最多 128 个文件、单文件 256 KiB、总源码 1 MiB、64 个 npm 依赖。包名和版本只接受 npm registry 形式，不支持 git/file/URL 依赖。平台 SDK 内置在构建上下文；其他包在依赖面板添加。`@evumi/berth` 不能被用户依赖覆盖。

保存只更新草稿并创建内容哈希版本，不改变运行中的代码。发布固定整个项目版本；首次成功构建的 bun.lock 写入该版本，此后 frozen install。仅修改源码且依赖声明未变时沿用已固定的 lock。两个编辑器同时保存时，旧 revision 收到 409，不会覆盖新内容。平台运行时和内置 SDK 随 Berth 版本升级，升级后重新构建可能包含新的平台代码；晋升已测试镜像可保持完全相同的代码和依赖。

在工作台底部的「发布历史」中，已上线版本可打开「对比源码」。默认以同环境前一次成功发布为基线，也可选择更早的已发布版本，或显式从空白查看全部源码。对比按部署记录的 `commit_sha` 读取两个固定快照，不使用当前草稿，也不混入另一环境的发布；打开或关闭对比不会修改编辑内容。

文件增删和修改使用现有 `@pierre/diffs` 展示，TypeScript、JavaScript 和 JSON 复用 Highlights 引擎与主题，支持并排和统一视图。依赖声明、数据库模式单独展示为配置差异。快照读取失败会显示错误，不会替换成空文件。这是源码和依赖声明的比较，不包含运行时变量、数据库数据、构建锁文件、平台运行时或内置 SDK 的镜像差异。

先发布 preview 并调试，再晋升到 production，可复用正在运行、相同源码版本的预览镜像。环境变量在目标环境启动时注入，数据不复制。Worker 没有卷，副本数和发布策略按服务设置（默认一个副本、蓝绿发布）。不承诺 Cloudflare isolate 级别的冷启动或每请求独立隔离。没有镜像仓库时镜像只能在构建节点使用，跨节点晋升需要镜像仓库。

## libSQL 文档数据库

Worker 不提供本地 SQLite，也没有持久卷；容器内写入的文件在重新发布后丢失。需要持久数据时使用 D2（libSQL）、项目 KV 或对象存储。

创建时选择 libSQL，可链接项目里已有的 libSQL 数据库，或在当前环境设置 `LIBSQL_URL`、`LIBSQL_AUTH_TOKEN`。模板提供 `@/lib/db`，安装 `@libsql/client` 并调用 `openLibSQLDocumentStore`。数据库模式创建后固定，避免把切换驱动误当作迁移数据；更换数据库需显式迁移。远端 preview/production 应绑定不同数据库或凭据；手动填写同一 URL/token 就是在主动共享数据。

```ts
import { db } from '@/lib/db'

const users = db.collection('users')
await users.insertOne({ name: 'Ada', age: 28, profile: { city: 'Shanghai' } })
await users.createIndex({ age: 1 })
const rows = await users.find({ age: { $gte: 18 }, 'profile.city': 'Shanghai' })
  .sort({ age: -1 }).limit(20).toArray()
await users.updateOne({ _id: rows[0]._id }, { $inc: { visits: 1 }, $set: { active: true } })
```

这是 MongoDB 风格的有限查询 API，转换成带参数的 SQLite JSON SQL；没有 MongoDB 服务，也不要求用户预定义表结构。支持 insertOne、find/findOne、countDocuments、updateOne、deleteOne、createIndex；比较/组合运算和边界见 [SDK 文档](../sdk/js-berth/README.md)。不支持完整 MongoDB wire protocol、聚合流水线或任意对象/数组比较。集合是查询命名空间，项目/环境安全边界是数据库文件或远端凭据。索引仍然影响性能；免 schema 不等于免索引。

无确认的写入不会自动重试。SQL 和文档接口共用数据库时不要修改 SDK 的 `_berth_documents` 内部表约束。默认读取 100 条、上限 1000，文档最大 1 MiB；更新的 `$inc` 使用单条 SQL，类型错误时整个更新失败。完整基准、原始结果和复现步骤见 [benchmark](../sdk/js-berth/bench/README.md)。

## 现有项目能力与运维

KV、Queues/Alarms、Cron、S3 保持现有项目能力和 SDK。变量仍通过 `Bun.env` 读取。`BERTH_PUBLIC_URL` 是当前环境的公开地址（有自定义域名时取第一个，否则取平台生成的域名，带 `https://`），用于 better-auth 的 `baseURL`、支付回跳等；没有域名时不注入。值在容器创建时确定，之后新增域名要重新发布才生效。`events.ts` 可导出 SDK 的 queue/alarm/scheduled handlers，平台签名入口为 `/__berth/events`；将队列/闹钟的消费者路径或 Cron HTTP 路径指向它，并沿用现有签名验证。普通 HTTP Cron 也可直接调用任意函数路径。平台保留整个 `/__berth` 命名空间，源码路由不能占用它。

调试器只访问所选环境的正在运行的托管实例，不访问任意 URL、不跟随重定向。调试请求体最多 1 MiB、响应显示前 4 KiB，响应/错误继续脱敏；流式响应应直接访问真实 URL 验证。访问测试器需要项目成员权限，源码只读沿用 viewer 权限。

平台日志不记录源码和依赖秘密，但源码本身对项目查看者可见，密钥应放变量而非源码。

Worker 的手动 preview 独立于 Git PR 预览。混合项目的新 Git PR 环境不会隐式发布 Worker 草稿；已部署的 Worker 环境唤醒时复用其原版本。

## 并发与容量

每个 Bun 进程可以同时处理多个 HTTP 请求。每次请求有独立的 `ctx.state`；模块变量和 `ctx.runtime.state` 只在同一进程内由全部函数共享，不在副本之间同步，`onStart` 也在每个副本各执行一次。多副本时，需要共享的状态放 KV、D2 或对象存储。异步等待可以交错执行，但长循环和 JSON 解析等同步计算仍占用同一个 JS 线程。跨 `await` 的应用级“先读后改”不是原子操作；计数使用 SDK 的 `$inc` 或 SQL 原子更新。

平台不限制一个请求处理多久，也不会因为暂时没有输出而断开（以前超过 10 秒没有输出会被切断）。客户端断开时 `ctx.request.signal` 会触发，长任务应监听它。队列和定时器仍按各自设置的超时时间执行。

### 自动扩缩容

在服务设置中可以为 Worker 开启自动扩缩容，与其他服务的规则相同，只作用于生产环境。以等待外部接口为主的 Worker 适合用「每个副本的并发请求数」，以计算为主的适合用 CPU。仍带旧 `/data` 卷的 Worker 需要先移除该卷。

### 单副本多进程

服务变量 `WORKER_PROCESSES`（1 到 16，默认 1）设置每个容器内的 Bun 进程数。各进程监听同一端口，由内核按连接分配，因此一段长计算只占住其中一个进程。修改后需要重新部署；旧镜像要重新构建一次才支持。

- 只有 CPU 上限大于 1 核时才能提高计算吞吐，建议不超过 CPU 核数。默认的 0.25 核不会受益。
- 每个进程独立加载应用，空载约多占 30 MiB，另有一个管理进程。请相应提高内存上限。
- `ctx.runtime.state`、模块变量、`onStart` 和 `onStop` 都是每个进程各一份。
- 运行中退出的进程会被替换；启动 10 秒内退出或一分钟内反复退出时整个容器退出，由平台按启动失败或重启处理。

### 并发上限

服务变量 `WORKER_MAX_CONCURRENCY`（默认不限制）设置每个进程同时处理的 HTTP 请求数，流式响应算到最后一个字节。超出的请求立即得到 503 和 `Retry-After: 1`，不排队，也不经过拦截器。健康检查、平台签名事件和已建立的 WebSocket 不受限制，也不占用名额。这两个变量的值无效时，新版本启动失败，旧版本继续服务。

经过边缘代理的域名会按负载分流：轮到的副本比最空闲的副本至少多 2 个在途请求时，请求改发给后者。已建立的 WebSocket 和事件流（SSE）不计入在途请求；最近 10 秒内返回过 5xx 或中断过连接的副本只处理轮到自己的请求，不会因为“空闲”而多分。金丝雀发布的比例不受影响，但两个版本各占 50% 时权重相同，较慢的版本会少分到请求。

与「每个副本的并发请求数」自动扩缩容一起使用时，目标值要明显低于 `WORKER_MAX_CONCURRENCY` × `WORKER_PROCESSES`：超出上限的请求立即被拒绝，不会累积成在途请求，目标值达不到就不会扩容。

默认限制为每容器 128 MiB、0.25 CPU，CPU/内存可在服务设置中调整。服务端渲染（SSR）应用要调高内存时，建议直接设为 320 MiB 以上：gVisor 会把 Bun 程序文件算进已用内存，限额在 256 MiB 左右时垃圾回收会过于频繁，SSR 吞吐反而明显下降。Worker 没有卷，可以在服务设置中调整副本数（分布到多个节点）和发布策略。未配置镜像仓库时，构建出的镜像只在构建节点上，所有副本都运行在该节点，不能跨节点容错。HTTP 调试只发往在线节点上的实例，失败时不会换一个副本重试（请求不一定可以重复执行）。D2 数据库本身也可以设置 1–5 个实例（1 个主节点加副本），主节点所在机器离线约 2 分钟后自动切换到同步最新的副本。早期创建、仍带 `/data` 卷的 Worker 在移除该卷前固定单副本、recreate 发布，可以在服务设置中一键移除后再调整副本数。本地 SQLite 模式已移除，以前保存为 SQLite 的 Worker 可以改为不使用数据库或 libSQL 一次，旧文件不会迁移。

容量应以目标节点和隔离运行时的 HTTP 压测为准。SDK 微基准不包含 gVisor、容器 CPU 配额、请求调度、磁盘提交和入口网络。节点本机 loopback 成绩不代表 Traefik/TLS/mesh 的端到端成绩。
