# 平台与项目 HTTPS 证书

DNS 配置分为两个独立作用域，都支持下面三种 Provider：

- **平台 Preview HTTPS**：在「设置 → 平台」配置，只能由平台管理员操作。管理 Berth 自动生成的域名，凭据保存在独立系统表，使用平台主密钥加密。业务项目不能读取、引用或修改这些 Provider。
- **项目 HTTPS 证书**：在「项目 → 设置 → HTTPS 证书」配置，只管理这个项目的自定义域名。组织所有者可以保存凭据、测试连接、申请或重试；其他成员可以查看公开状态。凭据使用组织密钥和项目/Provider 绑定信息加密。

读取接口不返回 DNS 凭据或证书私钥。项目接口拒绝申请 preview 基础域名、其子域以及覆盖保留域名的通配符；生成域名选用证书时忽略项目证书。平台接口只接受 preview 基础域名范围内的申请。面板登录域名仍在平台的「访问域名」区域绑定。

| Provider | 表单凭据 | 权限 |
|---|---|---|
| Cloudflare | API Token | 目标 Zone 的 Zone:Read、DNS:Edit |
| 阿里云 DNS | AccessKey ID + AccessKey Secret | 子账号的 `alidns:DescribeDomains`，目标区域的 `AddDomainRecord`、`DescribeDomainRecords`、`DeleteDomainRecord` |
| 腾讯云 DNSPod | 云 API SecretId + SecretKey | `dnspod:DescribeDomainList`，目标区域的 `CreateRecord`、`DescribeRecordList`、`DeleteRecord` |

腾讯云使用 `dnspod.tencentcloudapi.com` 云 API，不是 DNSPod 传统 ID/Token API。优先创建只授权所需区域的子账号密钥。区域列表检查可能需要列表权限；测试连接只读取，不会创建 DNS 记录，因此测试通过不等于已验证写权限。

编辑 Provider 时，凭据留空保留原值；阿里云/腾讯云轮换需同时填写两个字段。Provider 类型不能就地修改，需新增另一个 Provider。密钥输入默认遮挡，保存或切到其他浏览器标签后清空。

选择 Provider 后，每行输入一个域名或通配符，每批最多 20 个，每项目最多 50 个申请、平台最多 500 个申请。相同 Provider 的重复域名会跳过；失败或待处理申请可选择另一 Provider 后重新提交同名域名，正在签发或已签发的记录不能通过批量提交改绑。

平台选择「自动签发 Provider」后，系统根据实际生成域名的父域，自动建立通配符申请；新组织出现生成域名时同样生效。只要层级匹配，生产环境的生成域名和 PR preview 域名均复用平台证书。此配置不影响业务项目的自定义域名，项目无需重复添加平台 DNS 凭据。更换默认 Provider 只影响新申请，旧申请继续使用原 Provider 续期；关闭自动签发不删除现有证书和续期记录。

例如平台自动生成的服务域名为：

```text
whoami-production.team1.preview.example.com
```

应在平台配置中申请，对应通配符为 `*.team1.preview.example.com`。`*.preview.example.com` 只覆盖一层，不能覆盖上面的两层子域。通配符也不覆盖根域；需要根域时另外填写 `team1.preview.example.com`。权威 DNS 必须由所选 Provider 管理；如果 `_acme-challenge` 使用 CNAME 委派，凭据必须可以管理委派目标区域。

证书状态按「等待 → 签发中 → 下发入口 → 已签发」更新，错误显示失败与下次重试时间。申请期间每 3 秒自动刷新，其余每 30 秒刷新。重试清除该申请的退避，但仍受平台及组织的申请频率限制。签发成功后，相应作用域内匹配的服务域名自动使用证书，不要求重新部署服务；无实例时也保留域名证书配置。新通配符失败时，旧证书继续服务并正常续期。

一次签发的请求预算为 10 分钟，DNS 传播检查 2 分钟；底层 DNS 解析和清理仍可能额外等待网络期限。阿里云/腾讯云 API 每次网络请求最多 10 秒，并接收签发的取消信号，清理有独立 1 分钟期限。进程重启后的未完成申请显示中断，并保留 15 分钟租约避免立刻重复下单。清理仅针对本次创建的 TXT ID；创建响应丢失时按名称、TXT 类型、值精确找回。Cloudflare 的 lego 清理失败可能留下过期挑战 TXT，不影响已经签好的证书使用。

项目页不列出平台 Provider/申请；服务域名页标明当前证书属于平台或项目。页面展示的是控制面保存、选用的证书信息。Traefik 使用共享 TLS store；不同项目重叠 SAN 的实际握手选择由 Traefik 决定，这不是独立的每项目 TLS 终止。需要排查实际对外证书时仍应检查对应域名的 TLS 握手。

实现依据：[lego DNS Provider](https://go-acme.github.io/lego/dns/)、[阿里云 AddDomainRecord](https://www.alibabacloud.com/help/en/dns/api-alidns-2015-01-09-adddomainrecord)、[腾讯云 CreateRecord](https://cloud.tencent.com/document/api/1427/56180)、[Let’s Encrypt DNS-01](https://letsencrypt.org/docs/challenge-types/#dns-01-challenge)。真实签发需要管理员保存有效凭据；自动化回归使用假的 DNS/ACME，不能代替目标区域的真实签发验证。
