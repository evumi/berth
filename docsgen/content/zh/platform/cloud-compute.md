---
nav: 云算力与弹性机器
summary: 面向 GCP、Vultr、AWS、Hetzner 与 OCI 的统一多云开关机引擎，涵盖成本优先调度、黄金镜像、暖机池与全局熔断开关
---
# 云算力与弹性机器

Berth 内置统一的多云虚拟机生命周期引擎（`cloud_providers`、`machine_pools`、`machines`、`machine_leases`），用同一套能力为镜像构建、无状态服务、沙箱与 [GitHub Actions 自托管 Runner](/docs/platform/github-runners) 按需开机和自动回收。系统始终优先使用自有免费静态节点（`cost_tier: 0`），仅在静态节点满载或作业需要独立虚拟机时才向云厂商弹性扩容。

## 控制台入口与分 Tab 结构 {#console}

平台管理员在左侧菜单 **设置 → 云算力**（`/o/<org>/settings/cloud`）中统一管理，页面与「平台」设置一样按功能拆分为 4 个 Tab：

```diagram:cloud-compute-console
设置 -> 云算力 (/o/<org>/settings/cloud)
[ 云厂商凭据 | 弹性机器池 | 云主机实例 | 全局熔断开关 ]
- 云厂商凭据：GCP / Vultr / AWS / Hetzner / OCI 加密凭据（仅显末 4 位）与限流上限
- 弹性机器池：berth_node / standalone_runner、Spot、计费粒度与复用策略
- 云主机实例：开机引导、整点复用作业数、排空（Drain）与销毁
- 全局熔断开关：一键暂停新开机，或暂停并销毁全部活跃云机器
```

- **云厂商凭据**（`?section=providers`）：通过面板密钥盒加密保存多云凭据（保存后仅显示末 4 位）、一键校验云端连通性，并配置单云账号并发上限（`max_instances`）与每小时最多创建数（`max_creates_per_hour`）。
- **弹性机器池**（`?section=pools`）：定义可复用的机器池模板（引导模式、区域、架构、规格、Spot 抢占式、计费粒度与复用策略）。在新建/编辑弹窗中可点击**拉取云端区域与规格**直接读取云 API 实时目录。
- **云主机实例**（`?section=machines`）：实时查看每台云机器的创建、引导、租约活跃、整点复用作业数和预计回收时间，支持手动排空（Drain）与立即销毁。
- **全局熔断开关**（`?section=killSwitch`）：一键暂停所有云上新开机器，或暂停并异步销毁全部活跃弹性云机器（不影响静态自有节点）。当熔断开启时，其他云算力 Tab 顶部也会持续显示醒目的红色提示条。

## 支持的云厂商 {#providers}

所有云驱动共用统一接口（`Validate`、`Create`、`Get`、`Delete`、`ListManaged`、`ListRegions`、`ListInstanceTypes`），并为每台创建的虚拟机自动打上 `berth-managed` 与 `berth-panel:<panel-id>` 标签，方便后台对账与零泄漏回收。

:::tabs 云厂商配置示例
### Google Cloud (GCE)

`kind: "gcp"` — 按秒计费，支持 Spot 抢占式实例。请为服务账号授予 `roles/compute.instanceAdmin.v1` 和 `roles/iam.serviceAccountUser` 角色。

```json
// 凭据 JSON（标准 GCP Service Account 密钥文件）
{
  "type": "service_account",
  "project_id": "my-gcp-project",
  "client_email": "berth-compute@my-gcp-project.iam.gserviceaccount.com",
  "private_key": "-----BEGIN PRIVATE KEY-----\n...\n-----END PRIVATE KEY-----\n"
}
```

```json
// 默认扩展配置 JSON
{
  "project_id": "my-gcp-project",
  "default_zone": "us-central1-a",
  "network": "global/networks/default",
  "subnetwork": "",
  "disk_size_gb": 50,
  "service_account": ""
}
```

推荐机器池参数：`instance_type: "e2-standard-4"`、`spot: true`、`billing_unit: "second"`、`reuse_policy: "ephemeral_vm"`。

### Vultr

`kind: "vultr"` — 按小时计费，支持自定义快照、挂载私网 VPC 与 `same_org_hourly` 整点复用。

```json
// 凭据 JSON
{
  "api_key": "YOUR_VULTR_API_KEY"
}
```

```json
// 默认扩展配置 JSON
{
  "sshkey_id": [],
  "firewall_group_id": "",
  "attach_vpc": [],
  "vpc_id": "",
  "enable_ipv6": false,
  "backups": "disabled"
}
```

