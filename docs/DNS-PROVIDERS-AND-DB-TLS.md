# DNS Provider 两级化与数据库外部访问的公共证书

状态：已实现，见 PR #48。实现分五步（见末尾），每步可独立合并。

与本文档方案有出入的地方（T5 实现时核实）：

- §3.2 的 `shared_revoked` 不是一个 HTTP 错误码：它写在证书申请记录的 `error` 字段里（字符串值 `"shared_revoked"`），前端据此显示「平台已取消共享，证书仍在续期」；新错误码只有 `no_provider_for_zone`、`ambiguous_provider`、`shared_name_not_owned`、`certificate_pending`、`publicly_trusted` 这五个（见 docs/API.md 开头的错误码表）。
- §4.2「平台管理员在平台 HTTPS 页打开『数据库证书』开关」：`Config.DBCertificateNeeded` 返回 `bool`，不是枚举；`PUT /platform/https/db-certificate` 的 `status` 完全派生（`off`/`issued`/`pending`/`failed`），不落盘。
- §4.3 的 `.../external-access/dns-check`：数据库所在节点未放置（`host` 还不知道）时返回 `409 conflict`，不是空结果；节点已放置但 DNS 还没解析到位时返回 `200`、`ok: false`。
- §4.3 的 Cloudflare A 记录对账：`DNSRecords` 的 `ListA` 翻页取回整个 zone 下的全部记录（不是按 `name=` 过滤查询），本地按名字匹配 `*.db.<base>` 之下的记录再决定增删，AliDNS/DNSPod 同理。

## 1. 要解决的问题

1. DNS Provider 现在按 **org + project** 存（`store/https.go` `HTTPSConfig{OrgID, ProjectID}`，`certs/projects.go` `SaveDNSProvider(ctx, org, project, …)`）。同一个 Cloudflare token，一个组织十个项目要填十遍、轮换十处；凭据本来就用 org DEK 加密，是组织级的东西。
2. 平台作用域（org、project 都为空）和项目作用域互相看不见。单租户自建时同一个 token 要在两边各存一份。
3. 申请证书要手动挑 Provider，而 `TestDNSProvider` 已经在调 zone 列表接口（Cloudflare `/zones`、AliDNS `DescribeDomains`、DNSPod `DescribeDomainList`），只是只取一页、只判非空。
4. 数据库外部访问的 TLS 是每个库一张自签 CA 证书（`dbexternal/tls.go`），客户端必须下载 `ca.pem`。Cloudflare Workers 一类改不了信任库的客户端连不上。证书不在任何续期循环里，只在部署时检查；代理没有热重载，换证书要替换容器，外部连接中断。

## 2. 目标与非目标

目标：Provider 归属改为平台 / 组织两级；平台 Provider 可按组织勾选共享；申请证书按 zone 自动匹配；数据库外部访问可选用 `*.db.<base domain>` 的公共通配符证书，自动签发、自动续期、代理热重载，每个库一个 `<org-slug>-<service-dns-label>.db.<base domain>` 主机名并自动写 A 记录。

非目标：不改 Traefik 的证书选择规则（除了补 org 隔离）；不做 Provider 类型新增；不改数据库引擎自身的 TLS；自签模式继续存在且仍是默认。

## 3. 作用域模型

| 作用域 | 存储 | 凭据密钥 | 谁管 | 能签什么名字 |
|---|---|---|---|---|
| 平台 | `platform_https`（不变，`id=1`） | KEK，AAD `dns-provider/platform/<id>` | 平台管理员 | 只能是 `--base-domain` 之下的名字（不变） |
| 组织（新） | `org_https(org_id PK, version, data)` | org DEK，AAD purpose `dns-provider`，id `org/<id>` | 组织 owner | 该组织的自定义域名；拒绝 base domain 及其子域、覆盖它的通配符、面板主机名（规则同今天的项目作用域） |
| 项目（删除） | `project_https` 迁移后只读保留一个版本，下个版本删表 | — | — | — |

`HTTPSConfig` 去掉 `ProjectID`，`HTTPSStore` 改为 `OrgHTTPS(ctx)` / `PutOrgHTTPS(ctx, *HTTPSConfig)`，`SystemStore.HTTPSProjects` 改为 `HTTPSOrgs(ctx) ([]string, error)`。`certs` 包所有 `(org, project string)` 签名改为 `(org string)`，`org == ""` 即平台。

