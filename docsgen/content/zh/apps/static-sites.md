---
nav: 发布静态网站
summary: 把一个网页、一个文件夹或前端构建结果发布成 HTTPS 网站。可以拖文件、敲一条命令、连 Git 仓库，或者直接让 AI 发布
---
# 发布静态网站

把一个网页、一个文件夹，或者前端项目构建出来的文件交给 Berth，它会给你一个 HTTPS 网址。不用写 Dockerfile，也不用准备容器。

```diagram:sequence
title: 从文件到网址
actors: 你 | Berth 面板 | 入口服务器 | 访客
你 -> Berth 面板: 上传文件夹
Berth 面板 -> Berth 面板: 检查并打包成新版本
Berth 面板 -> 入口服务器: 分发新版本
入口服务器 --> Berth 面板: 已就绪
Berth 面板 --> 你: 返回网址
访客 -> 入口服务器: 打开网址
入口服务器 --> 访客: 直接返回网页
note: 每次发布都是一个新版本，发错了可以回滚到之前的版本
```

适合放在这里的：官网、文档、React / Vue / Vite 等前端项目，以及 AI 生成的网页、报告和演示稿。需要在服务器上一直运行程序的（比如 Node.js 接口），请[创建普通服务](/docs/apps/services)。

## 发布第一个网站 {#start}

下面四种方式任选一种，结果都一样。

### 在控制台拖文件 {#console}

1. 打开项目，新建服务时选**静态站点**。
2. 填一个名称，把文件夹、`.zip`、`.tar.gz` 或单个 HTML 文件拖进去。
3. 点**创建并发布**。完成后，服务页面上会显示网址。

前端项目要拖**构建出来的目录**（通常叫 `dist`、`build` 或 `out`），不是源代码。

### 敲一条命令 {#cli}

先[安装并登录 CLI](/docs/cli/install)，然后在项目目录运行：

```bash
berth publish ./dist --org org_example --project prj_example --name docs
```

`./dist` 是要发布的目录，`docs` 是网站的名称。上线后，命令会打印网址。

Berth 会把这次的目录和网站记在 `.berth/site.json` 里。以后更新只要：

```bash
berth publish -m "更新首页"
```

### 连接 Git 仓库 {#git}

希望每次推送代码都自动更新，就在新建静态站点时选 **Git 构建**，再选仓库和分支。Berth 会替你构建，只发布输出目录里的文件。

输出目录留空时默认是 `dist`。如果你的项目输出到别处，比如 `build`，要改成对应的名字。

