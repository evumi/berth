# Worker 实际节点 benchmark

> 历史记录：这是本地 SQLite Worker 模式移除前的测量。该模式和下文引用的 `worker_density_docker_test.go`、`worker_replacement_audit_docker_test.go` 已删除；现在的 Worker 没有卷，可按服务设置运行多个副本。数据仅供参考。

2026-10-27 在两台已有业务负载的华为云节点上实测。两台都是 x86_64、2 vCPU；系统可见内存分别为 3.45 / 3.32 GiB，无 swap。Docker 29.1.3，gVisor `release-20261019.0`，Bun 1.3.14。测试使用当前源码生成的固定 Worker fixture 和文档 SDK，没有升级线上 panel / agent。

## 测量方式

- 每个独立项目一个 Bun 容器、一个命名卷，128 MiB 内存、250m CPU、128 PID、非 root、cap-drop ALL、no-new-privileges、runsc。端口只发布到 loopback。
- 每节点测试 1 / 4 个项目，节点总并发 1 / 8 / 32 / 64；另测 8 个项目、节点总并发 32。不是“每项目 32 并发”。
- 每组合至少 20 秒且每项目至少 1,000 次请求。实际时长见原始数据，低并发写入可能超过 20 秒。每组合使用新卷，初始化不计入请求延迟。
- `hello` 为 JSON 响应；稳态 `documents` 每次 HTTP 请求执行一次文档 `$inc` 和一次独立 receipt insert，使用本地 `bun:sqlite` WAL/FULL，并包含 2 ms 异步交错等待。两次 FULL 写入各自提交，不是一个跨语句事务，不代表完整业务事务或断电原子性。本轮未通过 HTTP 访问 libSQL。
- 本机 Go 程序产生闭环 HTTP 负载，无应用重试；统计全部请求延迟、错误与成功请求/实际秒数。项目身份、请求独立 state、counter 和 receipt 数量均有断言。
- 两节点按同一开始时间启动负载。仅相同组合的测量时间窗交集/较长时间窗达到 90% 时报告两个独立负载的吞吐之和；本次全部组合达到条件。不平均或相加 P95/P99。
- 测试容器直接通过 Docker 启动，未经过线上 panel 调度、配额准入或完整部署流程；请求不经过 Traefik、TLS、mesh。发生器与现有服务共享节点 CPU。这是当前机器上的运行时实测，不是公网端到端容量或极限容量保证。

## 结果

36 个稳态组合共 **1,036,672 次请求，零错误**，其中 139,533 次文档写请求。最多同时运行两节点合计 16 个独立项目，未发生项目/请求 state 串扰或计数丢失。

下表的项目数、并发数都为**每节点**；合计吞吐对应两个节点同时承载独立项目。

| 负载 | 每节点项目 / 总并发 | 节点 1 RPS | 节点 2 RPS | 合计 RPS | 节点 1 / 2 P95 ms |
| --- | --- | ---: | ---: | ---: | --- |
| JSON HTTP | 1 / 8 | 1,318.8 | 1,413.7 | 2,732.5 | 73.0 / 72.6 |
| JSON HTTP | 4 / 32 | 4,137.8 | 4,843.4 | 8,981.2 | 25.0 / 23.1 |
| JSON HTTP | 4 / 64 | 4,139.6 | 5,901.9 | 10,041.5 | 42.8 / 32.2 |
| JSON HTTP | 8 / 32 | 3,009.3 | 4,192.9 | 7,202.2 | 26.8 / 15.9 |
| SQLite 文档写入 | 1 / 8 | 185.0 | 226.6 | 411.6 | 72.2 / 56.4 |
| SQLite 文档写入 | 4 / 32 | 667.4 | 639.5 | 1,306.9 | 84.8 / 84.6 |
| SQLite 文档写入 | 4 / 64 | 693.2 | 707.9 | 1,401.1 | 144.5 / 135.0 |
| SQLite 文档写入 | 8 / 32 | 665.0 | 635.5 | 1,300.5 | 114.1 / 114.8 |

本次从每节点 4 项目增加到 8 项目，没有提升总吞吐；SQLite 写入的尾延迟还上升了。单项目 250m CPU 档也不能靠无限增加并发提升吞吐：节点 1 的文档写入从 32 到 64 并发仅由约 208 增至 216 RPS，P95 却从 204 增至 420 ms。项目数量、请求并发和 CPU 配额是不同的容量维度。