`CertificateRequest` 新增 `ProjectID string`（可空）：记录是从哪个项目页发起的，只用于展示和过滤，不参与权限和匹配。

### 3.1 迁移（`0051_org_https.sql` + Go backfill `backfillOrgHTTPS`）

- 建 `org_https`。backfill 按 org 把所有 `project_https` 行合并成一份：
  - Provider 原样搬入，**保留原 id**；新增字段 `LegacyProjectID string`，记录它原来的 project，`providerCredentials` 遇到非空时用旧 AAD（`project+"/"+id`）解密。迁移时拿不到 `secrets.Box`（迁移先于 Box 打开，`main.go:369`），所以不能在迁移里重封。
  - 下次 `SaveDNSProvider` 带新凭据保存时，用新 AAD `org/<id>` 重封并清掉 `LegacyProjectID`。
  - 申请原样搬入，`ProjectID` 填原项目。
  - `DefaultProviderID`：组织级没有默认 Provider（匿名申请靠 zone 匹配），字段保留但不用。
  - 同一个 org 内 Provider 数量可能超过 10 个上限：迁移不裁，上限只在新增时检查。
- **重复合并在运行时做一次**：`certs.Manager` 启动时（放在 `recoverProjectIssuance` 旁）对每个 org 的 Provider 解密、按 `kind + 凭据明文` 的哈希分组，同组保留最早的一个，其余删除并把引用它们的申请改指到保留的那个，审计一条 `https.providers_merged`。只在还存在 `LegacyProjectID` 非空的 Provider 时执行，做完即幂等。
- `core.Certificate` 新增 `OrgID` 已存在（`0028` 加过列）。证书作用域：平台证书 `OrgID==""`；组织证书 `OrgID!="" && ProjectID==""`；历史项目证书 `ProjectID!=""` 保留原样。
- **`core.SelectCertificate` 必须补 org 隔离**（`core/certificate.go:47` 现在只看 `ProjectID != ""`）：平台证书只给 `UsesPlatformCertificate` 的域名；组织证书只给同 `OrgID` 的域名；项目证书只给同 `ProjectID` 的域名。打分不变。加测试：另一个 org 的域名选不到这个 org 的证书。

### 3.2 平台 Provider 共享给组织

- `DNSProvider` 新增 `SharedOrgIDs []string`，只对平台作用域有意义；组织作用域忽略。
- 平台 API `PUT /platform/https/providers` 请求体新增 `shared_org_ids []string`（整体替换；不传不变）；校验每个 id 是存在的 org。
- 组织 `GET /orgs/{org}/https` 的 `providers` 列表追加被共享给它的平台 Provider，条目形如 `{id, name, kind, configured:true, source:"platform", shared:true, zones:[…]}`，不可编辑、不能 test、不返回任何凭据。
- 组织申请可以引用共享的平台 Provider。签发时凭据在**平台作用域**解封（`providerCredentials("", id)`），前提是该 org 在 `SharedOrgIDs` 里。
- **名字限制**：用共享 Provider 时，名字必须等于该组织某个已添加到服务的自定义域名，或是其一层通配符父域（`*.x.com` 覆盖 `a.x.com`）。平台 token 证明的是平台对 zone 的控制，不是租户对名字的控制，所以不允许租户拿它签任意名字。组织自己的 Provider 不加这条限制（和今天一样）。
- 取消共享：该组织**已签出**的证书继续用平台凭据续期（否则证书会悄悄过期），新申请被拒；续期日志里记 `shared_revoked`，平台页证书记录上标出来。再次勾选即恢复。

### 3.3 按 zone 自动匹配

- `DNSProvider` 新增 `Zones []string`、`ZonesAt time.Time`（明文，不是凭据）。
- `SaveDNSProvider` 和 `TestDNSProvider` 成功后刷新 zone 列表（分页取全，上限 500 个 zone，超过记一条 warning）：
  - Cloudflare `GET /zones?per_page=50&page=N`，取 `result[].name`。
  - AliDNS `DescribeDomains` `PageSize=100` 翻页，取 `Domains.Domain[].DomainName`。
  - DNSPod `DescribeDomainList` `Limit=100` `Offset` 翻页，取 `DomainList[].Name`。
  - Route 53 `ListHostedZones`（`Marker` 翻页，只取公有托管区域，去掉末尾点）、DigitalOcean `GET /v2/domains`、Hetzner Cloud `GET /v1/zones`（`page` 翻页）。
