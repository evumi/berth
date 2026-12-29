---
nav: 用模板部署应用
summary: 用现成的模板装好常见的开源应用：怎么找模板、填设置、先预览再安装、部署上线，以及怎么安装自己写的模板
---
# 用模板部署应用

模板是配好的开源应用，比如密码管理器、监控、笔记。你不用自己找镜像、写配置，填几项设置就能装好，需要的数据库会一起创建。

有哪些模板，可以在[模板页](/templates)里浏览。

```diagram:sequence
title: 从模板到能打开的网站
actors: 你 | Berth 面板 | 服务器
你 -> Berth 面板: 选模板，填设置
Berth 面板 --> 你: 预览会创建什么
你 -> Berth 面板: 确认安装
Berth 面板 -> Berth 面板: 创建服务和数据库
你 -> Berth 面板: 点部署
Berth 面板 -> 服务器: 下载镜像并启动
服务器 --> 你: 打开网址就能用
note: 大多数模板安装后要再点一次部署
```

## 在控制台安装 {#console}

1. 打开一个项目，在新建菜单里选**从模板创建**。
2. 找到想要的应用，点**使用**。
3. 填写设置。写着“自动生成”的可以留空。
4. 点**查看将创建的内容**，没问题就点**创建**。
5. 回到项目页面，逐个点**部署**。有数据库的话，先部署数据库。

## 用命令行安装 {#cli}

下面以密码管理器 Vaultwarden 为例。先设置好组织和项目，后面就不用每次写：

```bash
export BERTH_ORG=org_example
export BERTH_PROJECT=prj_example
```

### 1. 找到模板

列出所有模板的 ID 和名字：

```bash
berth template list | jq -r '.items[] | "\(.id)\t\(.name)"'
```

`jq` 是一个处理 JSON 的小工具，没有的话直接运行 `berth template list`，会看到完整的内容。

### 2. 看看要填什么

```bash
berth template list | jq '.items[] | select(.id == "vaultwarden") | .variables'
```

每一项里：

| 字段 | 意思 |
|---|---|
| `key` | 设置的名字，安装时要用 |
| `description` | 它是做什么的 |
| `required` | `true` 表示必须填 |
| `default` | 不填时用的值 |
| `generate` | 有这一项，说明不填会自动生成，比如密码 |

### 3. 先预览

加上 `--dry-run 1`，只告诉你会创建什么，不会真的创建：

```bash
berth project install-template --template vaultwarden \
  --variables '{"SIGNUPS_ALLOWED":"true"}' --dry-run 1
```

`--variables` 里所有的值都要加引号，`true` 和数字也一样。没有要填的就不用写它。

### 4. 安装

去掉 `--dry-run 1`，再运行一次：

```bash
berth project install-template --template vaultwarden \
  --variables '{"SIGNUPS_ALLOWED":"true"}'
```

返回结果里的 `services` 是新建的服务，记下它的 `id`。`warnings` 里有内容的话，看一眼。

**这条命令每运行一次就装一份**，不要重复运行。

设置里有密码时，不要直接写在命令里，不然会留在终端的历史记录中。写进一个文件，再用 `--data-file` 读取：

```json
{
  "variables": { "ADMIN_TOKEN": "你的密码" }
}
```

```bash
berth project install-template --template vaultwarden --data-file vaultwarden.json
```

### 5. 部署

查出生产环境的 ID，再部署：

```bash
berth environment list --table
berth deploy --service svc_example --env env_example --wait
```

如果模板带数据库，先部署数据库，再部署应用。

`kind` 是 `git` 的模板（比如 `blog`）不用这一步，安装后会自动开始部署。

## 使用已有的数据库 {#databases}

有些模板可以不新建数据库，而是用项目里现成的。先看模板支不支持：

```bash
berth template list | jq '.items[] | select(.id == "模板 ID") | .databases'
```

`bind` 是 `either` 表示可以选，`existing` 表示必须用已有的，`new` 表示只能新建。

能选的话，用 `env_prefix` 的值作为名字，指定数据库的服务 ID。比如 `env_prefix` 是 `DB`：

```bash
berth project install-template --template my-app \
  --databases '{"DB":{"mode":"existing","service_id":"svc_database"}}'
```

用已有的 PostgreSQL 时，Berth 会为这个应用单独建一个库和账号，不会和其他应用的数据混在一起。

## 查看自动生成的密码 {#passwords}

在控制台打开服务的变量页查看，或者：

```bash
berth variable list --env env_example --table
berth variable reveal --env env_example --variable var_example
```

第二条需要 `secrets:reveal` 权限，登录时加上 `--scopes secrets:reveal`。

## 安装自己写的模板 {#custom}

平台管理员可以安装目录里没有的模板。写一个 YAML 文件，里面用的是 Docker Compose 的写法：

```yaml
id: whoami
name: Whoami
category: development
website: https://github.com/traefik/whoami
description:
  en: Prints information about the request.
  zh: 显示请求信息的小工具。
variables:
  - key: GREETING
    description:
      en: Text shown on the page.
      zh: 显示在页面上的文字。
    default: "hello"
compose: |
  services:
    whoami:
      image: traefik/whoami:v1.11.0
      ports: ["80"]
      environment:
        WHOAMI_NAME: ${GREETING}
```

先预览，再安装：

```bash
berth login --scopes platform:admin
berth project install-custom-template --template-file whoami.yaml --dry-run 1
berth project install-custom-template --template-file whoami.yaml
```

- 镜像要写明版本，不能用 `latest`。
- `${GREETING}` 会换成 `variables` 里填的值。
- 要自动生成密码，把 `default` 换成 `generate: password`。
- 写错字段名会直接报错，不会装一半。整个请求最大 256 KB。

已经有 `docker-compose.yml`，只想导入一次，不用写模板，直接用 [`berth project compose`](/docs/commands/project-compose)。

## 遇到问题 {#troubleshooting}

| 现象 | 怎么办 |
|---|---|
| 提示缺少某个设置 | 它是必填的，加到 `--variables` 里 |
| 提示不认识某个设置 | 名字写错了，对照第 2 步的 `key` |
| 装好了但打不开 | 多半是还没部署，见第 5 步 |
| 镜像拉取失败 | 私有镜像需要组织所有者用 `--registry-credentials` 选择凭据 |
| 安装自己的模板时没有权限 | 需要平台管理员账号，并用 `--scopes platform:admin` 登录 |

## 全部命令 {#commands}

| 命令 | 作用 |
|---|---|
| [`berth template list`](/docs/commands/template-list) | 列出模板 |
| [`berth project install-template`](/docs/commands/project-install-template) | 安装目录里的模板 |
| [`berth project install-custom-template`](/docs/commands/project-install-custom-template) | 安装自己写的模板 |

沙箱也有模板，那是另一回事，见[沙箱模板](/docs/apps/sandboxes#templates)。
