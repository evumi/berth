# 平台与组织 HTTPS 证书

DNS Provider 和证书申请分两个作用域，都支持下面四种 Provider（见 [DNS-PROVIDERS-AND-DB-TLS.md](DNS-PROVIDERS-AND-DB-TLS.md) 的作用域模型与 §4 数据库外部访问公共证书）：

- **平台 Preview HTTPS**：在「设置 → 平台 → DNS Provider / 证书」配置，只能由平台管理员操作。管理 Berth 自动生成的域名和数据库外部访问的 `*.db.<基础域名>` 通配符证书，凭据保存在独立系统表，使用平台主密钥加密。业务组织不能读取、引用或修改这些 Provider 的凭据，但平台管理员可以把某个 Provider **共享**给指定的组织（见下）。
- **组织 HTTPS 证书**：在「组织设置 → HTTPS 证书」配置，一份凭据供组织下所有项目共用，管理这个组织的自定义域名。组织所有者可以保存凭据、测试连接、申请或重试；其他成员可以查看公开状态。凭据使用组织密钥加密。**项目设置 → HTTPS 证书**页不再提供 Provider 表单，只保留申请表单（结果打上 `project_id` 标签，只用于展示和筛选）和本项目证书列表；Provider 统一在组织设置页管理。

证书记录统一在「设置 → 平台 → 证书」展示，仅平台管理员可查看全局汇总。访问域名、Preview、组织服务和 S3 API / 下载域名共用这一份记录视图，包含签发中、失败、有效期、续期计划及关联域名；同一张通配符不会按每个使用域名重复列出。组织页列出该组织的全部申请（不论来自哪个项目或直接在组织页提交），失败申请可以在原作用域重新提交并重试；汇总页只展示记录，域名页继续显示 TLS 状态与证书详情。统一记录不合并 Provider 凭据，也不改变证书所属作用域或授权范围。

读取接口不返回 DNS 凭据或证书私钥。组织接口拒绝申请 preview 基础域名、其子域以及覆盖保留域名的通配符；生成域名选用证书时忽略组织证书。平台接口只接受 preview 基础域名范围内的申请。面板登录域名仍在平台的「访问域名」区域绑定。