- `RequestCertificates(ctx, org, provider, names)` 的 `provider` 变为可选：为空时对每个名字在「组织 Provider + 共享的平台 Provider」里按**最长 zone 后缀匹配**选一个；没匹配到返回 422 `no_provider_for_zone`（带名字），匹配到多个返回 422 `ambiguous_provider`（带候选 id，让前端弹选择）。指定了 `provider` 就按指定的，不校验 zone（zone 列表可能过期）。
- 平台作用域同样支持匹配；「默认 Provider 自动签发」保持不变。

## 4. 数据库外部访问的公共证书

### 4.1 配置

`store.ExternalAccess` 新增 `TLSIssuer string`，取值 `self_signed`（默认，老数据空值视为它）/ `platform`。API `PUT …/external-access` 新增 `tls_issuer`；读接口返回 `tls_issuer`、`host`、`host_source:"platform"`、`tls_hosts:[<主机名>]`。

选 `platform` 的前提，缺一个返回 422 并指明：`--base-domain` 已配置；平台默认 Provider 已设置；`*.db.<base>` 证书已签出（见 4.2，未签出时返回 409 `certificate_pending`，前端显示「等待证书」）；引擎支持 TLS（规则同今天）。

主机名：`<org-slug>-<service-dns-label>.db.<base domain>`。org slug 和 service DNS label 都已经是 DNS 安全的不变量（迁移 0046）。`db` 加入保留的 org slug / 生成域名父标签（旧 org 的 slug 不受 5–8 位限制，`ids.go:53`），已有叫 `db` 的 org 要先改名才能开通。

### 4.2 证书

- 平台作用域自动申请 `*.db.<base domain>`：`ensurePlatformRequests` 在「有任何 `TLSIssuer=platform` 的外部访问」或「平台管理员在平台 HTTPS 页打开『数据库证书』开关」时建立申请，走默认 Provider。证书记录加 `Purpose string`（`""` 为路由证书，`db-external` 为这张），统一证书记录页能看到它。
- 路由渲染只挑有路由 host 的证书（`routing/render.go:612`），`*.db.<base>` 没有路由 host，自然不会推给 Traefik，不需要额外排除。
- 续期走现有 `Sync`（ARI / 剩 1/3 寿命 / 退避），和其他证书一样。`saveCertificate` 之后，对 `Purpose == db-external` 的证书调用 `Manager.Config.OnDBCertificate(ctx, cert)` 钩子（orchestrator 实现，见 4.4）。

### 4.3 DNS A 记录

`certs` 包新增 `DNSRecords` 接口和三家实现（放在 `cloud_dns.go` 旁，复用现有 SDK 客户端）：`UpsertA(ctx, name, ip)`、`DeleteA(ctx, name)`。Cloudflare 用 REST：按 zone 名查 zone id，`GET /zones/{id}/dns_records?type=A&name=`，有则 `PATCH`，无则 `POST`；AliDNS 复用 `AddDomainRecord` / `UpdateDomainRecord` / `DeleteDomainRecord`，`Type=A`；DNSPod `CreateRecord` / `ModifyRecord` / `DeleteRecord`，`RecordType=A`。TTL 60。只允许写 `*.db.<base>` 之下的名字，别的名字直接拒绝（防止误用成通用 DNS 管理）。

触发点：外部访问开通或放置节点变化时 upsert 到 **数据库所在节点** 的公网 IP（`externalHost` 的 IP 形态；`PublicAddress` 是域名时不写 A 记录而是要求运维自己 CNAME，接口返回提示）；关闭或改回自签时删除。`Sync` 每轮对所有 `platform` 模式的外部访问做一次对账（读记录比对，不一致才写）。`…/external-access/dns-check` 新接口比对解析结果和数据库节点的 IP（现有 `paneldomain.CheckDNS` 比对的是 ingress 节点，不能直接用）。

### 4.4 下发与热重载

现状：证书只在容器启动时作为 `RunContainer.files` 推进 `/etc/berth-tls/`，代理用 env 里的指纹判断是否要换容器，三种代理都没有 reload。

