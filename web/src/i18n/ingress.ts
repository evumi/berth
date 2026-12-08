import { pickLang, useLang } from '.'
const zh = {
  title: '升级为入口节点',
  manage: '入口与 DNS',
  description:
    '保留现有服务和 Worker 角色，为此节点增加公网入口。准备完成前，请勿把 DNS 指向此节点。',
  start: '准备入口',
  progress: '入口准备进度',
  running: '进行中',
  completed: '已完成',
  pending: '待执行',
  background:
    '准备在后台继续，关闭窗口不会中断。首次安装和插件下载可能需要几分钟。',
  retry: '重新准备',
  retrying: '重试中',
  close: '关闭',
  check: '检测 DNS',
  loading: '正在读取入口状态…',
  error: '读取失败，请重试。',
  unsupported:
    '请先升级并连接此节点的 Agent。节点需已检测到公网 IP，或配置了实际 IPv4/IPv6 地址。',
  phases: {
    preparing: '安装内部 Traefik，启动 Edge',
    plugins: '等待已启用的插件就绪',
    routes: '同步证书和路由',
    opening: '开放公网入口',
    verifying: '验证公网 HTTPS 与应用后端',
    activating: '完成入口接管',
    rolling_back: '关闭未通过验证的入口',
    ready: '入口已就绪',
    failed: '准备失败',
  } as Record<string, string>,
  readySummary: (n: number, m: number) =>
    `入口已就绪：${n} 个域名可以切换，${m} 个暂时不能。`,
  readyExplain:
    '"入口已就绪"指此节点的公网 HTTPS 和面板中转已通过验证。每个域名还要单独验证：此节点能否访问它背后的每个实例。',
  recheck: '重新检测后端',
  rechecking: '正在检测后端…',
  checkedAt: (at: string) => `后端检测时间：${at}`,
  neverChecked: '后端尚未检测',
  dns: 'DNS 配置建议',
  blockedTitle: '暂时不能切换的域名',
  blockedHint:
    '这些域名背后没有此节点能访问的实例。切换它们会导致访问失败。先按提示处理，再重新检测后端。',
  backend: {
    served: '后端可达',
    partial: '部分后端可达',
    unserved: '后端不可达',
    unchecked: '后端未检测',
  } as Record<string, string>,
  partialWarning:
    '只有部分实例能从此节点访问。可以切换，但这个域名在此节点上只有部分容量。',
  placement: { local: '服务在此节点运行', region: '服务在此节点的地域运行', remote: '服务在其他地域' } as Record<string, string>,
  remoteWarning: (nodes: string) => `这个服务只在 ${nodes} 运行，不在此节点的地域。把域名指向这里可以访问，但每个请求都要跨地域转发；更合适的做法是指向离服务近的入口。`,
  reasons: {
    loopback_on_node: '实例发布在其他节点的 127.0.0.1 上，只有那个节点能访问',
    unreachable: '此节点无法连接到实例',
    unhealthy: '连接成功，但健康检查失败',
    agent_unavailable: '此节点的 Agent 没有响应检测',
  } as Record<string, string>,
  hints: {
    migrateRolling: (service: string, node: string) =>
      `迁移 ${service}：在节点 ${node} 上用网状网络地址重建这个实例，其他实例继续提供服务。`,
    migrateRestart: (service: string, node: string) =>
      `迁移 ${service}：在节点 ${node} 上重建它唯一的副本。重启期间服务会停止一次。`,
    noMesh: (service: string, node: string) =>
      `节点 ${node} 本身没有网状网络地址（未设置 --backend-ip）。先配置，再迁移 ${service}。`,
    unreachable: (node: string) =>
      `检查节点 ${node} 的网状网络策略和防火墙，然后重新检测。`,
    unhealthy: '检查服务的健康检查路径和实例日志，然后重新检测。',
    agent_unavailable: '检查此节点 Agent 的连接，然后重新检测。',
  },
  migrate: (service: string) => `迁移 ${service}`,
  migrating: (service: string) => `正在迁移 ${service}…`,
  migrateConfirmTitle: (service: string) => `迁移 ${service}？`,
  migrateConfirmBody: (service: string) =>
    `${service} 只运行一个副本并使用数据卷。迁移会先停止它，再用网状网络地址重建。重启期间服务不可用。`,
  migrateConfirm: '停止并迁移',
  migrateQueued: (service: string) => `已开始迁移 ${service}。完成后会自动重新检测后端。`,
  migrateDone: (service: string) => `${service} 迁移完成，正在重新检测后端。`,
  migrateFailed: (service: string) => `${service} 迁移失败。旧实例继续提供服务，详情见部署记录。`,
  migrateUnavailable: '没有可以迁移的实例。',
  replicasNote:
    '一个服务的多个副本不代表它运行在多个节点上，也不提供跨节点的高可用。副本可能都在同一个节点。',
  blockedMembers: '阻止此泛域名切换的域名',
  noRecordForBlocked: '这些域名切换后才会给出泛域名记录。',
  covered: '可由此泛域名覆盖的域名',
  coveredHint:
    '通常无需逐条添加这些域名。已有独立记录会优先于泛域名生效；若要切换到此节点，请修改对应记录。检测 DNS 时仍会逐个核对实际解析。',
  coveredMismatch:
    '部分域名未解析到此节点，请展开核对；仅在计划切换这些域名时修改 DNS。',
  type: '类型',
  value: '目标地址',
  hint: '只配置希望通过此节点访问的域名。优先使用下列泛域名，无需重复添加其覆盖的应用域名；未被覆盖的面板域名、自定义域名按需单独配置。已有记录请修改，不要重复添加。',
  proxy:
    'Cloudflare 橙云会隐藏源站 IP，检测到代理不代表源站已指向此节点。请在 Cloudflare 核对记录内容，并使用 Full (strict)。',
  migration:
    '此节点可以转发面板请求；面板数据库、密钥和 Headscale 仍在原控制节点。迁移控制面需另外执行备份、单写者切换及端点更新。',
  commands: '查看 DNS 命令',
  cf: 'Cloudflare 添加记录命令',
  cfHint:
    '仅用于添加不存在的直连记录。在终端设置 CF_ZONE_ID 和 CF_API_TOKEN；已有同名记录请在 DNS 控制台修改，勿重复创建。开启橙云请在控制台操作。',
  dnsOverall: {
    incomplete: 'DNS 检测未完成：部分域名查询失败或未检测，无法得出结论。请重新检测。',
    mismatch: 'DNS 检测完成：部分域名没有记录或指向其他地址。',
    proxied: 'DNS 检测完成：其余域名都指向此节点，但经 Cloudflare 代理的域名无法核对源站。',
    pointing: 'DNS 检测完成：所有域名都指向此节点。',
  } as Record<string, string>,
  dnsCounts: (s: {
    total: number
    points_to_node: number
    proxy: number
    other_target: number
    missing: number
    lookup_failed: number
    unchecked: number
  }) =>
    [
      `共 ${s.total} 个域名`,
      `指向此节点 ${s.points_to_node}`,
      s.proxy ? `Cloudflare 代理 ${s.proxy}` : '',
      s.other_target ? `指向其他地址 ${s.other_target}` : '',
      s.missing ? `没有记录 ${s.missing}` : '',
      s.lookup_failed ? `查询失败 ${s.lookup_failed}` : '',
      s.unchecked ? `未检测 ${s.unchecked}` : '',
    ]
      .filter(Boolean)
      .join(' · '),
  states: {
    unchecked: '尚未检测',
    missing: '没有记录',
    lookup_failed: '查询失败',
    points_to_node: '包含此节点',
    other_target: '指向其他地址',
    cloudflare_proxy: 'Cloudflare 代理 · 源站待核对',
  } as Record<string, string>,
}
const en: typeof zh = {
  title: 'Promote to ingress',
  manage: 'Ingress and DNS',
  description:
    'Keep existing services and the Worker role while adding a public ingress. Do not point DNS here until preparation completes.',
  start: 'Prepare ingress',
  progress: 'Ingress preparation progress',
  running: 'In progress',
  completed: 'Completed',
  pending: 'Pending',
  background:
    'Preparation continues in the background if you close this window. Initial installation and plugin downloads may take a few minutes.',
  retry: 'Retry preparation',
  retrying: 'Retrying',
  close: 'Close',
  check: 'Check DNS',
  loading: 'Loading ingress status…',
  error: 'Could not load status. Please retry.',
  unsupported:
    'Upgrade and connect this node’s Agent first. The node needs a detected or explicitly configured public IPv4/IPv6 address.',
  phases: {
    preparing: 'Install private Traefik and start Edge',
    plugins: 'Wait for enabled plugins',
    routes: 'Synchronize certificates and routes',
    opening: 'Open public ingress',
    verifying: 'Verify public HTTPS and application backends',
    activating: 'Finalize ingress activation',
    rolling_back: 'Close unverified public ingress',
    ready: 'Ingress ready',
    failed: 'Preparation failed',
  },
  readySummary: (n: number, m: number) =>
    `Ingress ready: ${n} hostname${n === 1 ? '' : 's'} can be switched, ${m} cannot yet.`,
  readyExplain:
    '"Ingress ready" means this node’s public HTTPS and panel relay passed verification. Each hostname is verified separately: can this node reach every instance behind it?',
  recheck: 'Re-check backends',
  rechecking: 'Checking backends…',
  checkedAt: (at: string) => `Backends checked at ${at}`,
  neverChecked: 'Backends not checked yet',
  dns: 'DNS configuration suggestions',
  blockedTitle: 'Hostnames that cannot be switched yet',
  blockedHint:
    'No instance behind these hostnames is reachable from this node. Switching them would make them fail. Follow the hint, then re-check backends.',
  backend: {
    served: 'Backends reachable',
    partial: 'Some backends reachable',
    unserved: 'Backends unreachable',
    unchecked: 'Backends not checked',
  },
  partialWarning:
    'Only some instances are reachable from this node. The hostname can be switched, with reduced capacity on this node.',
  placement: { local: 'Runs on this node', region: 'Runs in this node’s region', remote: 'Runs in another region' } as Record<string, string>,
  remoteWarning: (nodes: string) => `This service runs only on ${nodes}, outside this node’s region. Pointing the hostname here works, and every request crosses regions; an ingress near the service is the better target.`,
  reasons: {
    loopback_on_node: 'The instance is published on 127.0.0.1 of another node, which only that node can reach',
    unreachable: 'This node could not connect to the instance',
    unhealthy: 'Connected, but the health check failed',
    agent_unavailable: 'This node’s Agent did not answer the check',
  },
  hints: {
    migrateRolling: (service: string, node: string) =>
      `Migrate ${service}: the instance is recreated on node ${node} with the mesh address while the other instances keep serving.`,
    migrateRestart: (service: string, node: string) =>
      `Migrate ${service}: its single copy is recreated on node ${node}. The service stops once during the restart.`,
    noMesh: (service: string, node: string) =>
      `Node ${node} itself has no mesh backend address (--backend-ip not set). Configure it, then migrate ${service}.`,
    unreachable: (node: string) =>
      `Check the mesh policy and the firewall on node ${node}, then re-check.`,
    unhealthy: 'Check the service’s health path and the instance logs, then re-check.',
    agent_unavailable: 'Check this node’s Agent connection, then re-check.',
  },
  migrate: (service: string) => `Migrate ${service}`,
  migrating: (service: string) => `Migrating ${service}…`,
  migrateConfirmTitle: (service: string) => `Migrate ${service}?`,
  migrateConfirmBody: (service: string) =>
    `${service} runs one copy and keeps its data in volumes. Migrating stops it first, then recreates it with the mesh address. The service is unavailable during the restart.`,
  migrateConfirm: 'Stop and migrate',
  migrateQueued: (service: string) => `Migration of ${service} started. Backends are re-checked when it finishes.`,
  migrateDone: (service: string) => `${service} migrated. Re-checking backends.`,
  migrateFailed: (service: string) => `Migration of ${service} failed. The previous instances keep serving; see the deployment.`,
  migrateUnavailable: 'No instance can be migrated.',
  replicasNote:
    'Several replicas of a service do not mean it runs on more than one node, and do not give cross-node high availability. They may all be on one node.',
  blockedMembers: 'Hostnames blocking this wildcard',
  noRecordForBlocked: 'The wildcard record is suggested once these hostnames can be switched.',
  covered: 'Hostnames this wildcard can cover',
  coveredHint:
    'These hostnames usually need no separate records. Existing explicit records take precedence; update them if moving these hostnames here. Check DNS still verifies each hostname individually.',
  coveredMismatch:
    'Some hostnames do not resolve to this node. Expand to review; change DNS only for hostnames you intend to move.',
  type: 'Type',
  value: 'Target address',
  hint: 'Configure only the hostnames you want to serve through this node. Prefer the suggested wildcards without adding duplicate application records. Configure uncovered panel and custom domains separately as needed. Edit existing records instead of adding duplicates.',
  proxy:
    'Cloudflare orange cloud hides origin addresses. Detecting a proxy does not verify the origin. Check each record’s content in Cloudflare and use Full (strict).',
  migration:
    'This node can forward panel requests. The panel database, keys and Headscale remain on the original control node. Moving the control plane requires a separate backup, single-writer handoff and endpoint update.',
  commands: 'DNS commands',
  cf: 'Cloudflare add-record command',
  cfHint:
    'Only for new DNS-only records. Set CF_ZONE_ID and CF_API_TOKEN in your terminal. Edit existing records in your DNS console instead of creating duplicates. Enable orange cloud in the console if needed.',
  dnsOverall: {
    incomplete:
      'DNS check incomplete: some lookups failed or did not run, so there is no conclusion. Check again.',
    mismatch: 'DNS check complete: some hostnames have no record or point elsewhere.',
    proxied:
      'DNS check complete: the other hostnames point to this node, but the origin of those behind the Cloudflare proxy cannot be verified.',
    pointing: 'DNS check complete: every hostname points to this node.',
  },
  dnsCounts: (s) =>
    [
      `${s.total} hostname${s.total === 1 ? '' : 's'}`,
      `${s.points_to_node} pointing to this node`,
      s.proxy ? `${s.proxy} behind the Cloudflare proxy` : '',
      s.other_target ? `${s.other_target} pointing elsewhere` : '',
      s.missing ? `${s.missing} without a record` : '',
      s.lookup_failed ? `${s.lookup_failed} lookup${s.lookup_failed === 1 ? '' : 's'} failed` : '',
      s.unchecked ? `${s.unchecked} not checked` : '',
    ]
      .filter(Boolean)
      .join(' · '),
  states: {
    unchecked: 'Not checked',
    missing: 'No record',
    lookup_failed: 'Lookup failed',
    points_to_node: 'Includes this node',
    other_target: 'Other address',
    cloudflare_proxy: 'Cloudflare proxy · verify origin',
  },
}
const ja: typeof zh = {
  title: 'Ingress ノードへ昇格',
  manage: 'Ingress と DNS',
  description:
    '既存のサービスと Worker ロールを維持したまま、このノードにパブリック Ingress を追加します。準備が完了するまで DNS をこのノードへ向けないでください。',
  start: 'Ingress を準備',
  progress: 'Ingress 準備の進捗',
  running: '進行中',
  completed: '完了',
  pending: '待機中',
  background:
    'このウィンドウを閉じても準備はバックグラウンドで継続します。初回インストールやプラグインのダウンロードには数分かかる場合があります。',
  retry: '準備を再試行',
  retrying: '再試行中',
  close: '閉じる',
  check: 'DNS を確認',
  loading: 'Ingress の状態を読み込み中…',
  error: '状態を読み込めませんでした。再試行してください。',
  unsupported:
    '先にこのノードの Agent をアップグレードして接続してください。検出済みまたは明示的に設定されたパブリック IPv4/IPv6 アドレスが必要です。',
  phases: {
    preparing: '内部 Traefik をインストールし Edge を起動',
    plugins: '有効なプラグインの準備を待機',
    routes: '証明書とルートを同期',
    opening: 'パブリック Ingress を開放',
    verifying: 'パブリック HTTPS とアプリバックエンドを検証',
    activating: 'Ingress の有効化を完了',
    rolling_back: '未検証のパブリック Ingress をクローズ',
    ready: 'Ingress 準備完了',
    failed: '準備失敗',
  },
  readySummary: (n: number, m: number) =>
    `Ingress 準備完了: ${n} 件のホスト名は切り替え可能、${m} 件はまだ切り替えできません。`,
  readyExplain:
    '「Ingress 準備完了」は、このノードのパブリック HTTPS とパネル中継が検証を通過したことを意味します。各ホスト名は個別に検証され、このノードから背後の各インスタンスへ到達できるかを確認します。',
  recheck: 'バックエンドを再確認',
  rechecking: 'バックエンドを確認中…',
  checkedAt: (at: string) => `バックエンド確認時刻: ${at}`,
  neverChecked: 'バックエンド未確認',
  dns: 'DNS 設定の提案',
  blockedTitle: 'まだ切り替えできないホスト名',
  blockedHint:
    'これらのホスト名の背後には、このノードから到達可能なインスタンスがありません。切り替えるとアクセスに失敗します。ヒントに従って対処した後、バックエンドを再確認してください。',
  backend: {
    served: 'バックエンド到達可能',
    partial: '一部バックエンド到達可能',
    unserved: 'バックエンド到達不可',
    unchecked: 'バックエンド未確認',
  },
  partialWarning:
    'このノードから到達できるのは一部のインスタンスのみです。切り替えは可能ですが、このノードでの処理容量が制限されます。',
  placement: { local: 'このノードで稼働', region: 'このノードのリージョンで稼働', remote: '別リージョンで稼働' } as Record<string, string>,
  remoteWarning: (nodes: string) => `このサービスは ${nodes} のみで稼働しており、このノードのリージョン外にあります。ここへホスト名を向けても動作しますが、全リクエストがリージョン間をまたぐため、サービスに近い Ingress へ向けることを推奨します。`,
  reasons: {
    loopback_on_node: 'インスタンスが別ノードの 127.0.0.1 に公開されており、そのノードからしか到達できません',
    unreachable: 'このノードからインスタンスに接続できませんでした',
    unhealthy: '接続できましたが、ヘルスチェックに失敗しました',
    agent_unavailable: 'このノードの Agent が確認に応答しませんでした',
  },
  hints: {
    migrateRolling: (service: string, node: string) =>
      `${service} を移行: 他のインスタンスでサービスを継続しながら、ノード ${node} 上にメッシュアドレスでインスタンスを再作成します。`,
    migrateRestart: (service: string, node: string) =>
      `${service} を移行: ノード ${node} 上に唯一のレプリカを再作成します。再起動中はサービスが一時停止します。`,
    noMesh: (service: string, node: string) =>
      `ノード ${node} にメッシュバックエンドアドレスがありません（--backend-ip 未設定）。設定してから ${service} を移行してください。`,
    unreachable: (node: string) =>
      `ノード ${node} のメッシュポリシーとファイアウォールを確認してから再確認してください。`,
    unhealthy: 'サービスのヘルスチェックパスとインスタンスログを確認してから再確認してください。',
    agent_unavailable: 'このノードの Agent 接続を確認してから再確認してください。',
  },
  migrate: (service: string) => `${service} を移行`,
  migrating: (service: string) => `${service} を移行中…`,
  migrateConfirmTitle: (service: string) => `${service} を移行しますか？`,
  migrateConfirmBody: (service: string) =>
    `${service} はレプリカ 1 つで動作し、ボリュームにデータを保持しています。移行すると一度停止し、メッシュアドレスで再作成します。再起動中はサービスを利用できません。`,
  migrateConfirm: '停止して移行',
  migrateQueued: (service: string) => `${service} の移行を開始しました。完了後にバックエンドを自動で再確認します。`,
  migrateDone: (service: string) => `${service} の移行が完了しました。バックエンドを再確認しています。`,
  migrateFailed: (service: string) => `${service} の移行に失敗しました。既存のインスタンスは引き続き稼働しています。詳細はデプロイ履歴を確認してください。`,
  migrateUnavailable: '移行できるインスタンスがありません。',
  replicasNote:
    'サービスのレプリカが複数あっても、複数ノードに分散しているとは限らず、ノードをまたぐ高可用性は保証されません。すべて同一ノード上で動作している場合があります。',
  blockedMembers: 'このワイルドカードの切り替えを妨げているホスト名',
  noRecordForBlocked: 'これらのホスト名が切り替え可能になってからワイルドカードレコードを提案します。',
  covered: 'このワイルドカードでカバーできるホスト名',
  coveredHint:
    '通常、これらを個別に登録する必要はありません。既存の個別レコードはワイルドカードより優先されるため、このノードへ移す場合は該当レコードを更新してください。DNS 確認では引き続き各ホスト名を個別に検証します。',
  coveredMismatch:
    '一部のホスト名がこのノードに解決されていません。展開して確認し、移行予定のホスト名のみ DNS を変更してください。',
  type: 'タイプ',
  value: 'ターゲットアドレス',
  hint: 'このノード経由で配信したいホスト名のみ設定してください。提案されたワイルドカードを優先し、カバー対象のアプリレコードを重複追加しないでください。カバーされないパネルやカスタムドメインは必要に応じて個別に設定し、既存レコードは重複作成せず編集してください。',
  proxy:
    'Cloudflare のオレンジクラウドはオリジン IP を隠すため、プロキシ検出だけではオリジンがこのノードを指しているか確認できません。Cloudflare 側で各レコードの内容を確認し、Full (strict) を使用してください。',
  migration:
    'このノードはパネルへのリクエストを転送できます。パネルのデータベース、鍵、Headscale は元のコントロールノードに残ります。コントロールプレーン自体の移行には、別途バックアップ、単一ライターの切り替え、エンドポイント更新が必要です。',
  commands: 'DNS コマンド',
  cf: 'Cloudflare レコード追加コマンド',
  cfHint:
    '新規の DNS のみ（プロキシなし）レコード追加専用です。ターミナルで CF_ZONE_ID と CF_API_TOKEN を設定してください。同名の既存レコードは重複作成せず DNS コンソールで編集し、必要ならコンソールからオレンジクラウドを有効化してください。',
  dnsOverall: {
    incomplete:
      'DNS 確認未完了: 一部の名前解決が失敗または未実行のため判定できません。再度確認してください。',
    mismatch: 'DNS 確認完了: レコードがないか、別のアドレスを指しているホスト名があります。',
    proxied:
      'DNS 確認完了: その他のホスト名はこのノードを指していますが、Cloudflare プロキシ経由のホスト名はオリジンを検証できません。',
    pointing: 'DNS 確認完了: すべてのホスト名がこのノードを指しています。',
  },
  dnsCounts: (s) =>
    [
      `全 ${s.total} 件`,
      `このノード向き ${s.points_to_node}`,
      s.proxy ? `Cloudflare プロキシ ${s.proxy}` : '',
      s.other_target ? `別アドレス向き ${s.other_target}` : '',
      s.missing ? `レコードなし ${s.missing}` : '',
      s.lookup_failed ? `名前解決失敗 ${s.lookup_failed}` : '',
      s.unchecked ? `未確認 ${s.unchecked}` : '',
    ]
      .filter(Boolean)
      .join(' · '),
  states: {
    unchecked: '未確認',
    missing: 'レコードなし',
    lookup_failed: '名前解決失敗',
    points_to_node: 'このノードを含む',
    other_target: '別のアドレス',
    cloudflare_proxy: 'Cloudflare プロキシ · オリジン要確認',
  },
}
const es: typeof zh = {
  title: 'Promover a nodo de entrada',
  manage: 'Entrada y DNS',
  description:
    'Mantiene los servicios existentes y el rol Worker mientras añade una entrada pública. No apuntes el DNS a este nodo hasta que finalice la preparación.',
  start: 'Preparar entrada',
  progress: 'Progreso de preparación de entrada',
  running: 'En curso',
  completed: 'Completado',
  pending: 'Pendiente',
  background:
    'La preparación continúa en segundo plano aunque cierres esta ventana. La instalación inicial y la descarga de complementos pueden tardar unos minutos.',
  retry: 'Reintentar preparación',
  retrying: 'Reintentando',
  close: 'Cerrar',
  check: 'Comprobar DNS',
  loading: 'Cargando estado de entrada…',
  error: 'No se pudo cargar el estado. Inténtalo de nuevo.',
  unsupported:
    'Actualiza y conecta primero el Agent de este nodo. El nodo necesita una dirección IPv4/IPv6 pública detectada o configurada explícitamente.',
  phases: {
    preparing: 'Instalar Traefik privado e iniciar Edge',
    plugins: 'Esperar a los complementos activados',
    routes: 'Sincronizar certificados y rutas',
    opening: 'Abrir entrada pública',
    verifying: 'Verificar HTTPS público y backends de aplicaciones',
    activating: 'Finalizar activación de entrada',
    rolling_back: 'Cerrar entrada pública no verificada',
    ready: 'Entrada lista',
    failed: 'Error en la preparación',
  },
  readySummary: (n: number, m: number) =>
    `Entrada lista: ${n} ${n === 1 ? 'nombre de host puede' : 'nombres de host pueden'} migrarse, ${m} todavía no.`,
  readyExplain:
    '«Entrada lista» significa que el HTTPS público y la retransmisión del panel en este nodo pasaron la verificación. Cada nombre de host se verifica por separado: si este nodo puede alcanzar cada instancia detrás de él.',
  recheck: 'Volver a comprobar backends',
  rechecking: 'Comprobando backends…',
  checkedAt: (at: string) => `Backends comprobados el ${at}`,
  neverChecked: 'Backends aún sin comprobar',
  dns: 'Sugerencias de configuración DNS',
  blockedTitle: 'Nombres de host que aún no se pueden migrar',
  blockedHint:
    'Ninguna instancia detrás de estos nombres de host es accesible desde este nodo. Migrarlos haría que fallaran. Sigue la indicación y vuelve a comprobar los backends.',
  backend: {
    served: 'Backends accesibles',
    partial: 'Algunos backends accesibles',
    unserved: 'Backends inaccesibles',
    unchecked: 'Backends sin comprobar',
  },
  partialWarning:
    'Solo algunas instancias son accesibles desde este nodo. El nombre de host se puede migrar, pero con capacidad reducida en este nodo.',
  placement: { local: 'Se ejecuta en este nodo', region: 'Se ejecuta en la región de este nodo', remote: 'Se ejecuta en otra región' } as Record<string, string>,
  remoteWarning: (nodes: string) => `Este servicio solo se ejecuta en ${nodes}, fuera de la región de este nodo. Apuntar aquí el nombre de host funciona, pero cada solicitud cruza regiones; un nodo de entrada cercano al servicio es mejor destino.`,
  reasons: {
    loopback_on_node: 'La instancia está publicada en 127.0.0.1 de otro nodo y solo ese nodo puede alcanzarla',
    unreachable: 'Este nodo no pudo conectarse a la instancia',
    unhealthy: 'Conectado, pero falló la comprobación de estado',
    agent_unavailable: 'El Agent de este nodo no respondió a la comprobación',
  },
  hints: {
    migrateRolling: (service: string, node: string) =>
      `Migrar ${service}: se recrea la instancia en el nodo ${node} con la dirección mesh mientras las demás instancias siguen en servicio.`,
    migrateRestart: (service: string, node: string) =>
      `Migrar ${service}: se recrea su única copia en el nodo ${node}. El servicio se detiene una vez durante el reinicio.`,
    noMesh: (service: string, node: string) =>
      `El nodo ${node} no tiene dirección backend mesh (--backend-ip no configurada). Configúrala y luego migra ${service}.`,
    unreachable: (node: string) =>
      `Revisa la política de la red mesh y el firewall del nodo ${node}, y vuelve a comprobar.`,
    unhealthy: 'Revisa la ruta de comprobación de estado del servicio y los registros de la instancia, y vuelve a comprobar.',
    agent_unavailable: 'Revisa la conexión del Agent de este nodo y vuelve a comprobar.',
  },
  migrate: (service: string) => `Migrar ${service}`,
  migrating: (service: string) => `Migrando ${service}…`,
  migrateConfirmTitle: (service: string) => `¿Migrar ${service}?`,
  migrateConfirmBody: (service: string) =>
    `${service} ejecuta una sola copia y guarda sus datos en volúmenes. La migración la detiene primero y luego la recrea con la dirección mesh. El servicio no estará disponible durante el reinicio.`,
  migrateConfirm: 'Detener y migrar',
  migrateQueued: (service: string) => `Migración de ${service} iniciada. Los backends se volverán a comprobar al terminar.`,
  migrateDone: (service: string) => `${service} migrado. Volviendo a comprobar backends.`,
  migrateFailed: (service: string) => `Falló la migración de ${service}. Las instancias anteriores siguen en servicio; consulta el despliegue.`,
  migrateUnavailable: 'No hay ninguna instancia que se pueda migrar.',
  replicasNote:
    'Tener varias réplicas de un servicio no significa que se ejecute en más de un nodo ni ofrece alta disponibilidad entre nodos. Todas podrían estar en el mismo nodo.',
  blockedMembers: 'Nombres de host que bloquean este comodín',
  noRecordForBlocked: 'El registro comodín se sugerirá cuando estos nombres de host puedan migrarse.',
  covered: 'Nombres de host que cubre este comodín',
  coveredHint:
    'Normalmente no requieren registros separados. Los registros explícitos existentes tienen prioridad; actualízalos si vas a mover estos nombres de host aquí. Comprobar DNS sigue verificando cada nombre de host individualmente.',
  coveredMismatch:
    'Algunos nombres de host no resuelven a este nodo. Despliega para revisarlos; cambia el DNS solo en los que planees mover.',
  type: 'Tipo',
  value: 'Dirección de destino',
  hint: 'Configura solo los nombres de host que quieras servir desde este nodo. Prioriza los comodines sugeridos sin duplicar registros de aplicaciones. Configura por separado los dominios del panel y personalizados no cubiertos. Edita los registros existentes en lugar de duplicarlos.',
  proxy:
    'La nube naranja de Cloudflare oculta las direcciones de origen. Detectar un proxy no verifica el origen. Comprueba el contenido de cada registro en Cloudflare y usa Full (strict).',
  migration:
    'Este nodo puede reenviar solicitudes del panel. La base de datos del panel, las claves y Headscale permanecen en el nodo de control original. Mover el plano de control requiere una copia de seguridad aparte, traspaso de escritor único y actualización de endpoints.',
  commands: 'Comandos DNS',
  cf: 'Comando para añadir registro en Cloudflare',
  cfHint:
    'Solo para nuevos registros DNS sin proxy. Define CF_ZONE_ID y CF_API_TOKEN en tu terminal. Edita los registros existentes en tu consola DNS en vez de crear duplicados. Activa la nube naranja en la consola si lo necesitas.',
  dnsOverall: {
    incomplete:
      'Comprobación DNS incompleta: algunas consultas fallaron o no se ejecutaron, así que no hay conclusión. Vuelve a comprobar.',
    mismatch: 'Comprobación DNS completada: algunos nombres de host no tienen registro o apuntan a otro destino.',
    proxied:
      'Comprobación DNS completada: el resto apunta a este nodo, pero no se puede verificar el origen de los que están tras el proxy de Cloudflare.',
    pointing: 'Comprobación DNS completada: todos los nombres de host apuntan a este nodo.',
  },
  dnsCounts: (s) =>
    [
      `${s.total} ${s.total === 1 ? 'nombre de host' : 'nombres de host'}`,
      `${s.points_to_node} ${s.points_to_node === 1 ? 'apunta a este nodo' : 'apuntan a este nodo'}`,
      s.proxy ? `${s.proxy} tras el proxy de Cloudflare` : '',
      s.other_target ? `${s.other_target} ${s.other_target === 1 ? 'apunta a otro destino' : 'apuntan a otro destino'}` : '',
      s.missing ? `${s.missing} sin registro` : '',
      s.lookup_failed ? `${s.lookup_failed} ${s.lookup_failed === 1 ? 'consulta fallida' : 'consultas fallidas'}` : '',
      s.unchecked ? `${s.unchecked} sin comprobar` : '',
    ]
      .filter(Boolean)
      .join(' · '),
  states: {
    unchecked: 'Sin comprobar',
    missing: 'Sin registro',
    lookup_failed: 'Consulta fallida',
    points_to_node: 'Incluye este nodo',
    other_target: 'Otra dirección',
    cloudflare_proxy: 'Proxy de Cloudflare · verificar origen',
  },
}
export const ingressText = { zh, en, ja, es }

export function useIngressText() {
  return pickLang(useLang(), ingressText)
}
