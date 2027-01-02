---
nav: JavaScript 扩展
summary: 写几行 JavaScript，改变请求、部署、Webhook 和通知的处理方式：怎么写、怎么试、怎么启用和撤回
---
# JavaScript 扩展

有些需求很小，不值得改程序再重新部署。比如临时放一个维护页面，或者让生产环境只能手动部署。写几行 JavaScript，Berth 会在对应的时刻替你运行。

## 能写哪几种 {#kinds}

| 类型 | 什么时候运行 | 能做什么 | 在哪里写 |
|---|---|---|---|
| 请求规则 | 每个请求转给程序之前 | 放行、记录、拦截、跳转，或直接回一段文字 | 项目设置 → 扩展 |
| 部署策略 | 每次部署开始构建之前 | 允许或拒绝这次部署 | 项目设置 → 扩展 |
| Webhook 转换 | 收到外部系统发来的通知时 | 把对方的格式变成“部署”或“忽略” | 项目设置 → 扩展 |
| 通知模板 | 每条通知发出之前 | 改写标题和正文 | 组织设置 → 通知 → 自定义模板 |

OpenTelemetry 还有三种自己的脚本，见 [OTel 的脚本和告警](/docs/platform/otel#hooks-alerts)。

## 开启和编写 {#setup}

**平台管理员做一次**：左侧点**插件**，选 **JavaScript 扩展**，打开**启用 JavaScript 扩展**。

**然后在项目里写（只有所有者能保存和启用）：**

1. 打开**项目设置 → 扩展**，选一种脚本类型。
2. 打开**示例**，挑一个最接近的，点**用这个示例**。
3. 在**编写和测试**里改代码，填一份**测试输入**。
4. 点**运行测试**，看**测试结果**。测试在隔离环境里跑，不会影响真实请求和部署。
5. 点**保存为新版本**。
6. 打开**版本**，在要用的那一版上点**启用**。

```diagram:flow
title: 一个脚本从写到生效
start: 从示例开始改
step: 运行测试 | 只在隔离环境里跑
  exit: 结果不对 -> 改代码再测
step: 保存为新版本 | 保存后的版本不能修改
step: 启用 | 从这一刻起生效
  exit: 出了问题 -> 停用，或启用旧版本
end: 脚本在线上运行
note: 停用后立即恢复默认行为，保存过的版本不会删除
```

## 请求规则 {#request}

每个请求通过访问保护和防火墙之后、到达程序之前运行。

例如，把旧网址跳转到新网址：

```js
export default function (input) {
  if (input.path === '/old-pricing') {
    return { action: 'redirect', location: '/pricing', status: 301 }
  }
  return { action: 'allow' }
}
```

**能读到的信息（`input`）：**

| 字段 | 内容 |
|---|---|
| `method` | 请求方法，例如 `GET` |
| `host` | 访问的域名 |
| `path` | 路径，不含问号后面的参数 |
| `client_ip` | 访客 IP |
| `service_id`、`environment_id` | 接收请求的服务和环境 |

**要返回的 `action`：**

| 值 | 效果 |
|---|---|
| `allow` | 放行 |
| `log` | 放行并记录 |
| `block` | 返回 403 |
| `redirect` | 跳转。`location` 填站内路径，以 `/` 开头 |
| `respond` | 直接回一段纯文本，状态码 400 到 599，最多 8 KiB |

脚本出错或运行不了时，默认放行请求。如果它用来保护后台，打开**脚本无法运行时拒绝请求**，这时会返回 503。

## 部署策略 {#deploy}

部署开始构建前运行，返回 `{ allow: true }` 或 `{ allow: false, reason: '...' }`。

`input` 里有 `operation`（手动、推送、PR、回滚等）、`environment_kind`（`production` 或 `preview`）、`commit`、`actor_id` 和 `from_fork`。示例里有“生产只能手动部署”“拒绝 fork 预览”。

## Webhook 转换 {#webhook}

给 Git 之外的系统触发部署用。

1. 写好转换脚本并启用。它读对方发来的 `payload`，返回 `{ event: 'deploy', ref: 'main' }` 或 `{ event: 'ignore' }`。
2. 在同一页的 **Webhook 端点**里选服务，生成签名密钥，点**创建端点**。
3. 把地址和密钥填到发送方。密钥保存后无法再查看。

只有签名正确的请求才会运行脚本，而且只能部署端点绑定的服务和生产环境。

## 通知模板 {#notification}

在**组织设置 → 通知 → 自定义模板**里写，返回 `{ title, message }`。脚本出错时用内置文字，通知不会丢。

## 限制 {#limits}

- 脚本不能访问网络，不能读文件。
- 请求规则拿不到请求头、Cookie、问号后的参数和请求体。
- 请求规则最多运行 50 毫秒，其他类型 250 毫秒。代码最大 64 KB。
- 代码要导出一个同步的 `default function(input)`，返回普通对象。

## 遇到问题 {#troubleshooting}

| 你看到 | 怎么办 |
|---|---|
| **运行测试**用不了 | 请平台管理员开启插件，并确认有入口服务器在线 |
| 保存了，但没有效果 | 保存不等于启用。到**版本**里点**启用** |
| 全站返回 503 | 开了**脚本无法运行时拒绝请求**，而脚本出错或运行环境没起来。关掉它或停用脚本 |
| Webhook 返回 503 | 还没有启用 Webhook 转换脚本 |

命令行：[script create](/docs/commands/script-create)、[script test](/docs/commands/script-test)、[script bind](/docs/commands/script-bind)。