改法，不改 proto，用现有 `DatabaseControl` 命令加两个操作（`agent/dbcontrol/control.go`，有 `proxy_primary` 用 exec 写文件再 reload 的先例）：

- `external_tls_rotate`：载荷是和 `tlsProxyFiles` 同样的文件列表（路径限制 `/etc/berth-tls/`，单文件 ≤ 64 KiB，复用 `docker/files.go` 的校验）。agent 用 `CopyToContainer` 写入（不是 shell 拼接），把新私钥加入该容器的脱敏集合（`r.redact`），然后按引擎重载：
  - HAProxy（Redis）：`ContainerKill(USR2)`，它已是 `-W` master-worker 且是 PID1，无损重载。
  - PgBouncer：外部实例是后台进程，对 PID1 发 `SIGHUP` 不够；exec `pkill -HUP -f external.ini`（argv 形式）。PgBouncer 在 SIGHUP 时重新读取配置并重载 TLS 证书，实现时查当前镜像版本的文档确认，不确认就退回「替换容器」。
  - ProxySQL：exec `mysql -h127.0.0.1 -P6042 -uadmin -e "PROXYSQL RELOAD TLS"`（argv 形式，密码走 env/配置文件，不进命令行）。
  - 返回新证书的 sha256 指纹。
- `external_tls_config`：指纹改为**读文件**（`/etc/berth-tls/` 里服务端证书的 sha256），不再读 env，这样热更新后 `ensureProxies` 的比对才能对上，不会再去替换容器。老容器文件也在，兼容。

orchestrator 侧（`deploy`）：

- `externalTLS` 按 `TLSIssuer` 选证书来源：`self_signed` 走现有 `dbexternal.EnsureCertificate`；`platform` 取 `*.db.<base>` 证书（`OpenCertKey`），文件内容：pg `server.crt` = 完整链、`server.key`；mysql `proxysql-cert.pem` = 完整链、`proxysql-key.pem`、`proxysql-ca.pem` = 链里的中间证书（确认 ProxySQL 对该文件的用途，若只用于校验客户端证书则不写）；redis `server.pem` = 完整链 + 私钥。完整链约 4–6 KiB，在 64 KiB 内。
- `OnDBCertificate` 钩子：遍历所有 `TLSIssuer=platform` 且已放置的外部访问，对其代理容器发 `external_tls_rotate`；失败按 5 分钟起退避重试，写服务时间线事件；证书距到期还有 30 天余量，重试来得及。全部成功后不替换容器。
- `deploy` 需要 `BaseDomain` 和证书读取能力：通过 `SetExternalTLSDependencies` 扩展注入（`cmd/berth-panel/main.go:587` 的 marked block）。

### 4.5 客户端看到的

- 连接串：pg `sslmode=verify-full`（不带 `sslrootcert`，用系统根）；mysql `?tls=true`；redis `rediss://<host>:6380`。
- `GET …/external-access/ca.pem`：`platform` 模式返回 404 `publicly_trusted`（文案说明不需要 CA）。
- 老用户：`tls_issuer` 默认 `self_signed`，一切不变。

## 5. API 变化（只增不改）

- 新：`GET /orgs/{org}/https`、`PUT /orgs/{org}/https/providers`、`POST /orgs/{org}/https/providers/{provider}/test`、`POST /orgs/{org}/https/certificates`、`POST /orgs/{org}/https/certificates/{certificate}/retry`。scope：GET `projects:read`，写 `org:admin`。
- 旧 `/orgs/{org}/projects/{project}/https*` 保留一个版本：GET 返回组织视图并把 `scope` 写成 `org`，`certificates` 过滤到 `project_id == {project}` 或为空；写接口转发到组织作用域并把 `ProjectID` 记为 `{project}`。docs 标 deprecated。
- 平台：`PUT /platform/https/providers` 加 `shared_org_ids`；`GET /platform/https/` 的 provider 条目带 `shared_org_ids`、`zones`；加 `PUT /platform/https/db-certificate {enabled}`。
- 外部访问：`tls_issuer`、`host_source:"platform"`、`POST …/external-access/dns-check`。
- 错误码新增：`no_provider_for_zone`、`ambiguous_provider`、`certificate_pending`、`publicly_trusted`、`shared_revoked`。