每容器健康检查通过后的空载 cgroup 内存约 **22.4–23.5 MiB**，稳态负载采样峰值约 **26.8–58.4 MiB**，包含文件缓存；这不是只统计 JS heap。文件缓存可能由首次使用进程承担，不能把暖缓存下的单容器占用直接乘成冷机器容量。空载 CPU 只采样启动后的短窗口，不代表长期闲置成本。镜像已存在时，从 ContainerStart 到健康检查通过约 **0.56–0.85 秒**，不包含构建、拉取和平台发布阶段。

测试期间节点 1 / 2 最低可用内存约 **1.43 / 1.77 GiB**，面板采样均返回 HTTP 200，已有容器 ID 未变化。CPU 均值使用每容器实际采样窗口，内存峰值是采样值，不能将多个实例各自的最高点当作同一时刻的宿主峰值。

## 停止和同卷替换

这是单独的故障注入场景：每节点 6,000 次请求、32 闭环并发，经本机测试代理访问容器，期间发送 SIGTERM、等待旧容器退出，再启动挂载同一卷的新容器。成功路径包含 20 ms `Bun.sleep` 和两次独立 FULL 写入；每次失败后等待 10 ms 再发一个新 ID，不是重试同一请求。

- 节点 1：3,099 次成功、2,901 次 HTTP 503；成功写入缺失 0，未确认写入 0，切换后记录到 2,994 次成功响应。
- 节点 2：3,361 次成功、2,639 次 HTTP 503；成功写入缺失 0，未确认写入 0，切换后记录到 3,262 次成功响应。
- 两节点 onStop 执行时活跃处理器均为 0；两节点共 6,460 次已确认写入均保留。

完整替换测量窗口分别为 **17.272 / 15.065 秒**，503 请求占比分别为 **48.35% / 43.98%**。`successHook` 只观察客户端收到成功响应时的 `promoted` 标志，没有容器身份；“切换后成功响应”不能精确归因于新容器处理。

**503 不等于 SQLite 或 libSQL 错误。** 测试的本地 `ReverseProxy.ErrorHandler` 会将转发/拨号失败映射为 503，Worker runner 的停机接入 gate 也会返回 503。负载发生器只按状态码计数并丢弃错误响应 body，现有数据无法拆分两种来源。代理直到新容器健康检查通过才切换目标，此前仍指向旧后端。失败与成功路径的耗时和发新请求节奏不同，因此 **503 请求占比不是稳态错误率、服务可用率或停机时间占比**。

`stop_ms + replacement_start_ms` 约为 **1.029 / 0.886 秒**，只是停止和“ContainerStart 到健康”的两个计时片段之和。中间还有人为 100 ms 等待，以及未计入的 ContainerCreate、代理切换等过程；旧后端指向也影响请求结果，**不能把这两个片段之和称为完整服务不可用时长**。

替换场景的 503 计数与稳态 **36 组、1,036,672 次请求、零错误** 分开解读。测试只验证此次优雅停机与同卷重建的已确认写入保留，不证明零停机、SIGKILL/断电恢复或跨节点复制。源码证据见 `internal/agent/build/worker_density_docker_test.go` 的替换代理、切换流程与 `loadWorkerRequests`。

## 本轮没有测量 libSQL 内网性能

服务器测试中的数据库是**容器内本地 `bun:sqlite`**，没有 HTTP libSQL 网络请求。HTTP libSQL 即使走内网，仍包含网络往返、协议编码、服务端进程处理与数据库提交开销；本轮没有测量这些成本，不能用上述 503 数量、延迟或替换计时判断 libSQL 内网性能好坏。需用同资源配置、查询和持久性条件单独测试该链路。

## 复现与边界

测试实现在 `internal/agent/build/worker_density_docker_test.go`。先用 `TestWorkerBenchExport` 导出可信 fixture context，在目标架构构建固定镜像，再用预建镜像运行该测试：

```sh
BERTH_TEST_WORKER_BENCH=1 \
BERTH_TEST_WORKER_IMAGE=berth-worker-bench:<unique-tag> \
BERTH_TEST_WORKER_RUNTIME=runsc \
BERTH_TEST_WORKER_COUNTS=1,4 \
BERTH_TEST_WORKER_CONCURRENCY=1,8,32,64 \
BERTH_TEST_WORKER_WORKLOADS=hello,documents \
BERTH_TEST_WORKER_DURATION=20s \
BERTH_TEST_WORKER_REPORT=/absolute/path/results.json \
./worker-bench-linux-amd64 -test.run '^TestWorkerConcurrentDensity$' -test.v -test.timeout 25m
```

`BERTH_TEST_WORKER_RUN_ID` 可指定独立的 16/32 位十六进制 ID；未指定时随机生成。清理只匹配该 run 的 `berth-worker-bench-run` 标签。`BERTH_TEST_WORKER_SKIP_REPLACEMENT=1` 仅运行稳态矩阵。外层 runner 记录主机可用内存与面板健康，达到预设条件则终止并清理本次测试对象。实际测试结束后，已确认各 run 的容器、卷、网络均无残留，测试镜像和上传目录已删除。