若控制面板的 gRPC（`7001`）仅对 Vultr 私有 VPC 开放，将 VPC UUID 填入 `attach_vpc`（或 `vpc_id`）即可；引导脚本会自动读取 Vultr 元数据配置私网网卡并将私网 IP 传入 `--backend-ip`。独立 Runner 推荐搭配 `billing_unit: "hour"` 与 `reuse_policy: "same_org_hourly"`。

### AWS EC2

`kind: "aws"` — 按秒计费，支持 Spot 实例与 Graviton ARM64（`c7g.*`）。

```json
// 凭据 JSON
{
  "access_key_id": "AKIA...",
  "secret_access_key": "..."
}
```

```json
// 默认扩展配置 JSON
{
  "region": "us-east-1",
  "default_ami": "ami-xxxxxxxx",
  "subnet_id": "subnet-xxxxxxxx",
  "security_group_ids": ["sg-xxxxxxxx"],
  "key_name": ""
}
```

推荐机器池参数：`instance_type: "c7g.large"`、`arch: "arm64"`、`spot: true`、`billing_unit: "second"`、`reuse_policy: "ephemeral_vm"`。

### Hetzner Cloud

`kind: "hetzner"` — 按小时计费，高性价比 x86_64 与 Ampere ARM64（`cax*`）。

```json
// 凭据 JSON
{
  "api_token": "YOUR_HETZNER_CLOUD_API_TOKEN"
}
```

```json
// 默认扩展配置 JSON
{
  "ssh_keys": [],
  "firewalls": [],
  "networks": [],
  "default_image": "ubuntu-24.04"
}
```

推荐机器池参数：`region: "fsn1"`、`instance_type: "cax21"`、`arch: "arm64"`、`billing_unit: "hour"`、`reuse_policy: "same_org_hourly"`。

### Oracle Cloud (OCI)

`kind: "oci"` — 按秒计费，支持免费额度 Ampere ARM64（`VM.Standard.A1.Flex`）。

```json
// 凭据 JSON
{
  "tenancy_ocid": "ocid1.tenancy.oc1...",
  "user_ocid": "ocid1.user.oc1...",
  "fingerprint": "aa:bb:cc:...",
  "private_key": "-----BEGIN PRIVATE KEY-----\n...\n-----END PRIVATE KEY-----\n"
}
```

```json
// 默认扩展配置 JSON
{
  "region": "us-ashburn-1",
  "compartment_ocid": "ocid1.compartment.oc1...",
  "subnet_ocid": "ocid1.subnet.oc1...",
  "availability_domain": "xxxx:US-ASHBURN-AD-1",
  "default_image_ocid": "ocid1.image.oc1..."
}
```

可通过池级 `provider_config_json` 指定弹性规格，例如 `{"ocpus": 4, "memory_gb": 24}`。
:::

## 引导模式与计费感知生命周期 {#lifecycle}

每个弹性机器池需在两种引导模式中二选一，决定云机器是加入 Berth 集群还是保持在生产网之外：

```diagram:cloud-lifecycle-arch
berth-panel（云厂商凭据 · 机器池 · Reconciler · 零密钥 HTTPS 引导）
  ├── mTLS gRPC :7001 / 私网 VPC ──▶ berth_node（ephemeral: true，gVisor runsc，Builder / Worker / Runner / Sandbox）
  └── 仅 HTTPS 引导与轮询       ──▶ standalone_runner（不入私网，原生 Docker / Compose / Testcontainers，整点复用或用完即毁）
```

| 引导模式 | 网络与集群边界 | 适用负载与隔离 |
|---|---|---|
| `berth_node` | 加入 Berth 集群（`ephemeral: true`），禁止提升为 Ingress | 镜像构建、无状态服务、gVisor Runner 与沙箱；强制 `runsc` 隔离，禁止有状态卷与数据库 |
| `standalone_runner` | 永不接入生产私网，仅通过面板 HTTPS 引导与轮询通信 | 独立 GitHub Actions Runner 整机，提供原生 Docker / Compose / Testcontainers |

回收策略会按云厂商计费粒度自动适配：

