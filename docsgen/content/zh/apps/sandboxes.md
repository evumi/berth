---
nav: 隔离沙箱
summary: 开一台用完就扔的小机器，放心运行 AI 写的代码或来历不明的程序：怎么创建、运行、联网、预览、保存，以及怎么让 AI 来用
---
# 隔离沙箱

沙箱是一台**用完就扔的小机器**。你在里面运行代码，不管它做什么，都碰不到你的服务器、网站和数据。

适合这些事：

- 运行 AI 刚写好、你还没看过的代码
- 让 AI 助手有个地方写文件、跑命令、调试
- 试一个来历不明的脚本或软件包
- 在你的产品里，给每个用户一个运行代码的地方

要长期运行的网站和接口，请用[服务](/docs/apps/services)，不要用沙箱。

```diagram:sequence
title: 一个沙箱的一生
actors: 你或 AI | Berth 面板 | 沙箱
你或 AI -> Berth 面板: 新建一个 Python 沙箱
Berth 面板 -> 沙箱: 启动，默认不联网
你或 AI -> 沙箱: 写入文件
你或 AI -> 沙箱: 运行命令
沙箱 --> 你或 AI: 返回输出
你或 AI -> Berth 面板: 用完了，销毁
Berth 面板 -> 沙箱: 删除里面的所有内容
note: 忘了销毁也没关系，闲置 5 分钟会自动删除
```

## 在控制台试一次 {#start}

1. 点左侧的**沙箱**，再点**新建沙箱**。
2. 选一个模板，比如 **Python 3.13**，其他都不用改，点**创建并打开**。
3. 在下方输入 `python3 -c "print(6*7)"` 并回车，会看到 `42`。
4. 用完点**立即销毁**。

同一个页面上还能编辑文件、开放预览网址和保存快照。

能看到**沙箱**这一项的，是组织所有者和能访问全部项目的成员。只被分配了部分项目的成员看不到。只能查看的成员可以看，但不能新建和运行。

## 用命令行 {#cli}

先登录，并申请沙箱权限。它是高危权限，要输入密码，到期后重新登录一次：

```bash
berth login --scopes sandboxes:read,sandboxes:write
```

然后新建、运行、销毁：

```bash
berth sandbox create --org org_example --name demo --template python
berth sandbox exec --org org_example --sandbox sbx_01abc --cmd 'python3 -c "print(6*7)"'
berth sandbox kill --org org_example --sandbox sbx_01abc
```

`sbx_01abc` 换成第一条命令返回的 `id`。下面的例子都省略了 `--org`，先设置一次就不用每次写：

```bash
export BERTH_ORG=org_example
```

想像普通服务器那样操作，就打开一个终端：

```bash
berth sandbox terminal --sandbox sbx_01abc --shell bash
```

## 选择模板 {#templates}

