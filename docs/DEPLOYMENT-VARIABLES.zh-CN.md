# 部署平台变量

[English](DEPLOYMENT-VARIABLES.md) | **简体中文**

Berth 自动注入下列非敏感元数据，不需要手动配置。`BERTH_ENV` 区分环境类型，
`BERTH_ENVIRONMENT` 是具体环境名称，例如 `production`、`pr-42`。

| 变量 | 含义 / 示例 | 可用阶段 |
|---|---|---|
| `BERTH` | 固定为 `1` | 构建、运行 |
| `BERTH_ENV` | `production` 或 `preview` | 构建、运行 |
| `BERTH_ORG_ID` | 所属组织 ID | 构建、运行 |
| `BERTH_PROJECT_ID` | 所属项目 ID | 构建、运行 |
| `BERTH_DEPLOYMENT_ID` | 当前部署 ID | 构建、运行 |
| `BERTH_SERVICE` | 服务 slug | 构建、运行 |
| `BERTH_SERVICE_ID` | 服务 ID | 构建、运行 |
| `BERTH_ENVIRONMENT` | 环境名称 | 构建、运行 |
| `BERTH_ENVIRONMENT_ID` | 环境 ID | 构建、运行 |
| `BERTH_GIT_COMMIT_SHA` | 实际检出的 Git commit SHA | 构建、运行；仅 Git 来源 |
| `BERTH_PR_NUMBER` | 预览环境关联的 PR 编号 | 构建、运行；仅 PR 预览 |
| `BERTH_PUBLIC_URL` | 当前环境的公网 URL，优先自定义域名，否则生成域名 | 构建、运行；仅对外服务且已绑定域名 |
| `BERTH_PROJECT_PRODUCTION_URL` | 同一服务的生产环境公网 URL；生产、预览部署均指向生产地址 | 构建、运行；仅对外服务且生产环境已绑定域名 |
| `BERTH_PREVIEW_URL` | 预览 URL，优先生成域名，否则首个绑定域名 | 构建、运行；仅有域名的对外预览服务 |
| `BERTH_SERVICE_HOST` | 同项目、同环境内的稳定服务 DNS 名 | 运行 |
| `PORT` | 服务端口 | 运行；有端口的服务，且仅当该服务没有定义 `PORT` 变量时 |

`PR_NUMBER` 和 `PREVIEW_URL` 保留为 `BERTH_PR_NUMBER`、`BERTH_PREVIEW_URL` 的兼容别名。
所有 URL 包含 `https://`。无域名、内部服务或不适用的字段不注入，应用可自行回退。
`BERTH_PROJECT_PRODUCTION_URL` 按当前服务解析，不会取项目内其他服务的地址；优先生产环境的首个自定义域名，否则取生成域名。
生产环境没有域名时不注入，也不会回退到预览域名；预览环境本身没有域名仍可获得生产 URL。

PR 编号描述环境；一个预览环境中的其他仓库服务也会获得该编号，不表示其代码来自该 PR。

`PORT` 只是默认值：仅当服务自己（直接设置或继承）没有 `PORT` 变量时，Berth 才注入服务端口。你定义了 `PORT`，就以你的值为准，适合在容器内自带代理、监听其他端口的镜像。

## 用名字访问同一项目里的其他服务

同一个项目环境里的服务靠名字互相访问。请使用全限定名 `<服务slug>.agent.berth.internal`。它由 Berth 为该环境提供的 DNS（节点上的 agent，TTL 5 秒）应答，无论对方在同一节点还是别的节点都能解析，而且只指向已路由的副本（健康并接收流量）：仍在启动、或重新部署期间正在排空的副本不会被返回。所以重新部署把服务挪到别的节点也不会让这个名字失效。自带解析器的程序（nginx、HAProxy、Envoy、许多 Go 和 Java 客户端）不使用搜索域，请给它们这个全限定名。

裸的 `<服务slug>` 对走系统解析器（会用搜索域）的程序也有效：系统解析器先试全限定名，所以得到同样的答案。不经搜索域直接询问裸名的程序（某些客户端、直接发给引擎的查询）则在本节点有该服务的容器时得到这个容器（不论它处于什么状态，引擎的 TTL 很长，Docker 上是 600 秒），否则得到上面同样的答案。

例外：节点的 agent 不运行 Berth 的 DNS（关闭了 forwarder、agent 非 root、或无法绑定 53 端口）时没有搜索域。此时全限定名对别的节点上的兄弟服务有效，对本节点上的兄弟服务则只有裸 `<服务slug>` 有效。发布在回环地址上的副本（节点加入网格之前创建的容器）在重新部署之前同理。这个名字和裸名一样限定在项目环境内：其他项目、其他环境（包括预览环境）或其他组织的服务解析不到它。

目前无法引用兄弟服务的变量（`BERTH_SERVICE_HOST` 只存在于服务自己的容器里，唯一的引用语法是 `${{ org.NAME }}`），所以请在 compose 文件或模板里手写这个名字。兄弟服务这一侧不需要任何设置，但发起访问的容器必须用 Berth 的 DNS：在节点 agent 提供它之前创建的容器（旧容器）需要重新部署一次。

示例：nginx 代理同项目里端口为 8080 的服务 `api`：