| Provider | 表单凭据 | 权限 |
|---|---|---|
| Cloudflare | API Token | 目标 Zone 的 Zone:Read、DNS:Edit |
| 阿里云 DNS | AccessKey ID + AccessKey Secret | 子账号的 `alidns:DescribeDomains`，目标区域的 `AddDomainRecord`、`DescribeDomainRecords`、`DeleteDomainRecord` |
| 腾讯云 DNSPod | 云 API SecretId + SecretKey | `dnspod:DescribeDomainList`，目标区域的 `CreateRecord`、`DescribeRecordList`、`DeleteRecord` |
| 百度智能云 DNS | IAM 子用户 Access Key ID + Secret Access Key | 智能云解析 DNS 的 `ListZone`，目标区域的 `CreateRecord`、`ListRecord`、`DeleteRecord`（平台默认 Provider 维护 A 记录时另需 `UpdateRecord`）。创建步骤见 [DNS-PROVIDERS-AND-DB-TLS.md §7.1](DNS-PROVIDERS-AND-DB-TLS.md#71-百度智能云-dnsbaiducloudissue-126) |
| Amazon Route 53（美国，全球服务） | IAM 用户 Access Key ID + Secret Access Key（不支持 Session Token） | IAM 动作 `route53:ListHostedZones`、`route53:ListHostedZonesByName`、`route53:ListResourceRecordSets`、`route53:ChangeResourceRecordSets`、`route53:GetChange`。Berth 还会写 A/AAAA/CNAME，所以不要用条件键把写入限制为 TXT；可用资源 ARN 限定到目标托管区域 |
| DigitalOcean DNS（美国） | 个人访问令牌（自定义权限） | 自定义范围令牌，授予 domain 的读取与写入：`domain:read`、`domain:create`、`domain:delete`（Berth 不修改已有记录，无需 `domain:update`） |
| Hetzner DNS（欧盟，经新的 Hetzner Cloud API） | Hetzner Cloud API Token | 持有目标区域的项目中的 Read & Write 令牌（不再使用旧的 dns.hetzner.com API 与其 Token） |

腾讯云使用 `dnspod.tencentcloudapi.com` 云 API，不是 DNSPod 传统 ID/Token API。优先创建只授权所需区域的子账号密钥。区域列表检查可能需要列表权限；测试连接只读取，不会创建 DNS 记录，因此测试通过不等于已验证写权限。

编辑 Provider 时，凭据留空保留原值；阿里云/腾讯云/百度轮换需同时填写两个字段。百度 Provider 另有可选「高级设置」：验证 TXT 的 TTL（300–86400，默认 300 秒）和生效等待超时（30–300，默认 120 秒），与密钥一起加密保存，修改时需重填密钥；轮换密钥时留空则保留原设置。Provider 类型不能就地修改，需新增另一个 Provider。密钥输入默认遮挡，保存、关闭弹窗或切换 Provider 类型后清空。每个 Provider 保存（或测试成功）后刷新一次 DNS zone 列表（Cloudflare `/zones`、阿里云 `DescribeDomains`、DNSPod `DescribeDomainList`、百度 `ListZone`，翻页取全，上限 500 个），用于下面的自动匹配；zone 列表是明文元数据，不是凭据，组织/平台页都会展示。

## 按 zone 自动匹配 Provider

申请证书时 Provider 下拉默认是「自动匹配」：不指定 `provider_id`，后端在这个组织自己的 Provider 和平台共享给它的 Provider 里，按申请名字的 zone 做最长后缀匹配。

- 没有任何 Provider 的 zone 覆盖这个名字：`422 no_provider_for_zone`，提示里带上名字。
- 匹配到多个 Provider（zone 长度相同）：`422 ambiguous_provider`，带 `candidates: [provider_id]`；前端弹出选择框，选一个候选后用显式 `provider_id` 重新提交同一批名字。
- 显式指定了 `provider_id`：跳过 zone 匹配，直接用指定的 Provider（zone 列表可能过期，所以不做校验）。

平台自己的申请走同样的匹配逻辑（"默认 Provider 自动签发"是另一套独立机制，只用于生成域名，见下）。

## 平台 Provider 共享给组织

平台管理员可以在「设置 → 平台 → DNS Provider」把一个 Provider 共享给指定的组织（多选，整体替换式保存），这样组织不用重复填写同一个 Cloudflare/阿里云/腾讯云账号的凭据。

- 共享的 Provider 在组织的 Provider 列表里以 `source: "platform"` 只读展示：看不到凭据，不能编辑，也不能在组织页测试连接（只有平台自己能测）。
- 用共享 Provider 申请证书时，名字必须等于这个组织已经添加到某个服务的自定义域名，或是覆盖它的一层通配符（`*.x.com` 覆盖 `a.x.com`）；否则 `422 shared_name_not_owned`。平台 token 证明的是平台对 zone 的控制权，不是这个组织对任意名字的所有权。组织自己的 Provider 没有这条限制。
- 取消共享（把组织从共享列表里去掉）不影响已经用这个 Provider 签出的证书：它继续用原凭据续期，只是新申请会被拒绝（Provider 从组织的可选列表消失，新请求对应的 `provider_id` 解析不到就 404）。证书记录上会标出「平台已取消共享，证书仍在续期」。再次勾选即恢复可选、消除标记。

## 数据库外部访问的平台证书

平台管理员可以在「设置 → 平台 → DNS Provider」打开「数据库证书」开关：开启后系统会用默认 DNS Provider 自动申请、续期 `*.<基础域名之下的 db 标签>`（即 `*.db.<基础域名>`）通配符证书。数据库的「外部访问」设置里可以把证书来源从默认的「自签」换成「平台通配符证书」：换完之后主机名固定为 `<组织 slug>-<服务 DNS 标签>.db.<基础域名>`，与数据库实际部署在哪个节点无关；客户端不用再下载和信任自签 CA。切换前提：已配置 `--base-domain`、平台默认 DNS Provider 已设置、组织 slug 不是保留字 `db`、引擎支持外部 TLS（MongoDB、libSQL 没有外部 TLS 监听，不能选平台证书）；证书还没签出时返回 `409 certificate_pending`，前端提示「等待证书签出」。详见 [DNS-PROVIDERS-AND-DB-TLS.md](DNS-PROVIDERS-AND-DB-TLS.md) §4。

选择 Provider 后，每行输入一个域名或通配符，每批最多 20 个，每组织最多 200 个申请，平台最多 500 个申请。相同 Provider 的重复域名会跳过；失败或待处理申请可选择另一 Provider 后重新提交同名域名，正在签发或已签发的记录不能通过批量提交改绑，改用下面的「更换 Provider」。

## 更换与删除 Provider

域名的 DNS 托管换了服务商（例如从 DNSPod 迁到 Cloudflare）时，旧 Provider 写的验证 TXT 不再生效，绑定在它上面的证书到期前会续期失败。先添加新 Provider，再用下面任一方式把证书换过去：

- **单张证书**：证书列表每行的「更换 Provider」。已签发的证书状态不变、继续生效，不会立刻重新签发，下次续期起使用新 Provider；失败或等待中的申请会立即用新 Provider 重新排队。正在签发的申请要等这次签发结束（409）。
- **切换平台默认 Provider 时一并换绑**：在「自动签发 Provider」下拉里换成新 Provider，确认框里保留「同时换绑」开关，原默认 Provider 上的证书在同一次写入里全部换到新 Provider。关掉开关则只影响新申请。
- **删除旧 Provider 时指定接替者**：见下。

删除 Provider 需要二次确认，凭据随之永久删除。仍有证书通过它续期（或它是平台默认 Provider）时，必须选择接替的 Provider，这些证书和默认 Provider 一起换过去后才删除；没有其他 Provider 可选时不能删除。平台 Provider 如果还有组织的证书通过共享在用，不能删除（`409 provider_shared_in_use`），需要这些组织先把证书换到别的 Provider；这项检查和删除期间，组织侧新的申请、重试和换绑会排队等待，不会出现指向已删除 Provider 的记录。组织不能删除平台共享进来的 Provider。

换绑不验证新 Provider 的写权限：「测试连接」只读，写权限要到下次签发或续期才会被证明。换绑后证书仍在有效期内，续期失败会照常显示并退避重试。

平台选择「自动签发 Provider」后，系统根据实际生成域名的父域，自动建立通配符申请；新组织出现生成域名时同样生效。只要层级匹配，生产环境的生成域名和 PR preview 域名均复用平台证书。此配置不影响业务组织的自定义域名，组织无需重复添加平台 DNS 凭据（除非用上面的「共享」机制复用平台凭据）。更换默认 Provider 默认只影响新申请，旧申请继续使用原 Provider 续期，除非切换时选择一并换绑（见「更换与删除 Provider」）；关闭自动签发不删除现有证书和续期记录。

例如平台自动生成的服务域名为：

```text
whoami-production.team1.preview.example.com
```

应在平台配置中申请，对应通配符为 `*.team1.preview.example.com`。`*.preview.example.com` 只覆盖一层，不能覆盖上面的两层子域。通配符也不覆盖根域；需要根域时另外填写 `team1.preview.example.com`。权威 DNS 必须由所选 Provider 管理；如果 `_acme-challenge` 使用 CNAME 委派，凭据必须可以管理委派目标区域。

证书状态按「等待 → 签发中 → 下发入口 → 已签发」更新，错误显示失败与下次重试时间。申请期间每 3 秒自动刷新，其余每 30 秒刷新。重试清除该申请的退避，但仍受平台及组织的申请频率限制。签发成功后，相应作用域内匹配的服务域名自动使用证书，不要求重新部署服务；无实例时也保留域名证书配置。新通配符失败时，旧证书继续服务并正常续期。

续期优先采用 CA 返回的建议时间（ARI），否则在有效期约三分之二处开始；例如 90 天证书通常提前约 30 天续期。失败后保留仍有效的旧证书，按 5 分钟起的指数退避重试，最长间隔 24 小时。DNS-01 续期仍需要原 Provider 凭据有效，HTTP-01 续期需要域名与入口验证保持可达。

对象存储的默认地址优先使用 `s3.<团队标识>.<基础域名>`，冲突时为独立源分配带项目/环境的地址。默认地址使用平台证书，自定义 S3 API 域名使用所属组织的证书/Provider。可在存储「管理域名」里添加自定义 API 地址、检查 DNS，并在证书下发完成后设为主地址；旧默认域名继续保留为别名。公开桶的下载域名仍在桶设置中管理，两者共用已有证书管理器和自动续期流程。

一次签发的请求预算为 10 分钟，DNS 传播检查 2 分钟；底层 DNS 解析和清理仍可能额外等待网络期限。阿里云/腾讯云/百度 API 每次网络请求最多 10 秒（百度 Provider 的传播等待按其高级设置，默认 2 分钟，最长 5 分钟），并接收签发的取消信号，清理有独立 1 分钟期限。进程重启后的未完成申请显示中断，并保留 15 分钟租约避免立刻重复下单。清理仅针对本次创建的 TXT ID；创建响应丢失时按名称、TXT 类型、值精确找回。Cloudflare 的 lego 清理失败可能留下过期挑战 TXT，不影响已经签好的证书使用。

组织页列出自己的 Provider 和共享进来的 Provider、本组织全部申请；项目页不再列出任何 Provider 表单，只保留申请与本项目证书列表；服务域名页标明当前证书属于平台还是组织。页面展示的是控制面保存、选用的证书信息。Traefik 使用共享 TLS store；不同组织重叠 SAN 的实际握手选择由 Traefik 决定，这不是独立的每组织 TLS 终止。需要排查实际对外证书时仍应检查对应域名的 TLS 握手。

旧版 `/orgs/{org}/projects/{project}/https...` 接口标记为 deprecated，仍可用：读写同一份组织级配置，GET 按 `project_id` 过滤证书列表并加 `deprecated: true`，POST 证书申请强制把 URL 里的 `{project}` 记成 `project_id`。新客户端应直接用 `/orgs/{org}/https`。

实现依据：[lego DNS Provider](https://go-acme.github.io/lego/dns/)、[阿里云 AddDomainRecord](https://www.alibabacloud.com/help/en/dns/api-alidns-2015-01-09-adddomainrecord)、[腾讯云 CreateRecord](https://cloud.tencent.com/document/api/1427/56180)、[百度智能云 DNS API](https://cloud.baidu.com/doc/BCD/s/pjwvymihl)、[Let’s Encrypt DNS-01](https://letsencrypt.org/docs/challenge-types/#dns-01-challenge)。真实签发需要管理员保存有效凭据；自动化回归使用假的 DNS/ACME，不能代替目标区域的真实签发验证。
