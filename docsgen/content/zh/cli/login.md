---
nav: 登录与多面板
summary: 浏览器授权、--device、已保存的面板和 BERTH_* 环境变量
---
# 登录与多面板

`berth login` 让 CLI 登录一个面板。终端里不需要输入密码。

## 登录 {#login}

```bash
berth login --panel https://berth.example.com
```

默认流程会打开浏览器，使用授权码加 PKCE，回调绑定在 `127.0.0.1` 的随机端口。浏览器里是一页一键确认：你所属的每个组织里的默认权限，以及你在各组织中的角色。由你自己批准。CLI 能做的事永远不会超出你在组织里的角色。

这一页上的“自定义权限”可以收窄组织或权限，也可以加上其他权限，包括高风险权限。`--name` 设置这台机器的名称。

默认情况下，CLI 请求 OIDC 的 `openid` 和 `offline_access`，加上面板的默认权限范围。高风险权限范围从不默认请求。需要更多时用 `--scopes`，用逗号或空格分隔；额外的权限在同意页里是未勾选的复选框，勾选后才会授予：

```bash
berth login --panel https://berth.example.com --scopes deploy:approve
```

## 没有浏览器：--device {#device}

适用于 SSH 会话和没有浏览器的机器：

```bash
berth login --panel https://berth.example.com --device
```

在另一台设备上打开打印出的验证地址，并确认页面显示的代码与终端一致。设备登录默认只覆盖一个组织，并显示请求来自哪里。两种流程都在十分钟后超时，可以用 Ctrl-C 取消。被拒绝、过期或超时的请求会以一条说明结束，再运行 `berth login` 即可重新开始。

## 多个面板 {#panels}

第一次登录的面板成为保存的默认面板。之后的命令不带 `--panel` 也会使用它，新开的终端同样如此。登录另一个面板不会改变默认值。

```bash
berth panel list                              # 已保存的登录；current 标出默认面板
berth panel use https://other.example.com     # 切换一次，之后的命令沿用
berth panel current                           # 显示已保存的默认面板
```

这个选择保存在 CLI 配置目录的 `config.json` 里，字段是 `current_panel`，与各面板的凭据分开存放。在 macOS 上是 `~/Library/Application Support/berth/config.json`。所有面板命令都接受 `--config-dir` 或 `BERTH_CONFIG_DIR`。

## 环境变量 {#env}

面板按这个顺序选择：`--panel`，然后 `BERTH_PANEL`，最后是保存的默认值。一次性的 `--panel` 和环境变量都不会改变已保存的选择。

```bash
export BERTH_PANEL=https://berth.example.com   # 可选，覆盖面板
export BERTH_ORG=org_example                   # 可选，默认值
```

`BERTH_PROJECT`、`BERTH_SERVICE` 和 `BERTH_ENV` 的用法相同。组织、项目、服务和环境都用 ID，不用显示名；`--org`、`--project`、`--service` 和 `--env` 缺省时读取这些变量。

取消 `BERTH_PANEL` 即可重新跟随保存的默认值（bash 和 zsh 用 `unset BERTH_PANEL`，fish 的全局变量用 `set -eU BERTH_PANEL`）。

## 退出登录 {#logout}

```bash
berth logout
```

退出时会先在面板上撤销授权，再删除本地凭据。如果连不上面板，凭据会保留以便重试。`berth logout --local` 只删除本地文件，不撤销授权，需要在面板设置里另行撤销。

只接受 HTTPS 的面板地址，本地开发用的回环地址可以用 HTTP。