## 6. Web

- 组织设置新增「HTTPS 证书」页：Provider 列表（自己的可编辑、测试；平台共享的只读标「平台提供」）、申请表单（Provider 下拉默认「自动匹配」，返回 `ambiguous_provider` 时弹候选）。
- 项目设置 → HTTPS 证书页：去掉 Provider 表单，只剩申请表单和本项目的证书列表，Provider 来自组织。
- 平台设置 → Provider：每个 Provider 加「共享给组织」多选；「数据库证书」开关和 `*.db.<base>` 的状态。
- 数据库外部访问面板：证书来源单选（自签 / 平台通配符），`platform` 时显示主机名、DNS 状态（dns-check）、不再显示下载 CA。
- `types.ts` 补 `tls_hosts`、`legacy_plaintext_ports`、`tls_issuer`、`host_source`。mock 和 e2e 同步。

## 7. 兼容与风险

- 迁移是加表加列加 backfill，`project_https` 保留只读一个版本。回滚：新版本未写入 `org_https` 之前可以回退二进制；写入之后回退会丢组织级新增的 Provider/申请。
- 旧项目级凭据靠 `LegacyProjectID` 保持可解密，不动密文。
- 共享平台 Provider 的名字限制是新的安全边界，必须有测试：租户不能用共享 Provider 签不属于它的名字。
- `SelectCertificate` 的 org 隔离是修一个潜在跨租户选证书的缺口，不是新功能，单独一个提交。
- 热重载是新的 agent 操作：失败回退到替换容器（今天的行为），不会比现在更差。PgBouncer 的 SIGHUP 重载 TLS 若在当前镜像版本不成立，PgBouncer 走替换容器，文档写明。
- 自动写 A 记录只限 `*.db.<base>` 之下，Provider token 的 DNS:Edit 权限本来就有。

## 7.1 百度智能云 DNS（`baiducloud`，issue #126）

在 Cloudflare / 阿里云 / DNSPod 之后新增的第四种 Provider，能力与阿里云、DNSPod 一致：DNS-01 TXT、zone 列表（自动匹配）、测试连接、平台默认 Provider 的 `*.db.<base>` 与生成域名 A 记录。

实现：直接使用 lego `baiducloud` Provider 依赖的官方 SDK `github.com/baidubce/bce-sdk-go/services/dns`，接入与阿里云/DNSPod 相同的 `cloudDNS`/`sdkDNS` 适配器（`certs/baidu.go`），而不是 lego 的 `baiducloud.DNSProvider` 本身。原因：lego Provider 固定使用 SDK 默认地址 `http://dns.baidubce.com`（明文 HTTP，签名请求可被中间人重放或篡改应答），不接受 context，清理时删除 zone 内第一条值相同的 TXT。适配器改为 `https://dns.baidubce.com`、每个请求绑定签发 context（10 秒网络超时、关闭 SDK 自带的不可取消重试）、清理按名称/类型/值精确匹配。Baidu 的 `CreateRecord` 不返回记录 ID，所以清理总是走精确查找。默认值：验证 TXT 的 TTL 300 秒（lego 默认值，也是免费版域名允许的最小值）、传播等待 120 秒（与其他 Provider 一致，lego 默认是 60 秒）、轮询 2 秒。DB / 生成域名 A 记录使用固定 TTL 300 秒，不受用户 TTL 设置影响（其他 Provider 用 60 秒，但百度免费版低于 300 会被拒绝）。

高级设置 `ttl`（300–86400 秒，只作用于验证 TXT）与 `propagation_timeout`（30–300 秒）只对 `baiducloud` 有效，与 AK/SK 一起加密保存在凭据载荷中（`DNSCredentials`），所以修改它们要同时重填 AK/SK；只填高级设置不填密钥会返回 400，而不是被静默忽略。轮换密钥时留空的设置保留原值，不会被重置为默认值。`propagation_timeout` 上限 300 秒，是因为整次签发（账号、下单、传播等待、验证、finalize）共用固定的 10 分钟 `orderTimeout`，更长的等待永远无法兑现；`TestBaiduPropagationFitsOrderBudget` 保证上限不超过预算的一半。

### 创建最小权限 AK/SK

