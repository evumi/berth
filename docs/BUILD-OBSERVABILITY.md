# Berth 构建日志、取消与资源边界

本说明对应 2026-10-27 的 Git/Railpack/BuildKit 修复，记录最终代码行为、接口与验收范围。控制面板与两个节点已部署 `v0.0.6+fix.4`；Linux 全仓 race、最后进度修正的独立回归及真实拉取/取消验证已通过，完整项目构建尚未完成。连通性审查与其他未修复限制见 [NETWORK-AUDIT.md](NETWORK-AUDIT.md)。

## 1. Git 阶段与网络停滞

相关实现：`internal/gitsrc/observe.go`、`clone.go`，`internal/agent/build/progress.go`。

`gitsrc.Options.Logf` 输出解析、连接、固定 Git endpoint 响应、下载字节、文件树检查及 checkout 阶段。实际连接仍通过原有 netguard 检查；不会因增加日志而接受任意代理或放松私网/metadata 限制。每次 clone 有独立的活动状态与取消原因，避免并发 clone 相互重置停滞时钟。

默认连续 2 分钟没有网络数据即以 `ErrStalled` 取消，调用方可用 `errors.Is` 识别；等待期间每 20 秒通知一次。响应字节与 sideband 更新网络活动，EOF 后停止网络停滞判断，不把本地解包/checkout 算成远端停滞。错误包含阶段、耗时与实际总超时。

日志回调串行执行且先脱敏。网络事件只记固定 endpoint 名称和状态，不记请求 URL/query/header；sideband 继续经过 build lineWriter。CR 进度按阶段约 1 秒节流，done 立即输出，阶段切换先输出上一阶段末条，结束时 flush。可打印字符规范化后再次脱敏，最后限制为 1024 字节，避免先截断秘密再失去匹配机会。

回归覆盖有效 info/refs 后 upload-pack 挂起、取消后关闭 body、独立 clone 活动状态、总超时原因、CR/快速 done/阶段切换、UTF-8 长行与控制符插入秘密。

## 2. mise 准备与公开资产镜像

相关实现：`internal/agent/build/railpack.go`、`release_download.go`、`progress.go`。

mise gate 无竞争时不增加等待行；竞争时说明等待原因，每 15 秒通知，取得 gate 后输出等待耗时。取消的请求不会占住 gate。

下载每 5 秒输出字节数与 KiB/s，连续 60 秒无响应字节即取消；准备流程总上限 5 分钟。下载结束后关闭网络监控，校验与解压不计入网络停滞。已验证缓存继续复用，临时 archive 在失败时清理。

操作员可通过 `BERTH_GITHUB_RELEASE_MIRROR` 配置固定公开 mise Release 资产的下载镜像。这个配置不接受租户构建环境变量覆盖，不用于私有 GitHub 仓库或其他任意资产。下载器只接受 HTTPS，跳转同样禁止 HTTP 降级，不使用 CookieJar，跳转清除 Authorization/Cookie/Referer；错误与错误链不暴露签名 URL 或镜像凭据。固定 archive 与解压后二进制的 SHA256 均必须通过，任一不匹配都保留原可用二进制。

回归覆盖 TLS 响应体停滞、进度节流、签名跳转、凭据隔离、HTTP 降级拒绝及双 SHA 校验失败。这套下载器的跳转保证不能套用到下文 BuildKit registry mirror。

## 3. Railpack 规划取消与宿主输入限制

相关实现：`internal/agent/build/plan_worker.go`、`railpack_safety.go`、`railpack.go`，`cmd/berth-agent/main.go` 内部 worker 路由。

Railpack v0.43.0 的 `GenerateBuildPlan` 没有 context，上游 mise 命令使用 `exec.Command`；仅在外层 goroutine 返回不能停止实际规划。现在通过同一 agent executable 的内部 `__berth-plan-worker` 子进程执行规划：

- 固定 argv 不包含源码路径、构建变量或秘密；请求通过最多 8 MiB 的 JSON stdin 传入。
- JSON stdout 最多 16 MiB；stderr 不直接输出给用户，结构化日志仍逐条经过既有 lineWriter。
- 独立进程组，取消、5 分钟超时或输出超限时终止进程组并 `Wait`，不只停止等待结果。
- 开始、每 10 秒等待及完成/取消均有阶段日志。
- worker 仅继承固定 `PATH=/usr/local/bin:/usr/bin:/bin` 与 `LANG=C.UTF-8`；宿主 GitHub token、loader hooks 等不进入 worker。租户构建变量作为受限请求数据传入，不混入启动环境。