- **按秒计费（`billing_unit: "second"`，如 GCP / AWS / OCI）**：所有租约释放并超过 `idle_ttl_seconds` 后立即销毁（`ephemeral_vm` 独立 Runner 在单次作业完成后直接销毁）。
- **按小时计费（`billing_unit: "hour"`，如 Vultr / Hetzner）**：当 `standalone_runner` 池启用 `reuse_policy: "same_org_hourly"` 时，机器会绑定到单个组织的私有非 Fork 仓库；每次作业结束后自动清空 `_work` 目录与全部 Docker 容器/卷，并在距离下一个计费整点前 5 分钟（或超过 `idle_ttl_seconds`）自动销毁，避免重复支付整点最低消费。
- **暖机池（`min_instances`）与存活容器保护**：配置 `min_instances > 0` 时，后台 Reconciler 会自动维持最小暖机数（熔断开启时自动暂停）；承载在线无状态容器的弹性 `berth_node` 不会被误判为空闲回收，触及 `max_lifetime_seconds` 时也会先优雅排空再销毁。
- **BuildKit 远程镜像层缓存**：落在 `ephemeral` 弹性构建机上的构建，在面板镜像仓库可用时会自动开启 BuildKit 远程层缓存（`type=registry,mode=max,ignore-error=true`），按 `(org_id, service_id, env_id, arch)` 严格隔离。

## 制作黄金镜像提速至 30 秒内 {#golden-images}

使用云厂商默认 Ubuntu 24.04 镜像冷启动时，首次开机需在线安装 Docker、gVisor 或 Runner（约 80–150 秒）。按云与架构提前制作一次黄金镜像并填入池的 `image_ref`，即可把冷启动压缩到约 20–30 秒：

```bash
# 用于 berth_node 池（预装 Docker + gVisor runsc + Berth 依赖）
sudo bash scripts/golden-image/prepare-berth-node.sh

# 用于 standalone_runner 池（预装 Docker + GitHub actions/runner）
sudo bash scripts/golden-image/prepare-standalone-runner.sh
```

脚本执行完毕后关闭模板机关机制作 GCE Image、Vultr Snapshot（`snapshot:<uuid>`）、AWS AMI（`ami-...`）、Hetzner Snapshot 或 OCI Custom Image 即可。

## 安全与成本护栏 {#guardrails}

- **零密钥 cloud-init**：传递给云厂商的 `user_data` 仅包含短时效、一次性的 `bootstrap_token`，虚拟机启动后再通过 HTTPS（`Cache-Control: no-store`）换取实际加入脚本或 JIT 配置；云元数据中不落任何长期令牌或私钥。
- **禁止有状态负载与入口漂移**：弹性节点禁止提升为 Ingress（返回 HTTP `422`）；带持久化卷、托管数据库或 DuckDB 的服务绝不会触发或调度到弹性云节点。
- **并发、速率与僵尸机上限**：单云凭据受 `max_instances` 和 `max_creates_per_hour` 限流；每台机器受 `boot_timeout_seconds` 和 `max_lifetime_seconds` 硬上限约束，后台 Reconciler 会定期与云端实例列表对账并清理孤儿机器。
- **全局熔断与运维告警**：可通过 **设置 → 云算力 → 全局熔断开关** 或 [cloud kill-switch-set](/docs/commands/cloud-kill-switch-set) 紧急止损。连续 3 次开机失败、孤儿实例自动清理及熔断强杀均会推送告警到平台管理员组织的通知渠道。

## CLI 命令参考 {#cli}

所有云算力操作均可通过 `berth` CLI 执行（需 `platform:admin` 权限）：

```bash
# 从文件读取凭据添加并校验云厂商（不进 shell 历史）
berth cloud provider-create --name vultr-nrt --kind vultr --credentials-file ./vultr.json
berth cloud provider-validate --provider cpr_example

# 查询云端实时区域与实例规格目录
berth cloud provider-regions --provider cpr_example
berth cloud provider-instance-types --provider cpr_example --region nrt

# 查看机器池、手动开一台验证、查看/排空/销毁实例
berth cloud pool-list
berth cloud machine-provision --pool-id mpl_example
berth cloud machine-list
berth cloud machine-drain --machine mch_example
berth cloud machine-delete --machine mch_example

# 全局熔断开关（暂停新开机，或暂停并销毁全部活跃云机器）
berth cloud kill-switch-set --paused true --reason "排查账单"
berth cloud kill-switch-set --paused true --terminate-all true
```

更多参数详见 [cloud provider-create](/docs/commands/cloud-provider-create)、[cloud provider-validate](/docs/commands/cloud-provider-validate)、[cloud pool-create](/docs/commands/cloud-pool-create)、[cloud machine-provision](/docs/commands/cloud-machine-provision)、[cloud machine-delete](/docs/commands/cloud-machine-delete) 与 [cloud kill-switch-set](/docs/commands/cloud-kill-switch-set)。