1. 用主账号登录百度智能云控制台，进入「多用户访问控制（IAM）」→「用户管理」→「子用户」，新建一个只用于 Berth 的子用户，访问方式只勾选「编程访问」（不需要控制台登录）。
2. 「策略管理」→「创建策略」，按服务选择「智能云解析 DNS」，只授予以下 API 需要的读写权限，资源范围尽量限定为要签证书的域名：
   - `ListZone`：列出域名（测试连接、zone 自动匹配）；
   - `ListRecord`、`CreateRecord`、`DeleteRecord`：写入和清理 `_acme-challenge` TXT；
   - `UpdateRecord`：仅当这个 Provider 是平台默认 Provider、需要维护 `*.db.<base>` 和生成域名的 A 记录时需要。
   如果控制台的自定义策略不能细到单个操作，就授予「智能云解析 DNS」的读写权限，不要授予主账号级或全产品的管理权限。
3. 把策略授权给第 1 步的子用户，在子用户详情页「AccessKey」中创建密钥，复制 Access Key ID 和 Secret Access Key（Secret 只显示一次）。
4. 在 Berth「HTTPS 证书」→「添加 Provider」选择 **Baidu Cloud DNS**，填入两个字段，保存后点「测试」。测试只调用 `ListZone`，通过不代表写权限正确；第一次签发成功才证明写权限。
5. 轮换：在百度控制台为同一子用户新建第二个 AK，Berth 编辑 Provider 同时填写新 AK/SK 保存，签发成功后在控制台禁用并删除旧 AK。

若 `_acme-challenge` 用 CNAME 委派到别的 zone，子用户还需要该委派目标 zone 的上述权限。

## 8. 测试

- store/sqlite + memstore：org_https CAS、迁移 backfill（多项目合并、保留 id、ProjectID 记录）、`HTTPSOrgs`。
- core：`SelectCertificate` 三种作用域隔离。
- certs：zone 翻页与匹配（假 SDK，含百度 `baidu_test.go`）、`ambiguous`/`no_provider`、共享 Provider 的名字限制与取消共享后的续期、运行时重复合并幂等、`*.db.<base>` 自动申请与 `Purpose`、续期后钩子被调、DNS A 记录 upsert/delete/对账（假 SDK）、名字越界拒绝。
- api：组织路由与旧路由别名、scope 表、平台 `shared_org_ids` 校验、外部访问 `tls_issuer` 的前提校验、主机名、URL、ca.pem 404、dns-check。
- agent/dbcontrol：`external_tls_rotate` 三种引擎（假 docker）、文件校验、脱敏集合更新、`external_tls_config` 读文件指纹。
- deploy：`platform` 模式的文件内容、钩子重试、`ensureProxies` 热更新后不替换容器。
- web：vitest（新表单、类型）、e2e（组织页、项目页只剩申请、平台共享多选、外部访问证书来源）。
- Docker 标签：一次真 HAProxy `USR2` 重载后证书变更的握手验证。

## 9. 实施拆分（同一分支，按序提交）

| 步 | 范围 | 目录 | ownership |
|---|---|---|---|
| T1 | store 作用域、迁移与 backfill、memstore、`SelectCertificate` org 隔离、`db` 保留名 | `store/`, `store/sqlite`, `deploy/memstore`, `core` | panel-core / integrator |
| T2 | certs：作用域签名、LegacyProjectID、运行时合并、共享 Provider、zone 匹配、`*.db` 申请与 `Purpose`、钩子、DNS A 记录客户端与对账 | `certs` | orchestrator |
| T3 | api：组织路由与别名、scopes、平台共享、外部访问 `tls_issuer`/主机名/URL/ca.pem/dns-check | `api` | panel-core |
| T4 | agent dbcontrol 两个操作；deploy 的证书来源、钩子、重试、BaseDomain 注入 | `agent/dbcontrol`, `agent/docker`, `deploy`, `databases`, `cmd` marked block | agent-runtime / orchestrator |
| T5 | web 与文档（本文件、PROJECT-HTTPS.md、API.md、ARCHITECTURE） | `web/`, `docs/` | web / integrator |

`internal/panel/dbexternal`、`internal/panel/databases`、`store/https.go` 不在 ownership 表里，本方案按 orchestrator / panel-core 处理，请在 AGENTS.md 补表。