已经在用 GitHub Actions 构建？看[用 GitHub Action 自动部署](/docs/cli/action#static)。

### 让 AI 发布 {#ai-publish}

先把 Berth [连接到你的 AI 工具](/docs/mcp/connect)（Claude、Cursor、Codex 等），然后直接说：

```text
做一个价格计算器网页，发布到 Berth 的 prj_example 项目，
名称叫 pricing-calculator，上线后把网址给我。
```

之后想改，接着说“把标题改大一点，更新到刚才的网站”就行，网址不变。

- 本机的 AI 工具用 `berth mcp` 连接时，可以直接发布整个目录，最大 256 MiB。
- 远程连接时，文件内容要跟着请求一起发送，每次最多 1 MiB，适合小网页。
- 网站页面右上角的 **CLI / MCP** 里有写好的提示词，复制就能用。

## 修改和回滚 {#update}

- **更新整个网站**：再拖一次文件，或者运行 `berth publish`。新文件会替换整个旧版本，不在里面的文件就没有了。
- **只改几个字**：打开网站的**文件**页，直接在线编辑，改完点**发布变更**。
- **只换几个文件**：用命令指定要换和要删的文件，其他文件不动：

```bash
berth static patch --org org_example --service svc_example \
  --file index.html=./index.html --delete old.css
```

- **回滚**：打开**部署**页，找到之前的版本，点**回滚到这个版本**。默认保留最近 5 个版本。

如果发布时提示 `version_conflict`，说明在你之后有别人更新过网站，Berth 拦住了这次覆盖。先看看对方改了什么，合并好再发布。确定不要对方的改动，才加 `--force`。

## 网站设置 {#settings}

### 刷新页面变成 404 {#spa}

React、Vue 这类单页应用由浏览器处理路径，服务器上并没有 `/about` 这个文件。打开 **SPA 单页回退**，或者发布时加 `--spa`，找不到的路径就会交给首页处理。在控制台上传创建的网站默认已打开。

### 谁能看到 {#access}

网站默认是公开的，知道网址就能打开。

- **只给团队看**：在项目设置的**预览与保护**里打开访问保护，访客要先登录。
- **给外部的人看一段时间**：打开保护后，生成一个会过期的分享链接。
- **到期自动下线**：设置**站点有效期**，或者发布时加 `--ttl 7d`。到期后网址打不开，但文件还在，延长有效期后可以恢复。

### 重定向和响应头 {#rules}

在网站设置的**路由规则**里添加，也可以在发布目录里放 `_redirects` 和 `_headers` 文件。新规则在下次发布后生效。

### 绑定域名、看访问量 {#domain}

在**域名**页绑定自己的域名，HTTPS 证书会自动申请。访问量在**分析**页，不用在网页里加统计代码。

## 不是网页的文件 {#viewer}

只发布一个 Markdown、CSV、JSON 或 SVG 文件时，Berth 会自动生成一个能看的页面：Markdown 变成带目录的文章，CSV 和 JSON 变成表格，SVG 直接显示图片。

图片、PDF、音频和视频也可以，发布时加上 `--auto-viewer`。

## 网页需要保存数据或调用接口 {#artifact-site}

静态网站自己不运行程序，但有两个办法可以补上。

### 保存少量数据 {#state}

适合保存勾选状态、评审意见这类小数据，不用建数据库。先在项目里启用 KV，再在网站设置里打开**轻量状态存储**，网页就可以这样读写：

```js
// 读取
const res = await fetch('/_berth/state/review-notes')
const notes = res.ok ? await res.json() : []

// 保存
notes.push('标题再大一点')
await fetch('/_berth/state/review-notes', {
  method: 'PUT',
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify(notes),
})
```

`review-notes` 是你自己起的名字。重新发布网站，数据不会丢。

默认只有通过访问保护登录的团队成员能写。打开**允许公开写入**后，任何访客都能改和删，所以不要放敏感内容。

### 调用后端接口 {#proxy}

要查数据库，或者要用到密钥时，把这部分放进一个普通服务或 Worker，再在网站设置里添加**同项目服务代理**。比如把 `/api/` 指向你的接口服务，网页里就可以直接 `fetch('/api/orders')`，不会遇到跨域问题，接口服务也不需要自己的公网域名。

网站公开时，这个接口也等于公开了，所以接口仍然要自己检查权限。

不要把密钥写进网页文件，任何访客都能看到。

## 从沙箱发布 {#sandbox}

AI 在[隔离沙箱](/docs/apps/sandboxes)里生成的网页或报告，可以直接发布成网站，不用先下载：

```bash
berth sandbox publish --org org_example --sandbox sbx_example \
  --path /home/user/dist --project prj_example --name quarterly-report --wait
```

更新已有的网站时，把 `--project` 和 `--name` 换成 `--service svc_example`。沙箱里的文件会替换整个网站。

## 限制和默认值 {#limits}

| 项目 | 数值 |
|---|---|
| 单个文件 | 最大 32 MiB |
| 一次发布 | 最大 256 MiB，最多 20,000 个文件 |
| 在线编辑 | 文本文件，最大 4 MiB |
| 自动生成的预览页 | 源文件最大 256 KiB |
| 保留的历史版本 | 默认 5 个，可设 1 到 50 个 |
| 有效期 | 最长 365 天，默认永久 |
| 每个团队的网站数 | 默认 100 个 |
| 每个团队的存储 | 默认 1024 MiB |
| 轻量状态存储 | 每个值最大 64 KiB；每个访客 IP 每分钟最多读 60 次、写 20 次 |
| 服务代理 | 最多 10 条 |

不想发布的文件写进 `.berthignore`，格式和 `.gitignore` 类似。`.git` 和 `.berth` 总是会跳过。

静态网站不占用团队的 CPU、内存和服务数量。

## 继续阅读 {#related}

- [berth static 的全部命令](/docs/commands)（搜索 `static`）
- [完整技术参考](https://github.com/evumi/berth/blob/main/docs/STATIC-SITES.zh-CN.md)：打包格式、存储位置、MCP 参数和接口细节