**这个子进程是取消边界，不是 OS sandbox。** Railpack 规划仍会在宿主调用 mise 查询版本。任意 `railpack.json.packages` / `RAILPACK_PACKAGES` 工具键可选择执行插件；上游只为 `mise list` 设置 `MISE_SAFE=1`，而 latest/ls-remote 使用不继承 worker 环境的显式环境并设置 `MISE_NO_CONFIG=1`。因此不能用 worker 的环境变量或系统配置代替输入校验。

主流程与 worker 均执行相同安全检查：

- 自定义工具键只允许 `bun`、`deno`、`dotnet`、`elixir`、`erlang`、`go`、`java`、`node`、`python`、`ruby`、`rust`、`zig`、`pnpm`、`yarn`。
- 版本只接受有长度限制的普通版本约束；拒绝任意 backend、模板、内联工具选项、插件与 alias。需要这些能力的项目应使用 Dockerfile，让构建步骤走现有 BuildKit 容器路径。
- 检查环境变量、自定义 Railpack config、mise 配置、`.tool-versions` 及语言版本文件。package.json/package.json5 使用与上游一致的 JSONC/JSON5 解析顺序和语义，避免不同解析器漏检。
- 普通 Node/Bun semver/lts、纯 `{version="..."}` mise 表与 Corepack 完整 `+sha224/256/384/512.<hex>` 固定串保留支持。版本文件仅文件开头 BOM、整行注释及前有空白的行尾 `#` 按上游规范化；`22 # comment` 可接受，`22#tag` 不会误当 `22` 放行。
- 规划前检查 `/tmp/railpack/mise/data/plugins`：非空、不可读取或 data/plugins 路径为符号链接时拒绝执行并提示管理员检查，不自动删除。正常 installs/downloads/cache 不受影响。此检查不承诺恢复已受入侵主机的信任。

回归覆盖主流程与 worker 双重拒绝、JSON/JSONC/JSON5、自定义配置路径、env、插件/alias/template/内联选项、版本兼容、缓存不误判/不删除、启动环境不继承凭据、argv 不含秘密及取消后父子进程退出。工具允许集通过输入边界回归，不代表所有语言项目的真实网络规划均已验收。

## 4. BuildKit 准备、并发与主机资源

相关实现：`internal/agent/build/buildkitd.go`、`pull_progress.go`、`concurrency.go`、`build.go`。

同组织 ensure 锁使用可取消等待，不为等待锁留下无法退出的 goroutine。BuildKit 镜像拉取每 5 秒汇报聚合下载 current/total、KiB/s、完成层数及层状态；新阶段与终态立即输出。下载速度只累计 Downloading bytes，不将 Extracting 吞吐计入下载；相同进度不刷新停滞时钟。首次观察到层下载字节后，连续 2 分钟无进展取消；总上限 10 分钟；连接 BuildKit 保留 60 秒上限及等待通知。

全局 build slots 默认 1，范围 1–64，覆盖跨组织和同组织的完整 clone/plan/solve 生命周期。排队可取消，每 15 秒通知，完成或错误后释放；回归确认取消不会偷占 slot 或释放其他构建的 slot。`--build-concurrency` 显式 flag 优先于 `BERTH_BUILD_CONCURRENCY`。

每个 BuildKit daemon 的既有限额保持：内存 `min(4 GiB, host RAM/2)`，CPU `clamp(host CPUs/2, 1, 2)`，PIDs 4096；操作员已有 `--buildkit-memory-mb` / `--buildkit-cpus` / `--buildkit-pids`。默认单构建避免小主机同时启动多个组织构建，各自占用半数内存；空闲 daemon 仍可能保留常驻内存，原有 15 分钟 idle reap 保持。

这些 slots 只控制构建流程，不是所有应用与 job 的资源账本。predeploy job 的停止/删除失败或节点断连时，面板可能在容器仍运行前释放调度预留；需要持久化 job 预留及停止确认才能消除此限制，详见 NETWORK-AUDIT 的 **R2**。本轮没有把构建限流描述为 job 残留已解决。