```nginx
# Docker 里容器的解析器是 127.0.0.11。Podman 里是该网络的网关（/etc/resolv.conf 的第一个 nameserver）；
# 官方 nginx 镜像可以代填：设置 NGINX_ENTRYPOINT_LOCAL_RESOLVERS=1，在模板里写 ${NGINX_LOCAL_RESOLVERS}。
resolver 127.0.0.11 valid=10s ipv6=off;

server {
  listen 80;
  location / {
    # 用变量，nginx 才会在请求时解析、并在 valid 之后重新解析：对方换节点它跟得上，
    # 对方还没起来时 nginx 也能启动。
    set $upstream http://api.agent.berth.internal:8080;
    proxy_pass $upstream;
  }
}
```

如果写成字面量 `proxy_pass http://api.agent.berth.internal:8080;`，nginx 在启动时解析一次，解析不到（对方还没起来）就直接退出，重启次数用完后部署失败。用变量时 nginx 能启动，对方没起来期间的请求得到 `502`（`could not be resolved (3: Host not found)`），对方起来后恢复。`valid` 请保持较短：Berth 对这个名字的应答 TTL 是 5 秒，nginx 的 `valid` 会取代它，设长了会在副本消失后继续使用旧地址那么久。

## 应用看到的客户端地址

连到容器的连接来自入口节点，所以应用看到的对端地址是该入口节点的网格地址，不同入口节点的地址不同，也不是访客地址。入口会把真实客户端地址追加到 `X-Forwarded-For` 末尾：请取最右边的一项。客户端自己带来的值会保留在它的左侧，可以伪造，不要读第一项。

## 构建和运行

- 本地 Railpack 和 Worker 应用的安装、构建脚本直接读取环境变量。
- Dockerfile 通过非敏感 build args 接收元数据，必须在需要的构建阶段声明 `ARG`。
- GitHub Actions 使用 Berth 可复用构建工作流的 `config.build_env`；工作流支持 Dockerfile
  build args 和 Railpack 构建环境。自定义工作流需要自行接入该字段。
- 普通服务、Worker、predeploy 命令和 Cron 命令容器在运行时自动获得这些元数据。
  编辑器 Worker 使用原有的 `BERTH_WORKER_REVISION`，不注入 Git SHA；镜像、数据库服务也不提供 Git SHA。

Dockerfile 示例：

```dockerfile
FROM node:22 AS build
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci
COPY . .
ARG BERTH_ENV
ARG BERTH_DEPLOYMENT_ID
ARG BERTH_GIT_COMMIT_SHA
RUN npm run build
```

`ARG` 的值一变，它后面的 `RUN` 就会重新执行，而 `BERTH_DEPLOYMENT_ID` 每次部署都不同：请把这些参数声明在安装依赖的步骤之后。Berth 自动生成的构建也是这样处理的：在锁文件或你的构建变量变化之前，安装步骤一直复用；构建步骤则每次部署都会执行。

Node.js / Bun 运行时示例：

```js
const isPreview = process.env.BERTH_ENV === 'preview'
const deploymentId = process.env.BERTH_DEPLOYMENT_ID
const baseURL = process.env.BERTH_PUBLIC_URL ?? 'http://localhost:3000'
```

这些名称由平台管理，同名自定义变量不会覆盖它们，不适用的字段也不能用自定义变量伪造。
不自动设置 `NODE_ENV`、`CI`、`VERCEL_*` 或前端框架的 `NEXT_PUBLIC_*` / `VITE_*` 前缀。
若需要浏览器读取某个非敏感字段，由应用显式选择并写入产物。

Git SHA 取实际构建结果，不把分支名、环境最新 head 或编辑器修订号当作 SHA。
回滚复用原镜像：运行时部署 ID 是新部署 ID，SHA 是原镜像记录的提交号；
构建时写进静态产物的 ID、环境和 URL 仍属于原构建。跨环境复用镜像也不会改写静态产物。

## 组织变量

多个服务共用的值（数据库 URL、API 密钥）可以在 **组织设置 → 变量**（或 `berth org-variable set`）中定义一次。服务位于所选项目中或本身被选中时会收到该组织变量（未选择任何项目或服务：所有项目）。生产环境默认收到；预览环境只有在该变量允许预览时才会收到。平台服务和数据库服务不会继承组织变量。

优先级从高到低：**服务变量 > 环境变量 > 组织变量**。如需以其他名称或在更长的值中使用组织变量，可显式引用：

```
DATABASE_URL=postgres://app:${{ org.DB_PASSWORD }}@db.internal/app
```

引用不适用于该服务的组织变量时保持原样。组织变量均视为机密：在界面、API 和 CLI 中隐藏（成员可单独查看，并记入审计日志），并从日志中脱敏。标记为构建时可用的变量以 BuildKit secret 挂载。运行中的服务在下次部署时获得新值；保存后，面板会列出受影响的服务，并可一键重新部署。

## 凭据和升级

上述变量是公开部署元数据。Config、KV、Cron、Queues、Alarms、S3 等能力的凭据仍仅在运行时注入，
不会因为此功能自动进入构建。用户构建秘密仍使用 BuildKit secret mounts，不转换为 build args。
日志只豁免明确列出的元数据名称；未知 `BERTH_*` 仍保密，与私密变量重合的值仍脱敏。

先升级 agent，再升级 panel；Actions 构建需将可复用工作流引用更新到包含此功能的版本，
并同步 panel 的受信工作流引用配置。升级不会重启现有服务，重新部署才会获得新变量。
构建元数据在构建时读取，运行元数据在容器创建时读取；修改域名后需重新部署，
需要更新静态产物中的 URL 时还必须重新构建。