测试只覆盖当前 fixture、资源配额、这两台共享机器和这一组短时窗口。大依赖、复杂 SQL、无索引扫描、CPU 密集计算、业务外部 API、持续数小时压力和公网入口需要按实际应用再测。一个环境仍只支持一个实例；分布到两节点的是不同项目/环境，不是同一 SQLite 数据库的多副本。

文档 SDK 与 raw SQL 的独立微基准见 [SDK benchmark](../sdk/js-berth/bench/README.md)。它使用不同的机器、网络与持久性矩阵，不能替代本页 HTTP 容量数据。

## 503 机制复核：本地补测（18:14，北京时间）

为查清错误来源，新增固定到达速率的隔离测试：macOS / OrbStack Docker 29.4.0 / runc；每容器仍为 128 MiB / 250m CPU。每轮 8 秒、50 请求/秒、共 400 次 POST，无重试，无人为 stop/start 等待，处理器保留 20 ms 等待和两次独立 FULL 写入。保留逐请求时间戳、代理错误正文、旧/新后端标记、完整 Docker 阶段时间。

**这是本地机制验证，不是华为节点复测，也不是线上部署性能改善前后的对比。**

| 场景 | 成功 / 尝试 | 代理 503 | Bun 503 | 停止开始到代理切换 | 首次失败至持续恢复的到达采样跨度 |
| --- | ---: | ---: | ---: | ---: | ---: |
| control | 400 / 400 | 0 | 0 | 未替换 | 无失败 |
| replace-1 | 377 / 400 | 22 | 1 | 489.3 ms | 460.0 ms |
| replace-2 | 381 / 400 | 18 | 1 | 399.5 ms | 400.5 ms |
| replace-3 | 381 / 400 | 18 | 1 | 409.9 ms | 380.9 ms |

三轮替换共 61 次 503：58 次来自代理到旧容器的 EOF / connection refused，3 次来自旧 Bun 返回 Service Unavailable。控制轮 400/400 成功。所有 1,539 次已确认写入均保留，未确认写入为 0；三个 onStop 的 active 都为 0。发生器无丢弃，最大调度延迟 8.86 ms。成功响应 P95 34.3–46.2 ms，错误响应 P95 1.5–2.9 ms，印证错误快速返回会使闭环错误请求计数偏高。

“首次失败至持续恢复”按请求开始时间计算，恢复后继续观察超过 5 秒；采样间隔名义 20 ms，边界附近请求可重叠，也可能有在途成功，**不能把它当作精确、连续的不可用时长**。固定速率下三轮错误占比 4.75%–5.75% 也仅对应本轮 8 秒窗口；不能与华为原始闭环的 43.98%–48.35% 直接比较，更不能声称生产错误率已经降低。

### 对实际发布方案的结论

当前 Worker 的根因是单实例 recreate 发布：旧实例退出之后新实例才启动。同机 loopback 尚且会出现连接拒绝，走内网不能消除这段没有接收者的时间。本地 SQLite 仍没有经过 HTTP libSQL。

实际 panel 还会先撤下旧路由并等待入口确认，再停止/创建/启动/健康检查，最后发布新路由；这些步骤未包含在本次 Docker 代理测试中。原华为数据没有逐请求时间和来源，无法追溯出准确的线上不可用窗口。现有模式下 libSQL Worker 也被固定为 stateful / recreate / 单副本，因此仅切换数据库驱动不会自动消除发布中断。

改进方向：本地 SQLite 保持单写者，先把可提前的准备工作放到停止之前，并验证真实入口的发布窗口；如要求发布期间持续接收请求，需独立的项目级内网 libSQL，让旧、新函数容器能短暂并存，再做新实例健康后切路由、旧实例排空。还需要明确 onStart / onStop、后台任务和迁移的双实例语义，不能直接解除副本限制。

复核代码：`internal/agent/build/worker_replacement_audit_docker_test.go`。使用 `TestWorkerBenchExport` 生成 density fixture 镜像后，设置 `BERTH_TEST_WORKER_REPLACEMENT_AUDIT=1`、`BERTH_TEST_WORKER_IMAGE`、`BERTH_TEST_WORKER_REPORT`，运行 `go test -race -tags docker ./internal/agent/build -run '^TestWorkerReplacementAudit$' -count=1 -v`。本轮 race 检查通过。原始证据：`worker-replacement-audit-local.json`；旧华为 JSON 未改动。