Docker/containerd 可能在元数据读取或续传时不发送公开的层字节事件。未观察到真实字节前，日志明确显示等待 Docker 进度，仅使用十分钟总限，不能因 API 静默断言网络停止。观察到字节后才启用两分钟停滞检测；重复字节不刷新时钟，解包秒数递增仍算处理进展。未知总量不显示 `0/0 MiB`，镜像引用不计作一层，Docker 29 的 `Extracting` 秒数显示为耗时。

## 5. BuildKit 的 Docker Hub 与 GHCR 镜像配置

相关实现：`internal/agent/build/registry_mirrors.go`、`buildkitd.go`。

Docker daemon 的 registry mirrors 原先不会自动传给 BuildKit，因而可能出现 Docker 能拉 BuildKit、solve 却直连 Docker Hub 超时。现在读取管理员 `Docker Info.RegistryConfig.Mirrors`，只接受无凭据、查询、片段及 dot path 的 HTTPS URI；`http://` mirror（局域网缓存、Blacksmith 等 CI runner）直接跳过并在构建日志里记一行，BuildKit 仍走 HTTPS 访问 Docker Hub，不降级也不拒绝构建，其他不合规条目仍报错；保留顺序和路径，转换为 BuildKit 所需 `host[:port][/path]`，只为 `registry."docker.io"` 设置 mirrors 映射，不传 registry auth，也不增加第三方镜像源。

生成配置为 docker.io 和每个 mirror authority 显式设置 `http=false`，禁用 BuildKit 对 localhost 的隐式 HTTP 默认；保持标准 TLS 证书验证，不开启 insecure。**所用 BuildKit/containerd resolver 的 redirect 处理仍允许 HTTPS→HTTP 跳转，当前实现不提供 mise 下载器那样的全链路 HTTPS 保证。** 必须把镜像源作为管理员信任配置；如果运维要求所有跳转保持 HTTPS，需额外约束镜像入口或修改 resolver。租户构建变量不能选择镜像源。

配置用 Docker CopyToContainer 写入 `/tmp/berth-buildkitd.toml`，不用 host bind；rootless/standard 均通过 `--config` 指定。配置 hash 变化后仅在空闲时重建 daemon，保留 cache volume，不中断活跃构建。官方 Docker Hub fallback 仍由 BuildKit 处理。

