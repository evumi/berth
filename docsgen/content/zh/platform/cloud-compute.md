---
nav: 云算力
summary: 自己的服务器不够用时，自动去云厂商开一台，用完自动删掉。怎么接入云厂商、怎么控制花费、怎么开得更快
---
# 云算力

自己的服务器忙不过来时，Berth 可以自动去云厂商开一台机器，用完再自动删掉。平时不开机，就不花钱。

适合这些情况：

- 偶尔需要构建镜像，不想一直养一台大机器
- 跑 [GitHub Actions](/docs/platform/github-runners)，尤其是要用 Docker 的测试
- 访问量突然变大，需要临时多跑几个副本

不适合放数据库，或者任何要长期保存数据的服务。这类服务不会被放到临时机器上。

```diagram:sequence
title: 什么时候开机，什么时候删
actors: 任务 | Berth 面板 | 你的服务器 | 云厂商
任务 -> Berth 面板: 要构建一个镜像
Berth 面板 -> 你的服务器: 有空吗？
你的服务器 --> Berth 面板: 都满了
Berth 面板 -> 云厂商: 开一台机器
云厂商 --> Berth 面板: 准备好了
Berth 面板 -> 云厂商: 在新机器上运行任务
Berth 面板 -> 云厂商: 空闲一段时间后删掉
note: 你的服务器有空时，不会去云厂商开机
```

支持 Google Cloud、Vultr、AWS、Hetzner 和 Oracle Cloud。

## 开始使用 {#console}

需要平台管理员操作，都在**设置 → 云算力**里。

### 1. 添加云厂商

