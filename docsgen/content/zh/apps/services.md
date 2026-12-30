---
nav: 部署和管理服务
summary: 选对服务类型，推送代码自动部署，流量大时加副本，出问题时回滚，以及审批、备份、域名和端口
---
# 部署和管理服务

在 Berth 里，每个要运行的程序就是一个**服务**，比如一个网站、一个接口、一个后台任务。这一页按你想做的事来找。

| 你想做的事 | 看这里 |
|---|---|
| 不知道该建哪种服务 | [选择服务类型](#kinds) |
| 推送代码后自动更新 | [推送代码自动部署](#git) |
| 访问变多，机器忙不过来 | [增加副本](#scaling) |
| 让团队的内存配额放下更多服务 | [设置内存](#memory) |
| 新版本有问题 | [回滚和暂停](#rollback) |
| 上线前要有人同意 | [上线审批](#releases) |
| 限制同事能做什么 | [成员权限](#roles) |
| 从 CI 或其他系统部署 | [从外部触发部署](#ci-status) |
| 多个服务用同一个变量 | [共享变量](#variables-export) |
| 绑定域名和 HTTPS | [域名和证书](#dns) |
| 开放游戏、MQTT 这类端口 | [开放 TCP / UDP 端口](#public-ports) |
| 防止数据丢失 | [备份和恢复](#databases) |

还没部署过？先看[第一次部署](/docs/cli/first-deploy)。

## 选择服务类型 {#kinds}

| 你要运行的 | 类型 | 要注意什么 |
|---|---|---|
| 网站或 HTTP 接口 | `http`（默认） | 填写程序监听的端口 |
| gRPC 接口 | `grpc` | 必须填端口，程序要实现标准的 gRPC 健康检查 |
| 队列消费者、定时处理等没有网址的程序 | `background` | 端口填 `0`，不能绑定域名 |
| 只有 HTML、CSS、JS 文件 | `static` | 不运行容器，看[发布静态网站](/docs/apps/static-sites) |

Berth 用**健康检查**判断新版本能不能用。`http` 服务可以填一个检查地址，比如 `/healthz`；不填就只看端口能不能连上。检查没通过，新版本不会上线，旧版本继续运行。

改了类型或健康检查，要重新部署一次才生效。

gRPC 服务的域名不能开启访问保护、WAF 拦截或脚本，否则会返回 `EDGE_UNAVAILABLE`。

## 推送代码自动部署 {#git}

连接 Git 仓库后，推送到你选的分支就会部署到生产环境。项目开启 PR 预览后，每个 PR 还会有一个自己的网址，合并前就能打开看效果。

```diagram:sequence
title: 从开 PR 到上线
actors: 你 | Git 平台 | Berth 面板 | 你的服务器
你 -> Git 平台: 开一个 PR
Git 平台 -> Berth 面板: 通知有新代码
Berth 面板 -> 你的服务器: 部署一份预览
Berth 面板 --> Git 平台: 在 PR 里贴出预览网址
你 -> Git 平台: 合并到主分支
Git 平台 -> Berth 面板: 通知有新代码
Berth 面板 -> 你的服务器: 部署到生产环境
你的服务器 --> Berth 面板: 健康检查通过
Berth 面板 --> Git 平台: 标记部署成功
note: 别人从 fork 提的 PR 不会自动部署，要团队成员先同意
```

- **GitHub**：在控制台安装 GitHub App，然后直接选仓库。
- **GitLab 和 Gitea**：用访问令牌连接，自己搭建的也支持。命令行用 [git connect](/docs/commands/git-connect)。
- **想先跑测试再部署**：用 [GitHub Action](/docs/cli/action)。

预览环境不会自动带上生产环境的变量，避免把真实密钥交给还没审查的代码。需要哪个，再单独复制过去。

## 增加副本 {#scaling}

访问变多时，可以让同一个服务多运行几份，流量会分给它们。不需要重新构建：

```bash
berth service scale --org org_example --service svc_example --replicas 3
```

也可以让 Berth 自动加减。下面的意思是：平时 1 份，最多 4 份，按平均 CPU 用到 70% 左右来调整：

```bash
berth service update --org org_example --service svc_example \
  --autoscale '{"min":1,"max":4,"cpu_percent":70}'
```

- 除了 CPU，还能按内存、每秒请求数、响应时间和同时处理的请求数来调整。
- 自动伸缩只用于生产环境，每个服务最多 20 份。
- 团队配额按最多的份数计算，上面的例子按 4 份算。
- 把数据存在自己磁盘上的服务不能这样加副本，因为每份的数据会不一样。先把数据放到数据库或对象存储。
- 想知道什么时候加过、为什么没加上，看 [service scale-events](/docs/commands/service-scale-events)。

## 设置内存 {#memory}

每个服务有两个内存数值：

- **内存上限**：一份副本最多能用多少。超过就会被停掉并重启。
- **内存预留**：团队的内存配额按它乘以副本数计算。填 `0` 就按整个上限算。

比如一个程序平时用 512 MB，偶尔到 1 GB，可以预留 512，上限保持 1024。这样只占 512 MB 配额，而不是 1024：

```bash
berth service update --org org_example --service svc_example \
  --memory 1024 --memory-request 512
```

预留至少是上限的四分之一。它只用来做规划，不会在服务器上真的占住这块内存。如果很多服务同时超过预留，服务器的内存还是可能用完。配额页和节点页会显示实际用了多少。

整台服务器内存用完时，系统会先停预览，再停普通服务，最后才停数据库。想调整某个服务的顺序，可以在它的设置里改**节点内存不足时**，或者用 `--memory-priority low`、`normal`、`high`。下次部署后生效。

## 回滚和暂停 {#rollback}

**新版本有问题**：打开服务的**部署**页，找到之前正常的版本，点**回滚到这个版本**。Berth 直接用当时的镜像，不重新构建。命令行也可以：

```bash
berth deployment rollback --org org_example --deployment dep_example --wait
```

回滚只换程序，不会把数据库改回去。

**暂时不用这个服务**：可以[暂停](/docs/commands/service-pause)。所有环境的容器都会停下，网址会显示服务已暂停，但设置、变量、域名和数据都在。[恢复](/docs/commands/service-resume)时用原来的版本启动，暂停期间错过的推送也会补上。

## 上线审批 {#releases}

不想让生产环境随时都能更新，可以在项目设置的**发布管控**里设定：

- **谁能部署、谁能批准**：按角色选择。
- **要几个人同意**：0 到 3 个，还可以禁止自己批准自己。
- **什么时候不能上线**：比如每周五下午到周一早上，或者某个节假日。

等待审批的部署，可以在控制台处理。绑定了聊天账号的人，也能直接在 Telegram、Slack、飞书或 Discord 的消息里点按钮。

不能上线的时段不会拦住回滚，出问题时随时能退回去。回滚默认也不用审批，需要的话可以单独打开。

命令行设置见 [org release-policy](/docs/commands/org-release-policy)。

## 成员权限 {#roles}

| 角色 | 能做什么 |
|---|---|
| `owner` 所有者 | 所有事情，包括成员和团队设置 |
| `eng` 工程师 | 创建和修改服务、域名、端口、存储和备份 |
| `qa` 测试 | 部署、管理变量、处理报错和告警，规则允许时可以审批 |
| `viewer` 访客 | 只能看 |

还可以限制某个人只能进指定的项目，其他项目他看不到。命令行用 [project member-set](/docs/commands/project-member-set)。

## 从外部触发部署 {#ci-status}

按你的情况选一种：

| 你的情况 | 用什么 |
|---|---|
| 用 GitHub Actions | [GitHub Action](/docs/cli/action)，GitHub 里不用保存密码 |
| 用 GitLab CI、Jenkins 等 | [机器令牌](/docs/commands/org-machine-token-create)，可以限定角色、项目和来源 IP，有效期最长 365 天 |
| 其他系统只需要“通知一下，去部署” | [部署钩子](/docs/commands/service-deploy-hook-create)，一个只能部署这个服务的密钥 |

令牌和钩子的密钥只在创建时显示一次，请马上存进 CI 的密钥设置里。具体写法见[从 CI 部署](/docs/cli/ci)。

## 共享变量 {#variables-export}

好几个服务都要用同一个值（比如同一个第三方服务的密钥）时，在团队里定义一次就行，不用每个服务各填一遍。可以选择给生产环境、预览环境、某些项目或某些服务使用。

改之前，可以用 [org-variable affected](/docs/commands/org-variable-affected) 看看会影响哪些服务。

变量保存后默认只显示最后 4 位。有权限的人可以主动查看完整的值，每次查看都会留下记录。

**搬到另一个团队或面板**：[org export](/docs/commands/org-export) 会把项目、服务、变量名和域名导出成文件，默认不含变量的值。[org import](/docs/commands/org-import) 负责导入，先加 `--dry-run` 可以只看会发生什么，不做改动。

## 域名和证书 {#dns}

在服务的**域名**页添加自己的域名，HTTPS 证书会自动申请和续期。

如果你的域名在下面这些服务商，连接账号后，Berth 还能替你添加 DNS 记录，并申请 `*.example.com` 这样的通配符证书：

Cloudflare、阿里云 DNS、腾讯云 DNSPod、百度智能云 DNS、AWS Route 53、DigitalOcean、Hetzner。

域名在别的服务商也能用，按页面提示手动添加 DNS 记录即可。

## 开放 TCP / UDP 端口 {#public-ports}

网站和接口用域名访问就够了，不需要这一步。只有游戏服务器、MQTT 这类不走 HTTP 的程序，才需要对外开放端口。在服务设置的**网络**里添加，有两种方式：

| 方式 | 外部连到哪里 | 适合 |
|---|---|---|
| 转发 | 你指定的一台服务器，再由它转给服务 | TCP 首选。可以运行多份，更新时不中断 |
| 直连 | 运行这个服务的服务器 | UDP 只能用这种 |

直连方式只能运行 1 份，更新时会先停旧版本，再启动新版本，所以会短暂中断。

默认可用的端口是 20000 到 29999。端口开放后谁都能连，建议填上允许访问的 IP 范围。命令行用 [service public-ports-set](/docs/commands/service-public-ports-set)。

## 备份和恢复 {#databases}

**数据库**：先给团队设置一个 S3 存储位置，再给数据库选择每小时、每天、每周或每月自动备份。

**恢复**：选一份备份，恢复到一个**新的数据库**，确认数据没问题后再切换过去。原来的数据库不会动。命令行用 [service backup-restore](/docs/commands/service-backup-restore)。

**服务自己的数据盘**：也能备份。可以边运行边备份，也可以先停一下，保证文件前后一致。

**从别处搬数据进来**：PostgreSQL、MySQL 和 MongoDB 可以上传导出文件，或者填一个下载地址。见 [database import-url](/docs/commands/database-import-url)。

**加密备份**：所有者可以设置一个至少 16 位的[备份口令](/docs/commands/org-backup-encryption-set)，之后的备份都会加密。

## 继续阅读 {#related}

- [部署成功或失败时收到消息](/docs/platform/notifications)
- [查看请求经过了哪些服务](/docs/platform/otel)
- [程序能从请求头里读到什么](/docs/apps/headers)