GHCR 通过 agent 进程的 `BERTH_BUILDKIT_GHCR_MIRRORS` 单独配置，值为逗号分隔的受信 HTTPS URL；项目变量无权选择来源。相同配置文件包含 `registry."ghcr.io"`，覆盖 Railpack frontend 和 GHCR 基础镜像，官方 GHCR 保留为后备。BuildKit 的 mirrors 同时具有 pull/resolve 权限，不能表达 Docker hosts.toml 的 pull-only 限制，因此不自动导入该文件。镜像站可解析未固定 digest 的标签并看到仓库路径；只应使用管理员明确信任的来源。原有镜像引用、digest、凭据隔离、TLS 校验和上游重定向限制保持不变。操作与回滚见 [部署指南](DEPLOYMENT.zh-CN.md#13-下载受限环境)。

回归覆盖 TOML scope/order/path/hash、每个 authority 的显式 HTTPS 设置、不安全 URI 拒绝与错误脱敏，以及 create→tar config copy→start 顺序、无 host bind、配置 hash/argv。节点上的单次镜像范围测速不能代替完整 manifest/blob 拉取或私有认证验收。

## 接口与默认值

| 配置或接口 | 作用 |
|---|---|
| `gitsrc.Options.Logf` / `StallTimeout` | 阶段回调与 Git 网络停滞阈值 |
| `build.Config.CloneStallTimeout` | 集成调用可设置 clone 停滞阈值 |
| `build.Config.BuildConcurrency` | 节点全局构建并发 |
| `--build-concurrency` / `BERTH_BUILD_CONCURRENCY` | 运维入口，显式 flag 优先；默认 1，范围 1–64 |
| `__berth-plan-worker` | 内部规划子进程入口，不是公开 API |
| `BERTH_GITHUB_RELEASE_MIRROR` | 操作员设置的固定公开 mise 资产镜像 |
| Docker `RegistryConfig.Mirrors` | 管理员 Docker Hub mirrors，继承给 BuildKit |
| `BERTH_BUILDKIT_GHCR_MIRRORS` | agent 进程的受信 GHCR mirrors，逗号分隔 HTTPS URL；不读取租户变量 |

构建变更不需要新增 core/proto 或公开 HTTP API。其他超时保持内部默认，避免增加没有实际运维需求的调参入口。

| 阶段 | 停滞/总预算 | 日志间隔 |
|---|---|---|
| Git clone | 连续无网络数据 2 分钟；已有总预算继续生效 | 等待 20 秒，sideband 每阶段约 1 秒 |
| mise 准备 | 下载停滞 60 秒；准备总计 5 分钟 | 下载 5 秒 |
| Railpack 规划 | 总计 5 分钟 | 等待 10 秒 |
| build slot / mise gate / org ensure 锁 | 等待可取消并受上层 context 限制 | 15 秒 |
| BuildKit 镜像拉取 | 观察到字节后停滞 2 分钟；总计 10 分钟 | 5 秒；阶段变化/终态立即 |
| BuildKit 连接 | 总计 60 秒 | 阶段与等待通知 |

## 部署日志示例

以下仅说明日志格式，耗时、速度、地址与文件数均为示例，不是生产验收记录。

### 首次下载 mise

```text
==> cloning https://github.com/example/app (ref "main")
git: fetching ref "main" (depth 1, with token) (0s elapsed)
git: resolving github.com
git: connecting to 140.82.112.4:443
git: remote answered info/refs: 200 (120ms)
git: downloaded 12.3 MiB in 4.1s
git: checked tree (82 files, 1.8 MiB)
git: checking out (4.2s elapsed)
==> cloning ... completed in 4.3s
==> railpack: preparing mise 2026.10.14
mise: using the public release mirror configured by BERTH_GITHUB_RELEASE_MIRROR
mise: download size 49.8 MiB
mise: downloaded 12.1 / 49.8 MiB (2478.1 KiB/s)
==> railpack: preparing mise 2026.10.14 completed in 20.4s
==> generating build plan (detecting the app and resolving tool versions)
... generating build plan (...) still running (10s elapsed; waiting for output)
==> generating build plan (...) completed in 12.2s
```

### clone 中途静默

```text
git: remote answered git-upload-pack: 200 (94ms)
git: still cloning: 12.3 MiB so far, last data 20s ago (fetching ref "main" ...)
git: still cloning: 12.3 MiB so far, last data 40s ago (fetching ref "main" ...)
...
error: cloning ... failed after 2m5s: gitsrc: fetching ref "main" ... failed after 2m5s (clone timeout 10m0s): gitsrc: no data from the remote for 2m0s (network stalled or remote unreachable): git remote stalled
```

### 已验证缓存与 BuildKit 下载

```text
mise: using the verified cached binary
==> railpack: preparing mise 2026.10.14 completed in 20ms
==> generating build plan (...) completed in 1.2s
==> pulling buildkitd image moby/buildkit:v0.34.1-rootless@sha256:...
buildkitd image: 24.0/85.0 MiB, 2048.0 KiB/s, 2/5 layers complete; abc... Downloading 12.0/40.0 MiB; ...
buildkitd: using administrator-configured registry mirrors
==> connecting to buildkitd
==> connecting to buildkitd completed in 800ms
==> building and exporting image
[BuildKit 的 frontend/base image/step progress 经 lineWriter 输出]
```

## 验证状态与发布验收

已通过本地 focused race：`./internal/gitsrc`、`./internal/agent/build`、`./cmd/berth-agent`。最终版本解析与插件缓存安全修复后，build 包 `-race -count=1` 再次通过（3.864s）。Linux amd64 agent 交叉编译通过；局部测试不依赖真实 mise 下载。

Linux 隔离环境全仓 `go test -race -p=1 -count=1 ./...` 通过：63 个包通过、6 个包无测试，1,711 项测试及子测试通过、19 项既有可选集成跳过，无失败或竞态。全仓快照之后的最终 Docker 进度兼容修正另做 build 包 race 回归，133 项测试及子测试通过，无跳过、失败或竞态。

实际节点已验证 Git 阶段、mise 校验缓存、Railpack 子进程规划、rootless BuildKit 拉取及正常 fallback、标准镜像真实字节/速率输出和主动取消。公共镜像源在该次采样约 140–300 KiB/s，不能承诺永久速度；Docker Hub mirrors 不覆盖 GHCR。两台节点另外配置了 Docker 29 的 GHCR pull-only hosts.toml，官方解析与 NJU manifest 读取通过只读 resolver 验证。独立 BuildKit 需显式设置上文的新 GHCR 配置，不能把 Docker 的历史验证当作该入口的验收。完整项目构建尚未完成，不把源码测试等同端到端验收；Docker 故障后的 job 资源释放限制按 R2 跟踪。

### 后续 GHCR 配置与前端启动回归（尚未部署）

节点 `worker-node-2` 的 demo-docs 日志显示：Railpack frontend 的 8.91 MB 层下载耗时 613 秒，下载和解压完成后返回 `failed to solve: exit code: 1`。经授权只读检查节点日志，2026-10-27 13:24:40（北京时间）的底层错误为 `error setting cgroup config for procHooks process: bpf_prog_query(BPF_CGROUP_DEVICE) failed: bpf: operation not permitted`。节点内核为 `6.8.0-101-generic`；[Linux 6.8 的 BPF_PROG_QUERY 实现](https://github.com/torvalds/linux/blob/v6.8/kernel/bpf/syscall.c#L3795-L3799) 明确要求 `CAP_NET_ADMIN`，现有 standard daemon 只添加 `SYS_ADMIN`，不能满足该查询。此次前端退出由这个权限错误触发，下载缓慢另由 GHCR 配置处理。

standard daemon 现在同时添加 `SYS_ADMIN` 与 `NET_ADMIN`，仍使用组织专属 bridge、私有 cgroup namespace、原有资源限制和设备过滤；不启用 privileged、host network 或 host bind。rootless daemon 和应用容器的权限保持原样。runtime spec 变化会使旧 daemon 在空闲时重建，缓存卷保留，活跃构建不被中断。该修改尚未部署到华为云节点。

新增的 GHCR 配置通过 resolver、来源隔离、HTTPS 校验、配置更新和空闲重建测试；runtime 迁移覆盖缺失、旧版和当前配置，以及空闲/活跃状态、缓存保留。构建包与 agent 的 `go test -race`、`go vet` 通过。`TestRailpackFrontendStandardGateway` 用明确的 standard 模式、固定 frontend digest 和同样的嵌套 gateway 调用读取无效计划，验证前端能启动并返回预期解析错误；修改后的本地 Docker 实测通过（9.33 秒），并检查实际 daemon 的 effective/bounding capabilities、私有 namespace、无 privileged/host bind/公开端口。这个用例不依赖 mise、语言工具或应用基础镜像下载，也不代表 Huawei 节点已通过。

`TestRailpackNodeBuildStandard` 在修改后的本地 Linux arm64 Docker 环境通过（57.76 秒）：规划、standard BuildKit、Node 构建、镜像导出/加载、secret 不进入镜像、组织标签及启动后的 HTTP 响应均有断言。实际 RUN 进程同时检查 effective/bounding capabilities 均不含 `SYS_ADMIN`、`NET_ADMIN`。本地内核与节点的 Linux 6.8 不同，本地成功不能代替 Huawei amd64 部署后的验收；新镜像配置的真实节点吞吐也仍待验证。

BuildKit v0.34.1 将 gateway frontend 的 stderr 写入 daemon 日志，未必出现在 SolveStatus 构建进度中。遇到只有 `exit code: 1` 的失败，节点管理员应按失败时间检查对应 `berth-buildkit-<orgid>` 的 Docker 日志；不要把整段 daemon 日志直接发送到某次租户构建中，因为同组织其他构建可能包含不属于本次脱敏范围的变量。线上 demo-docs 成功构建仍待验证。

## 部署过程页签

新部署、回滚和重新部署的 POST 返回摘要不再伪装成带空 events 的完整详情缓存。SSE 每次接通（包括重连）补取持久化事件快照，从而恢复连接前及断线期间的事件；事件去重逻辑保留。无事件与详情请求失败分别显示明确的空态和可重试错误。

新增端到端测试先在旧实现复现首次历史事件缺失与重连缺口，再在修复后通过。六条浏览器回归涵盖首次部署、重连不重复、空态、错误重试及现有部署日志操作；类型检查、生产构建与 360px 宽度检查通过。