| 你想做的事 | 模板 |
|---|---|
| 让 AI 分析数据、画图。变量会保留到下一次运行 | `code-interpreter` |
| 在沙箱里运行 Claude Code 或 Codex | `claude-code`、`codex` |
| 一台长期运行的 [Bosun](https://github.com/bosun-hq/bosun) 机器 | `bosun-claude-code`、`bosun-codex` |
| 运行某种语言的代码 | `python`、`node`、`bun`、`go`、`rust` |
| 要一个普通的 Linux | `base`（Ubuntu）、`debian`、`alpine`（最小、启动最快）、`arch`、`void` |

Bosun 机器每次启动时，都会从官方获取最新版的 Bosun，以及最新版的 Codex 或 Claude Code。升级失败时继续使用已有版本。镜像里不带 Claude Code，所以 `bosun-claude-code` 第一次启动需要联网。不想重启也能升级：在沙箱里运行 `install-codex` 或 `install-claude-code`。

都不合适，可以用任意镜像，比如 `--image ghcr.io/acme/tool:1.2`。镜像里要有 `/bin/sh` 和 `sleep`。

### 保存成自己的模板

每次都要填同样的镜像、内存和域名，可以存成团队模板。在控制台的**沙箱 → 自定义模板**里新建，或者：

```bash
berth sandbox template-create --name data-tools \
  --image python:3.13-slim --memory-mb 2048 \
  --network-mode allowlist --egress-allowlist pypi.org,files.pythonhosted.org
berth sandbox create --name report --template-id stpl_01abc
```

每个组织最多 50 个。

## 要不要联网 {#network}

默认**完全断网**，这是最安全的。需要下载东西时，再放开一点：

| 模式 | 能访问什么 | 什么时候用 |
|---|---|---|
| `isolated`（默认） | 什么都不能 | 只是运行代码 |
| `allowlist` | 只有你列出的域名，只支持 HTTP 和 HTTPS | 要装软件包、调用某个 API。**需要联网时首选** |
| `internet` | 整个公网，但碰不到你的内网 | 事先不知道要访问哪里 |

例如，只允许从 PyPI 装包：

```bash
berth sandbox create --name with-pip --template python \
  --network-mode allowlist --egress-allowlist pypi.org,files.pythonhosted.org
```

可以写通配符，比如 `*.github.com`，最多 64 个域名。`claude-code` 和 `codex` 模板默认就是白名单模式，需要的域名已经填好。

为什么不直接用 `internet`？因为恶意代码能把沙箱里的数据发到任何地方。白名单能挡住这一点。

## 读写文件 {#files}

文件放在 `/home/user` 或 `/tmp`，其他位置默认不能写。

```bash
berth sandbox file-write --sandbox sbx_01abc --path /home/user/app/main.py --content 'print("hello")'
berth sandbox file-list --sandbox sbx_01abc --path /home/user --depth 3
berth sandbox file-read --sandbox sbx_01abc --path /home/user/app/main.py
berth sandbox file-delete --sandbox sbx_01abc --path /home/user/app
```

- 中间的文件夹会自动创建。图片这类文件加上 `--encoding base64`。
- 用这些命令时，单个文件最大 4 MB。
- 要用 `apt` 或 `apk` 装系统软件，新建时加上 `--rootfs-mode writable`。

## 传入密钥 {#secrets}

程序需要 API 密钥时，新建时用环境变量传进去：

```bash
berth sandbox create --name agent --template claude-code --env '{"ANTHROPIC_API_KEY":"你的密钥"}'
```

密钥加密保存，之后只能看到名字和末 4 位。命令输出和文件内容里出现它，会自动换成 `***`。

但是，**沙箱里的代码能读到这个密钥**。运行不信任的代码时，换一种办法：在控制台新建沙箱，选**域名白名单**，在高级选项里点**添加凭据规则**。这样沙箱里只有一个占位符，请求离开沙箱时，Berth 才在外面把真正的密钥加上去。

## 让别人打开沙箱里的网页 {#ports}

沙箱里启动了网站，可以给它一个临时网址：

```bash
berth sandbox proc-start --sandbox sbx_01abc --cmd 'python3 -m http.server 8080'
berth sandbox port-expose --sandbox sbx_01abc --container-port 8080
```

第一条让程序在后台一直运行，第二条返回网址和一个只显示一次的访问令牌。

默认只有两种人能打开：登录了 Berth 的团队成员，或者带着令牌的人。

- 在脚本里访问，加请求头 `X-Berth-Sandbox-Token: <令牌>`。
- 用浏览器访问，在网址后面加 `?_berth_sandbox_token=<令牌>`。
- 想让所有人都能打开，加上 `--protected=false`。

每个沙箱最多开放 2 个端口。沙箱销毁后网址立刻失效。

想把做好的网页长期留下来，可以[直接发布成静态网站](/docs/apps/static-sites#sandbox)。

## 它会活多久 {#lifetime}

| 时间 | 会发生什么 |
|---|---|
| 5 分钟没有动静 | 自动销毁。可以改成 1 到 60 分钟：`--idle-timeout-seconds 1800` |
| 满 24 小时 | 不管在不在用，都会销毁 |
| 结束 7 天后 | 列表里的记录也会清掉 |

每次运行命令或读写文件，都会重新计时。**销毁后，里面的文件就没有了。** 想留下来，看下一节。

## 想把东西留下来 {#keep}

有四种办法：

| 你想要 | 用什么 |
|---|---|
| 装好的环境下次直接用 | **快照**：存下 `/home/user`，以后从它新建 |
| 今天没做完，明天接着做 | **持久化沙箱**：可以停止，再启动 |
| 连正在运行的程序也保持原样 | **暂停和恢复** |
| 从现在的状态分出一份去试 | **克隆** |

### 快照

```bash
berth sandbox snapshot-create --sandbox sbx_01abc --name deps-installed
berth sandbox create --name again --template python --from-snapshot-id sbs_01xyz
```

需要组织先配置好对象存储，在**设置 → 备份存储**。快照会加密保存。改坏了，也可以把正在运行的沙箱退回到某个快照：

```bash
berth sandbox revert --sandbox sbx_01abc --snapshot-id sbs_01xyz
```

### 持久化沙箱

```bash
berth sandbox create --name workspace --template node \
  --storage-mode volume --lifecycle-mode persistent --idle-action stop
berth sandbox stop --sandbox sbx_01abc
berth sandbox start --sandbox sbx_01abc
```

文件放在服务器的磁盘上，没有 24 小时的限制。`--idle-action stop` 让它闲置时停下来，而不是删掉。用 `kill` 销毁，文件还是会没有。

停止失败或服务器断线时，文件和密钥都会保留，Berth 稍后再试。

#### 开机自动运行一个程序

给沙箱指定一个启动进程，创建后和每次启动后都会自动运行。它退出后会重新拉起，间隔从 1 秒逐步延长到 60 秒：

```bash
berth sandbox create --name worker --image ghcr.io/acme/worker:1.2 \
  --storage-mode volume --lifecycle-mode persistent --idle-action stop \
  --startup '{"argv":["/usr/local/bin/worker","serve"],"restart":"always"}'
```

- `argv` 是参数数组，不经过 shell。密钥放在 `env` 里，不要写进 `argv`。
- `restart` 可以是 `never`、`on-failure` 或 `always`。
- 停止沙箱时，程序会先收到 TERM 信号，最多有 20 秒收尾。
- 状态、退出码和重启次数在沙箱详情里看。

启动进程在后台运行**不算活动**，沙箱闲置后照样会停。要让它一直开着，定时运行 `berth sandbox timeout` 续期。

#### 更换镜像

先停止，再换镜像，然后启动。文件和沙箱 ID 都不变：

```bash
berth sandbox stop --sandbox sbx_01abc
berth sandbox update --sandbox sbx_01abc --image ghcr.io/acme/worker:1.3
berth sandbox start --sandbox sbx_01abc
```

新镜像拉不下来也不会丢文件，换回旧镜像再启动就行。

### 暂停和恢复

```bash
berth sandbox pause --sandbox sbx_01abc
berth sandbox resume --sandbox sbx_01abc
```

连内存里的状态也会保留。需要服务器支持 gVisor 的内存保存，而且白名单模式的沙箱不能暂停。

### 克隆

```bash
berth sandbox fork --sandbox sbx_01abc --name experiment
```

新的沙箱和原来的在同一台服务器上，之后互不影响。

## 让 AI 使用沙箱 {#mcp}

让 Claude Code 这类工具在沙箱里跑代码，而不是在你的电脑上。

:::tabs 选择连接方式
### 远程

1. 在 AI 工具里填这个地址：`https://berth.example.com/mcp?high_risk=1`。
2. 在授权页勾上“查看沙箱与用量”和“操作沙箱”，输入密码。

### 本机

```bash
berth login --scopes sandboxes:read,sandboxes:write
claude mcp add berth-sandbox -- berth mcp --enable-high-risk
```
:::

然后直接说：“在 Berth 新建一个 Python 沙箱，运行这段代码，告诉我结果，最后把沙箱销毁。”

- 沙箱权限最长 1 天后失效，到时重新授权。
- 没有打开高风险命令时，AI 只能查看沙箱，不能新建和运行。
- 开放端口时，AI 能拿到网址，但拿不到访问令牌。
- 每次操作都有审计记录，但不会记下代码和文件内容。

怎么连接 AI 工具，见[连接 MCP](/docs/mcp/connect)。

### 参考：AI 实际发出的调用

自己写 AI 助手时可以照着做。都用 `berth_write` 工具，参数名和命令行一样：

```json
{
  "command": "sandbox create",
  "args": { "org": "org_example", "name": "agent-eval", "template": "python", "idle-timeout-seconds": 300 }
}
```

```json
{
  "command": "sandbox file-write",
  "args": { "org": "org_example", "sandbox": "sbx_01abc", "path": "/home/user/solve.py", "content": "print(sum(range(101)))\n" }
}
```

```json
{
  "command": "sandbox exec",
  "args": { "org": "org_example", "sandbox": "sbx_01abc", "argv": ["python3", "/home/user/solve.py"], "timeout-ms": 15000 }
}
```

```json
{
  "command": "sandbox kill",
  "args": { "org": "org_example", "sandbox": "sbx_01abc", "reason": "task complete" }
}
```

## 在你的程序里使用 {#sdks}

官方提供 JavaScript / TypeScript（`@evumi/berth`）、Python（`berth-sdk`）和 Go（`sdks/go`）的 SDK。记得在最后销毁沙箱，出错时也要。

:::tabs 选择语言
### TypeScript / JavaScript

```ts
import { Berth } from '@evumi/berth'

const berth = new Berth({ baseUrl: 'https://berth.example.com', token: process.env.BERTH_TOKEN! })
const sbx = await berth.sandboxes.create('org_example', { template: 'python', network_mode: 'isolated' })
try {
  await berth.sandboxes.writeFile('org_example', sbx.id, { path: '/home/user/run.py', content: 'print(2 + 2)\n' })
  const res = await berth.sandboxes.exec('org_example', sbx.id, { argv: ['python3', '/home/user/run.py'] })
  console.log(res.stdout) // 4
} finally {
  await berth.sandboxes.kill('org_example', sbx.id)
}
```

### Python

```python
import os
from berth import Berth

client = Berth(base_url="https://berth.example.com", token=os.environ["BERTH_TOKEN"])
sbx = client.sandboxes.create("org_example", template="python", network_mode="isolated")
try:
    client.sandboxes.write_file("org_example", sbx.id, path="/home/user/run.py", content="print(2 + 2)\n")
    res = client.sandboxes.exec("org_example", sbx.id, argv=["python3", "/home/user/run.py"])
    print(res.stdout)  # 4
finally:
    client.sandboxes.kill("org_example", sbx.id)
```

### Go

```go
sbx, err := client.Sandboxes.Create(ctx, orgID, berth.SandboxCreateRequest{
    Template:    "python",
    NetworkMode: "isolated",
})
if err != nil {
    return err
}
defer client.Sandboxes.Kill(ctx, orgID, sbx.ID, "done")

res, err := client.Sandboxes.Exec(ctx, orgID, sbx.ID, berth.SandboxExecRequest{
    Argv: []string{"python3", "-c", "print(2 + 2)"},
})
```
:::

在服务器或 CI 里运行，不能打开浏览器登录，就用**机器令牌**。由组织所有者创建：

```bash
berth org machine-token-create --name ci-sandbox --role eng \
  --scopes sandboxes:read,sandboxes:write --expires-in-days 30
```

要让你的用户在浏览器里直接操作某一个沙箱，不要把上面的令牌交给他们。用 [`berth sandbox token-create`](/docs/commands/sandbox-token-create) 签发只对这一个沙箱有效的短期令牌。

## 能用多少 {#limits}

| | 默认 | 可以调到 |
|---|---|---|
| CPU | 1 核（`--cpu-milli 1000`） | 0.1 到 16 核 |
| 内存 | 512 MB（`--memory-mb`） | 128 MB 到 16 GB |
| 工作区 | 256 MB（`--disk-mb`） | 4 GB；持久化沙箱 50 GB |
| 进程数 | 256（`--pids-limit`） | 32 到 2048 |
| 单条命令 | 60 秒（`--timeout-ms`） | 10 分钟 |

普通沙箱的文件放在内存里，所以工作区不能超过内存的 75%。需要大空间时，用持久化沙箱。

整个组织默认最多同时有 10 个沙箱，合计 8 核 CPU、8 GB 内存。组织所有者可以调整：

```bash
berth org update --max-sandboxes 20 --max-sandbox-cpu-milli 16000 --max-sandbox-memory-mb 16384
```

谁用了多少，在**沙箱 → 用量账本**里看，也可以导出 CSV。

## 为什么是安全的 {#security}

- **和服务器内核隔开。** 默认用 gVisor 运行，代码碰不到真正的内核。
- **没有管理员权限。** 代码以普通用户运行，不能提权，也看不到服务器上的文件。
- **默认断网。** 联网模式也进不了你的内网、面板和云厂商的内部接口。
- **占不满服务器。** CPU、内存、磁盘和进程数都有上限。

没有任何隔离是绝对的。运行真正危险的程序时，最好再用一台单独的服务器。

## 遇到问题 {#troubleshooting}

| 现象 | 怎么办 |
|---|---|
| 看不到“沙箱”菜单 | 你只被分配了部分项目。请组织所有者调整访问范围 |
| 提示缺少 `sandboxes:write` | 权限到期了，重新运行 `berth login --scopes sandboxes:read,sandboxes:write` |
| 装包时连不上网络 | 默认是断网的。换成 `allowlist`，并加上要访问的域名 |
| 没有可用的服务器 | 沙箱需要装了 gVisor 的工作服务器，见[安装 gVisor](/docs/platform/podman#gvisor) |
| 写文件提示空间不足 | 调大 `--disk-mb`，同时调大 `--memory-mb`，或者用持久化沙箱 |
| 沙箱自己消失了 | 闲置太久。调大 `--idle-timeout-seconds` |
| 提示超出演示模式上限（`demo_limit`） | 这台面板开着演示模式。请平台管理员豁免你的组织 |
| 不能停止 | 只有持久化沙箱能停止，普通沙箱只能销毁 |

## 给平台管理员 {#platform}

- **想启动更快**：提前下载常用模板的镜像，只占磁盘。还可以预先准备几个空容器，每个大约占 20 到 50 MB 内存。
- **服务器装不了 gVisor**：可以允许普通运行方式，但隔离会弱很多，只适合运行可信的代码。

- **面板开着演示模式**：可以让某个组织不受沙箱规格上限的限制，令牌权限和组织配额照常检查。在**设置 → 平台 → 演示模式**里打开，或者运行 `berth platform demo-sandbox-exemption-set --org org_example --exempt=true`。

```bash
berth platform sandbox-settings-set --prepull-templates python,node,alpine
berth platform sandbox-settings
```