在**云厂商凭据**里点**添加云厂商**，按[下面的格式](#providers)填凭据，保存后点**校验连通性**。

顺便设好两个上限，防止意外花钱：

- **最大实例上限**：同时最多开几台，不填是 10 台
- **每小时最多创建**：不填是 30 台

### 2. 新建机器池

机器池就是“要开什么样的机器”。在**弹性机器池**里点**新建机器池**，主要选这几项：

| 选项 | 怎么选 |
|---|---|
| 引导模式 | 构建镜像和跑服务，选 **Berth 弹性节点**。跑要用 Docker 的 GitHub Actions，选**独立 GitHub Runner VM** |
| 区域、规格 | 点**拉取云端区域与规格**，从列表里选 |
| Spot | 便宜，但云厂商可能随时收回。构建和测试可以用 |
| 最大实例数 | 这个池最多同时开几台，默认 5 台 |

### 3. 试一下

点**手动开一台**，到**云主机实例**里看状态变成“就绪”，然后点**销毁**。这一步会产生一点费用。

之后就不用管了，需要时会自动开机。

## 控制花费 {#guardrails}

**发现费用不对，马上停**：打开**全局熔断开关**。

- **暂停云扩容**：不再开新机器，已经开的继续跑完。
- **暂停并立即销毁全部云机器**：全部删掉。你自己的服务器不受影响。

```bash
berth cloud kill-switch-set --paused=true --reason "排查账单"
```

平时还有这些保护：

- 每台机器最多运行 6 小时，可以改。到时间会先停止接新任务，再删除。
- 开机超过 10 分钟还没准备好，就当作失败，删掉重来。
- 定期和云厂商核对，发现没人管的机器会自动清理。
- 连续 3 次开机失败，会发[通知](/docs/platform/notifications)给平台管理员。

## 什么时候删机器 {#lifecycle}

| 云厂商怎么计费 | 什么时候删 |
|---|---|
| 按秒（Google Cloud、AWS、Oracle Cloud） | 空闲 5 分钟后删，可以改 |
| 按小时（Vultr、Hetzner） | 反正一小时的钱已经付了，可以留着给下一个任务用，到下一个小时前 5 分钟再删 |

只有“独立 GitHub Runner VM”可以这样留着用，需要把**安全复用策略**选为 `same_org_hourly`。只有同一个组织的私有仓库能复用，PR 触发的任务不能。每次用完会清空工作目录和全部 Docker 容器。默认是用完就删。

不想等开机，可以把机器池的**最小实例数**设成 1，一直留一台。这台会一直计费，而且只支持 Berth 弹性节点。

## 开得更快 {#golden-images}

第一次开机要现场安装软件，大约需要 80–150 秒。提前做好一个装好软件的镜像，可以缩短到 20–30 秒：

1. 在云厂商开一台 Ubuntu 24.04，把 Berth 仓库下载到上面。
2. 运行下面对应的脚本。
3. 关机，用这台机器创建镜像或快照。
4. 把镜像的 ID 填到机器池的**黄金镜像**里，比如 Vultr 填 `snapshot:<uuid>`，AWS 填 `ami-...`。

```bash
# Berth 弹性节点
sudo bash scripts/golden-image/prepare-berth-node.sh

# 独立 GitHub Runner VM
sudo bash scripts/golden-image/prepare-standalone-runner.sh
```

x86 和 ARM 要分别做。

## 各个云厂商怎么填 {#providers}

凭据加密保存，之后只能看到末 4 位。

:::tabs 选择云厂商
### Google Cloud

按秒计费。服务账号需要 `roles/compute.instanceAdmin.v1` 和 `roles/iam.serviceAccountUser` 两个角色。

凭据：

```json
{
  "type": "service_account",
  "project_id": "my-gcp-project",
  "client_email": "berth-compute@my-gcp-project.iam.gserviceaccount.com",
  "private_key": "-----BEGIN PRIVATE KEY-----\n...\n-----END PRIVATE KEY-----\n"
}
```

配置：

```json
{
  "project_id": "my-gcp-project",
  "default_zone": "us-central1-a",
  "network": "global/networks/default",
  "subnetwork": "",
  "disk_size_gb": 50,
  "service_account": ""
}
```

常用规格：`e2-standard-4`。

### Vultr

按小时计费。

凭据：

```json
{
  "api_key": "YOUR_VULTR_API_KEY"
}
```

配置：

```json
{
  "sshkey_id": [],
  "firewall_group_id": "",
  "attach_vpc": [],
  "vpc_id": "",
  "enable_ipv6": false,
  "backups": "disabled"
}
```

面板的 7001 端口只对 Vultr 内网开放时，把 VPC 的 ID 填到 `attach_vpc`。

### AWS

按秒计费。

凭据：

```json
{
  "access_key_id": "AKIA...",
  "secret_access_key": "..."
}
```

配置：

```json
{
  "region": "us-east-1",
  "default_ami": "ami-xxxxxxxx",
  "subnet_id": "subnet-xxxxxxxx",
  "security_group_ids": ["sg-xxxxxxxx"],
  "key_name": ""
}
```

常用规格：`c7g.large`（ARM，架构选 `arm64`）。

### Hetzner

按小时计费。

凭据：

```json
{
  "api_token": "YOUR_HETZNER_CLOUD_API_TOKEN"
}
```

配置：

```json
{
  "ssh_keys": [],
  "firewalls": [],
  "networks": [],
  "default_image": "ubuntu-24.04"
}
```

常用规格：`cax21`（ARM，架构选 `arm64`），区域 `fsn1`。

### Oracle Cloud

按秒计费。

凭据：

```json
{
  "tenancy_ocid": "ocid1.tenancy.oc1...",
  "user_ocid": "ocid1.user.oc1...",
  "fingerprint": "aa:bb:cc:...",
  "private_key": "-----BEGIN PRIVATE KEY-----\n...\n-----END PRIVATE KEY-----\n"
}
```

配置：

```json
{
  "region": "us-ashburn-1",
  "compartment_ocid": "ocid1.compartment.oc1...",
  "subnet_ocid": "ocid1.subnet.oc1...",
  "availability_domain": "xxxx:US-ASHBURN-AD-1",
  "default_image_ocid": "ocid1.image.oc1..."
}
```

免费额度里的 ARM 规格是 `VM.Standard.A1.Flex`。CPU 和内存在机器池的配置里写，比如 `{"ocpus": 4, "memory_gb": 24}`。
:::

## 常见问题 {#troubleshooting}

| 现象 | 怎么办 |
|---|---|
| 一直没有开机 | 看熔断开关有没有打开，两个上限有没有到 |
| 开机了但一直不就绪 | 确认机器能访问面板的 HTTPS 地址。Berth 弹性节点还要能访问面板的 7001 端口 |
| 提示规格或区域不存在 | 重新拉取云端目录再选。ARM 规格要把架构选成 `arm64` |
| 自己的服务器明明有空，还是开了云机器 | 任务可能需要不同的 CPU 架构，或者需要完整的 Docker |

## 命令行 {#cli}

```bash
berth cloud provider-create --name my-vultr --kind vultr --credentials-file ./vultr.json
berth cloud provider-validate --provider cpr_example
berth cloud provider-instance-types --provider cpr_example --region nrt

berth cloud pool-list
berth cloud machine-provision --pool-id mpl_example
berth cloud machine-list
berth cloud machine-delete --machine mch_example
```

用文件传凭据，密钥就不会留在命令历史里。全部命令见[命令参考](/docs/commands/cloud-provider-create)。

## 参考：两种机器的区别 {#modes}

```diagram:cloud-lifecycle-arch
berth-panel（云厂商凭据 · 机器池 · Reconciler · 零密钥 HTTPS 引导）
  ├── mTLS gRPC :7001 / 私网 VPC ──▶ berth_node（ephemeral: true，gVisor runsc，Builder / Worker / Runner / Sandbox）
  └── 仅 HTTPS 引导与轮询       ──▶ standalone_runner（不入私网，原生 Docker / Compose / Testcontainers，整点复用或用完即毁）
```

| | Berth 弹性节点 | 独立 GitHub Runner VM |
|---|---|---|
| 命令行里的名字 | `berth_node` | `standalone_runner` |
| 用来做什么 | 构建、无状态服务、沙箱、不用 Docker 的 Actions | 需要完整 Docker 的 Actions |
| 和你的服务器连通吗 | 加入 Berth 内网 | 不加入，只通过 HTTPS 和面板通信 |
| 怎么隔离 | 每个容器用 gVisor 隔离 | 一个任务独占一台机器 |

临时机器永远不会成为访问入口，也不会运行带数据卷的服务。交给云厂商的开机脚本里只有一个很快失效的一次性令牌，没有长期密钥。
