import * as React from 'react'
import { Dialog as D } from 'radix-ui'
import { Maximize2, X } from 'lucide-react'
import { pickLang, useLang, useT } from '@/i18n'

/**
 * Vector architecture diagrams rendered in the Berth documentation portal for fenced
 * `diagram:*` blocks. Styled with light/dark CSS custom properties so themes stay crisp
 * without raster assets or third-party runtimes.
 */
export function DocDiagram({ kind }: { kind: string }) {
  if (kind === 'diagram:otel-architecture') return <OtelArchDiagram />
  if (kind === 'diagram:berth-architecture') return <BerthArchDiagram />
  if (kind === 'diagram:honk-card-styles') return <HonkCardShowcase />
  return null
}

const diagramFrameCopy = {
  zh: { expandAria: '放大查看架构图', expandTitle: '全屏查看大图', expand: '查看大图' },
  en: { expandAria: 'Expand architecture diagram', expandTitle: 'Expand diagram', expand: 'Expand' },
  ja: { expandAria: 'アーキテクチャ図を拡大表示', expandTitle: '図を全画面で表示', expand: '拡大表示' },
  es: { expandAria: 'Ampliar diagrama de arquitectura', expandTitle: 'Ampliar diagrama', expand: 'Ampliar' },
}

function DiagramFrame({
  testId,
  title,
  className = '',
  children,
}: {
  testId: string
  title: string
  className?: string
  children: React.ReactNode
}) {
  const t = useT()
  const frameCopy = pickLang(useLang(), diagramFrameCopy)
  const [expanded, setExpanded] = React.useState(false)

  return (
    <>
      <figure
        className={`group relative my-2 overflow-hidden rounded-xl border border-border-light bg-bg p-3 sm:p-4 ${className}`}
        data-testid={testId}
      >
        <button
          type="button"
          onClick={() => setExpanded(true)}
          aria-label={frameCopy.expandAria}
          title={frameCopy.expandTitle}
          className="absolute right-2.5 top-2.5 z-10 inline-flex items-center gap-1 rounded-md border border-border-light bg-surface/90 px-2 py-1 text-[11px] font-medium text-subtitle shadow-xs backdrop-blur-xs transition-opacity hover:border-border hover:text-title focus-visible:opacity-100 sm:opacity-0 sm:group-hover:opacity-100"
        >
          <Maximize2 className="size-3" />
          <span>{frameCopy.expand}</span>
        </button>
        {children}
      </figure>

      <D.Root open={expanded} onOpenChange={setExpanded}>
        <D.Portal>
          <D.Overlay className="fixed inset-0 z-50 bg-overlay data-[state=open]:animate-fade-in" />
          <D.Content
            aria-describedby={undefined}
            className="fixed inset-4 z-50 flex flex-col overflow-hidden rounded-2xl border border-border bg-surface shadow-modal outline-none sm:inset-8"
          >
            <div className="flex items-center justify-between border-b border-border-light px-4 py-3">
              <D.Title className="text-sm font-medium text-title">{title}</D.Title>
              <button
                type="button"
                onClick={() => setExpanded(false)}
                aria-label={t.common.close}
                className="inline-flex size-7 items-center justify-center rounded-md text-subtitle hover:bg-fill hover:text-title"
              >
                <X className="size-4" />
              </button>
            </div>
            <div className={`flex flex-1 items-center justify-center overflow-auto bg-bg p-4 sm:p-6 ${className}`}>
              <div className="w-full max-w-[1280px]">{children}</div>
            </div>
          </D.Content>
        </D.Portal>
      </D.Root>
    </>
  )
}

function OtelArchDiagram() {
  const zh = useLang() === 'zh'
  const title = zh ? 'Berth OpenTelemetry 双 Unix Socket 断网隔离架构图' : 'Berth OpenTelemetry Dual Unix-Socket Isolated Architecture'

  return (
    <DiagramFrame testId="doc-diagram-otel" title={title}>
      <svg
        viewBox="0 0 760 520"
        role="img"
        aria-label={title}
        className="mx-auto block h-auto w-full select-none"
      >
        <defs>
          <marker id="doc-arr" viewBox="0 0 10 10" refX="8.5" refY="5" markerWidth="6.5" markerHeight="6.5" orient="auto-start-reverse">
            <path d="M 1 1.5 L 8.5 5 L 1 8.5 z" fill="var(--text-description)" />
          </marker>
          <marker id="doc-arr-ok" viewBox="0 0 10 10" refX="8.5" refY="5" markerWidth="6.5" markerHeight="6.5" orient="auto-start-reverse">
            <path d="M 1 1.5 L 8.5 5 L 1 8.5 z" fill="var(--success-fg)" />
          </marker>
          <marker id="doc-arr-info" viewBox="0 0 10 10" refX="8.5" refY="5" markerWidth="6.5" markerHeight="6.5" orient="auto-start-reverse">
            <path d="M 1 1.5 L 8.5 5 L 1 8.5 z" fill="var(--info-fg)" />
          </marker>
        </defs>

        {/* Row 1: App Container -> berth-agent Bridge Gateway */}
        <g>
          <rect x="20" y="18" width="214" height="76" rx="10" fill="var(--surface)" stroke="var(--border)" strokeWidth="1" />
          <circle cx="38" cy="40" r="4" fill="var(--info)" />
          <text x="50" y="44" fontSize="13" fontWeight="600" fill="var(--text-title)" fontFamily="var(--font-sans)">
            {zh ? '业务容器' : 'App Containers'}
          </text>
          <text x="34" y="64" fontSize="10.5" fill="var(--text-description)" fontFamily="var(--font-mono)">
            Docker / Podman · gVisor
          </text>
          <text x="34" y="81" fontSize="10" fill="var(--text-helper)" fontFamily="var(--font-mono)">
            OTEL_EXPORTER_OTLP_*
          </text>
        </g>

        {/* Arrow 1 -> 2 */}
        <line x1="234" y1="56" x2="420" y2="56" stroke="var(--text-description)" strokeWidth="1.5" markerEnd="url(#doc-arr)" />
        <rect x="248" y="33" width="164" height="20" rx="10" fill="var(--surface)" stroke="var(--border-light)" strokeWidth="1" />
        <text x="330" y="46.5" textAnchor="middle" fontSize="9.5" fill="var(--text-subtitle)" fontFamily="var(--font-mono)">
          :7300 HTTP / :7303 gRPC
        </text>
        <text x="330" y="73" textAnchor="middle" fontSize="10" fill="var(--text-helper)" fontFamily="var(--font-sans)">
          {zh ? '环境网桥 · Bearer botel_' : 'Env bridge · Bearer botel_'}
        </text>

        {/* berth-agent bridge gateway */}
        <g>
          <rect x="428" y="18" width="312" height="76" rx="10" fill="var(--surface)" stroke="var(--border)" strokeWidth="1" />
          <circle cx="446" cy="40" r="4" fill="var(--primary)" />
          <text x="458" y="44" fontSize="13" fontWeight="600" fill="var(--text-title)" fontFamily="var(--font-sans)">
            berth-agent {zh ? '网桥网关' : 'Bridge Gateway'}
          </text>
          <text x="442" y="64" fontSize="10.5" fill="var(--text-description)" fontFamily="var(--font-sans)">
            {zh ? '单实例 HMAC 鉴权 · 限流 · 零 OTLP 依赖' : 'Per-instance HMAC auth · rate limits · zero OTLP deps'}
          </text>
          <text x="442" y="81" fontSize="10" fill="var(--text-helper)" fontFamily="var(--font-mono)">
            {zh ? '附加平台校验 X-Berth-* 身份头' : 'Attaches verified X-Berth-* identity headers'}
          </text>
        </g>

        {/* Arrow: berth-agent -> berth-otel (--listen-fd 3) */}
        <path d="M 584 94 L 584 124 L 380 124 L 380 156" fill="none" stroke="var(--success-fg)" strokeWidth="1.5" markerEnd="url(#doc-arr-ok)" />
        <rect x="248" y="113" width="264" height="22" rx="11" fill="var(--success-bg)" stroke="var(--success-border)" strokeWidth="1" />
        <text x="380" y="127.5" textAnchor="middle" fontSize="10" fontWeight="600" fill="var(--success-fg)" fontFamily="var(--font-mono)">
          --listen-fd 3 · otel.sock (Unix FD)
        </text>

        {/* Row 2: Isolated Sandbox Zone (berth-otel) */}
        <rect
          x="44"
          y="164"
          width="672"
          height="128"
          rx="14"
          fill="var(--surface)"
          stroke="var(--success-border)"
          strokeWidth="1.5"
          strokeDasharray="6 4"
        />
        <rect x="64" y="153" width="308" height="20" rx="10" fill="var(--success-bg)" stroke="var(--success-border)" strokeWidth="1" />
        <text x="218" y="166.5" textAnchor="middle" fontSize="9.5" fontWeight="600" fill="var(--success-fg)" fontFamily="var(--font-mono)">
          CLONE_NEWNET · chroot · UID 65534 · cgroup v2
        </text>

        <text x="68" y="196" fontSize="14" fontWeight="600" fill="var(--text-title)" fontFamily="var(--font-mono)">
          berth-otel
        </text>
        <text x="158" y="196" fontSize="11" fill="var(--text-description)" fontFamily="var(--font-sans)">
          {zh ? '完全断网沙箱进程（无网卡、无宿主机文件系统、不含外部 API Key）' : 'Air-gapped sandbox process (loopback-only, no host FS, zero external API keys)'}
        </text>

        {/* 3 internal stages inside berth-otel */}
        <g>
          <rect x="68" y="212" width="198" height="62" rx="8" fill="var(--bg)" stroke="var(--border-light)" strokeWidth="1" />
          <text x="80" y="232" fontSize="11.5" fontWeight="600" fill="var(--text-title)" fontFamily="var(--font-sans)">
            {zh ? '1. 解码与属性锁定' : '1. Decode & Lock'}
          </text>
          <text x="80" y="249" fontSize="10.5" fill="var(--text-description)" fontFamily="var(--font-sans)">
            {zh ? 'protobuf / JSON / gzip 限流' : 'protobuf / JSON / gzip caps'}
          </text>
          <text x="80" y="264" fontSize="10" fill="var(--text-helper)" fontFamily="var(--font-mono)">
            {zh ? '剥离客户端伪造 berth.*' : 'Strip spoofed berth.*'}
          </text>
        </g>

        <line x1="266" y1="243" x2="279" y2="243" stroke="var(--text-helper)" strokeWidth="1.2" markerEnd="url(#doc-arr)" />

        <g>
          <rect x="281" y="212" width="198" height="62" rx="8" fill="var(--bg)" stroke="var(--border-light)" strokeWidth="1" />
          <text x="293" y="232" fontSize="11.5" fontWeight="600" fill="var(--text-title)" fontFamily="var(--font-sans)">
            {zh ? '2. 全信号敏感脱敏' : '2. Secret Redaction'}
          </text>
          <text x="293" y="249" fontSize="10.5" fill="var(--text-description)" fontFamily="var(--font-sans)">
            {zh ? '明文 / base64 / URL / 数值' : 'Plain / b64 / URL / numeric'}
          </text>
          <text x="293" y="264" fontSize="10" fill="var(--text-helper)" fontFamily="var(--font-mono)">
            redact.Redactor → ***
          </text>
        </g>

        <line x1="479" y1="243" x2="492" y2="243" stroke="var(--text-helper)" strokeWidth="1.2" markerEnd="url(#doc-arr)" />

        <g>
          <rect x="494" y="212" width="198" height="62" rx="8" fill="var(--bg)" stroke="var(--border-light)" strokeWidth="1" />
          <text x="506" y="232" fontSize="11.5" fontWeight="600" fill="var(--text-title)" fontFamily="var(--font-sans)">
            {zh ? '3. 聚合与智能留存' : '3. Aggregate & Retain'}
          </text>
          <text x="506" y="249" fontSize="10.5" fill="var(--text-description)" fontFamily="var(--font-sans)">
            {zh ? '1m 40 桶 RED 直方图' : '1m 40-bucket RED histograms'}
          </text>
          <text x="506" y="264" fontSize="10" fill="var(--text-helper)" fontFamily="var(--font-mono)">
            {zh ? '错误/慢链路 100% + 外发批' : '100% err/slow + egress batch'}
          </text>
        </g>

        {/* Dual exit arrows from berth-otel */}
        <line x1="193" y1="292" x2="193" y2="342" stroke="var(--info-fg)" strokeWidth="1.5" markerEnd="url(#doc-arr-info)" />
        <rect x="83" y="305" width="220" height="20" rx="10" fill="var(--info-bg)" stroke="var(--info-border)" strokeWidth="1" />
        <text x="193" y="318.5" textAnchor="middle" fontSize="10" fontWeight="600" fill="var(--info-fg)" fontFamily="var(--font-sans)">
          {zh ? '紧凑 RED 桶 + 留存 Trace 包' : 'Compact RED + retained traces'}
        </text>

        <line x1="567" y1="292" x2="567" y2="342" stroke="var(--text-description)" strokeWidth="1.5" markerEnd="url(#doc-arr)" />
        <rect x="447" y="305" width="240" height="20" rx="10" fill="var(--surface)" stroke="var(--border)" strokeWidth="1" />
        <text x="567" y="318.5" textAnchor="middle" fontSize="9.5" fontWeight="600" fill="var(--text-subtitle)" fontFamily="var(--font-mono)">
          --egress-fd 4 · otel-egress.sock
        </text>

        {/* Row 3 */}
        <g>
          <rect x="20" y="350" width="346" height="62" rx="10" fill="var(--surface)" stroke="var(--border)" strokeWidth="1" />
          <text x="36" y="373" fontSize="12.5" fontWeight="600" fill="var(--text-title)" fontFamily="var(--font-sans)">
            berth-agent {zh ? '批量上送队列' : 'Uplink Queue'}
          </text>
          <text x="36" y="395" fontSize="9.5" fill="var(--text-description)" fontFamily="var(--font-mono)">
            mTLS gRPC · OtelTelemetryBatch · otel-state.json
          </text>
        </g>

        <g>
          <rect x="394" y="350" width="346" height="62" rx="10" fill="var(--surface)" stroke="var(--border)" strokeWidth="1" />
          <text x="410" y="373" fontSize="12.5" fontWeight="600" fill="var(--text-title)" fontFamily="var(--font-sans)">
            berth-agent {zh ? '出站中继 (EgressRelay)' : 'EgressRelay (h2c)'}
          </text>
          <text x="410" y="395" fontSize="9.5" fill="var(--text-description)" fontFamily="var(--font-mono)">
            {zh ? '内存注入 Header · PublicGuard + DialDeny' : 'In-RAM headers · PublicGuard + DialDeny'}
          </text>
        </g>

        <line x1="193" y1="412" x2="193" y2="438" stroke="var(--info-fg)" strokeWidth="1.5" markerEnd="url(#doc-arr-info)" />
        <line x1="567" y1="412" x2="567" y2="438" stroke="var(--text-description)" strokeWidth="1.5" markerEnd="url(#doc-arr)" />

        {/* Row 4 */}
        <g>
          <rect x="20" y="446" width="346" height="58" rx="10" fill="var(--surface)" stroke="var(--info-border)" strokeWidth="1.2" />
          <text x="36" y="468" fontSize="12.5" fontWeight="600" fill="var(--text-title)" fontFamily="var(--font-sans)">
            berth-panel {zh ? '按组织物理分库' : 'Per-Org Isolated Storage'}
          </text>
          <text x="36" y="489" fontSize="9.5" fill="var(--text-description)" fontFamily="var(--font-mono)">
            &lt;DataDir&gt;/otel/&lt;org-slug&gt;/&#123;traces,metrics&#125;.db
          </text>
        </g>

        <g>
          <rect x="394" y="446" width="346" height="58" rx="10" fill="var(--surface)" stroke="var(--border)" strokeWidth="1" />
          <text x="410" y="468" fontSize="12.5" fontWeight="600" fill="var(--text-title)" fontFamily="var(--font-sans)">
            {zh ? '外部平台 / 同组织 Berth 服务' : 'External / In-Berth OTLP Backends'}
          </text>
          <text x="410" y="489" fontSize="9.5" fill="var(--text-description)" fontFamily="var(--font-mono)">
            Axiom · Datadog · Grafana · Jaeger · VictoriaTraces
          </text>
        </g>
      </svg>
    </DiagramFrame>
  )
}

/** Hollow bidirectional vertical arrow matching enterprise architecture blueprints. */
function HollowBiArrow({ cx, y1, y2 }: { cx: number; y1: number; y2: number }) {
  const h = y2 - y1
  const head = Math.min(8, Math.max(5, Math.floor(h * 0.28)))
  const hw = h >= 24 ? 8 : 6.5
  const sw = h >= 24 ? 3.5 : 2.8
  const d = [
    `M ${cx} ${y1}`,
    `L ${cx + hw} ${y1 + head}`,
    `L ${cx + sw} ${y1 + head}`,
    `L ${cx + sw} ${y2 - head}`,
    `L ${cx + hw} ${y2 - head}`,
    `L ${cx} ${y2}`,
    `L ${cx - hw} ${y2 - head}`,
    `L ${cx - sw} ${y2 - head}`,
    `L ${cx - sw} ${y1 + head}`,
    `L ${cx - hw} ${y1 + head}`,
    'Z',
  ].join(' ')
  return <path d={d} fill="var(--arch-arrow-fill)" stroke="var(--arch-arrow-stroke)" strokeWidth="1.15" strokeLinejoin="round" />
}

function ArchChip({
  x,
  y,
  w,
  h,
  label,
  bg,
  fg,
  fontSize = 10.5,
  mono = false,
}: {
  x: number
  y: number
  w: number
  h: number
  label: string
  bg: string
  fg: string
  fontSize?: number
  mono?: boolean
}) {
  return (
    <g>
      <rect x={x} y={y} width={w} height={h} rx="4" fill={bg} />
      <text
        x={x + w / 2}
        y={y + h / 2 + fontSize * 0.34}
        textAnchor="middle"
        fontSize={fontSize}
        fontWeight="500"
        fill={fg}
        fontFamily={mono ? 'var(--font-mono)' : 'var(--font-sans)'}
      >
        {label}
      </text>
    </g>
  )
}

function BerthArchDiagram() {
  const zh = useLang() === 'zh'
  const title = zh ? 'Berth 系统完整架构图' : 'Berth Complete System Architecture'

  const railItems = [
    { label: zh ? '展示层' : 'Client', cy: 71 },
    { label: zh ? '接入层' : 'Ingress', cy: 208 },
    { label: zh ? '服务层' : 'Service', cy: 448 },
    { label: zh ? '数据层' : 'Data', cy: 710 },
  ]

  const clientGroups = [
    {
      x: 122,
      icon: 'web' as const,
      title: 'Web SPA',
      chips: zh
        ? ['TanStack Start', 'React 19', '实时日志·终端', 'OTel 瀑布流']
        : ['TanStack Start', 'React 19', 'Live Logs/TTY', 'OTel Waterfall'],
    },
    {
      x: 451,
      icon: 'cli' as const,
      title: 'CLI / Git',
      chips: zh
        ? ['berth CLI', 'GitHub App', 'Compose 导入', 'PR 预览部署']
        : ['berth CLI', 'GitHub App', 'Compose Import', 'PR Previews'],
    },
    {
      x: 780,
      icon: 'mcp' as const,
      title: 'MCP / API',
      chips: ['MCP Server', 'OAuth 2.1', 'REST /api/v1', 'llms.txt'],
    },
  ]

  const gatewayNodes = [
    {
      cx: 210,
      kind: 'traefik' as const,
      title: 'Traefik v3',
      sub: zh ? 'ACME TLS · SNI 透传' : 'ACME TLS · SNI',
    },
    {
      cx: 409,
      kind: 'edge' as const,
      title: 'Berth Edge',
      sub: 'X-Berth-Id · traceparent',
    },
    {
      cx: 608,
      kind: 'waf' as const,
      title: zh ? '安全策略 / WAF' : 'WAF & Policy',
      sub: 'berth-waf · Preview Gate',
    },
    {
      cx: 807,
      kind: 'auth' as const,
      title: zh ? '访问认证与鉴权' : 'Auth & RBAC',
      sub: 'Session · OAuth · PAT',
    },
    {
      cx: 1006,
      kind: 'lb' as const,
      title: zh ? '原子动态路由' : 'Atomic Routing',
      sub: zh ? '缓存 · RUM · 负载均衡' : 'Cache · RUM · Multi-Node',
    },
  ]

  const leftPillar = [
    { name: 'berth-otel', desc: zh ? 'RED + 链路瀑布' : 'RED + Traces' },
    { name: 'berth-waf', desc: zh ? '边缘规则沙箱' : 'Edge WAF Box' },
    { name: 'Redactor', desc: zh ? '出节点全脱敏' : 'Pre-Egress Mask' },
    { name: 'Audit & Alert', desc: zh ? '审计与告警规则' : 'Audit & Alerts' },
  ]

  const rightPillar = [
    { name: 'Headscale', desc: zh ? 'WireGuard 网格' : 'WireGuard Mesh' },
    { name: 'Registry:2', desc: zh ? '私有镜像分发' : 'Private Registry' },
    { name: 'pluginhost', desc: zh ? '断网沙箱托管' : 'Sandbox Host' },
    { name: 'cgroup v2', desc: zh ? 'CPU / 内存配额' : 'Resource Caps' },
    { name: 'Handoff', desc: zh ? '无损切换代理' : 'Drain Proxy' },
  ]

  const panelChips = zh
    ? ['多租户 OrgStore', '调度与发布编排', 'ACME 证书管理', '加密密钥库 & 审计']
    : ['Tenant OrgStore', 'Deploy Scheduler', 'ACME Certs', 'Secrets & Audit']

  const runtimeRow1 = zh
    ? ['Docker / Podman', 'gVisor (runsc)', '生产构建池', '预览构建池', 'BuildKit Secrets']
    : ['Docker / Podman', 'gVisor (runsc)', 'Prod Build Pool', 'Preview Pool', 'BuildKit Secrets']

  const runtimeRow2 = zh
    ? ['常驻 dataplane', '环境 VIP 转发', '私有桥接 DNS', 'DB 外网 TLS', 'Unix FD 通信']
    : ['Persistent DP', 'Env VIP Proxy', 'Bridge DNS', 'DB Ext TLS', 'Unix FD IPC']

  const capabilityChips = zh
    ? ['Config 配置', 'Valkey KV', 'Queues 队列', 'Cron 定时', 'Alarms 告警', 'berth-moe']
    : ['Config Store', 'Valkey KV', 'Queues', 'Cron Jobs', 'Alarms', 'berth-moe']

  const dataAccessChips = zh
    ? ['Org-Scoped SQL', 'OTel 分库读写', 'EgressRelay', 'SSRF 防护', 'S3 对象代理', 'DB 凭据隔离']
    : ['Org-Scoped SQL', 'OTel Shards', 'EgressRelay', 'SSRF Guard', 'S3 Proxy', 'DB Cred Vault']

  const storageTiles = [
    { kind: 'db' as const, title: 'berth.db', sub: zh ? '主状态库' : 'State DB' },
    { kind: 'otel' as const, title: zh ? 'OTel 分库' : 'OTel DBs', sub: zh ? '按组织遥测' : 'Per-Org' },
    { kind: 'kv' as const, title: 'Valkey KV', sub: zh ? '环境缓存' : 'Env Cache' },
    { kind: 's3' as const, title: 'S3 Storage', sub: zh ? '对象与备份' : 'Objects' },
    { kind: 'reg' as const, title: 'Registry', sub: zh ? '镜像制品' : 'Images' },
    { kind: 'mdb' as const, title: zh ? '托管数据库' : 'Managed DB', sub: 'PG / MySQL' },
  ]

  const dataStrips = [
    {
      label: zh ? '遥测采集' : 'Telemetry',
      chips: zh
        ? ['OTLP :7300', 'gRPC :7303', '1m 40桶 RED', '智能留存']
        : ['OTLP :7300', 'gRPC :7303', '1m RED Hist', 'Smart Retain'],
    },
    {
      label: zh ? '安全隔离' : 'Security',
      chips: zh
        ? ['org_id 隔离', '零 Shell 拼接', '出节点脱敏', 'Fork PR 禁发']
        : ['org_id Scope', 'No Shell Str', 'Egress Redact', 'No Fork Auto'],
    },
    {
      label: zh ? '外发治理' : 'Governance',
      chips: zh
        ? ['按组织 FIFO', 'Axiom/Jaeger', 'DB 定时快照', '可移植导出']
        : ['Per-Org FIFO', 'Axiom/Jaeger', 'DB Snapshots', 'Portable Exp'],
    },
  ]

  return (
    <DiagramFrame testId="doc-diagram-berth" title={title} className="berth-arch-diagram">
      <svg
        viewBox="0 0 1120 790"
        role="img"
        aria-label={title}
        className="mx-auto block h-auto w-full select-none"
      >
        {/* Clean blueprint canvas */}
        <rect x="0" y="0" width="1120" height="790" rx="10" fill="var(--arch-canvas)" />

        {/* Left vertical layer rail */}
        <rect x="14" y="14" width="84" height="762" rx="8" fill="var(--arch-rail-bg)" />
        {railItems.map((item) => (
          <g key={item.label}>
            <rect x="22" y={item.cy - 15} width="68" height="30" rx="5" fill="var(--arch-rail-pill)" />
            <text
              x="56"
              y={item.cy + 4}
              textAnchor="middle"
              fontSize="11.5"
              fontWeight="600"
              fill="var(--arch-rail-fg)"
              fontFamily="var(--font-sans)"
            >
              {item.label}
            </text>
          </g>
        ))}

        {/* ==================== BAND 1: 展示与交互层 ==================== */}
        <rect
          x="110"
          y="14"
          width="996"
          height="114"
          rx="6"
          fill="var(--arch-purple-bg)"
          stroke="var(--arch-purple-border)"
          strokeWidth="1"
          strokeDasharray="4 3"
        />
        <text x="122" y="32" fontSize="11.5" fontWeight="600" fill="var(--arch-text)" fontFamily="var(--font-sans)">
          {zh ? '展示与交互端' : 'Clients & Interfaces'}
        </text>

        {clientGroups.map((grp) => (
          <g key={grp.title}>
            <rect
              x={grp.x}
              y="40"
              width="314"
              height="78"
              rx="6"
              fill="var(--arch-canvas)"
              fillOpacity="0.45"
              stroke="var(--arch-purple-border)"
              strokeWidth="1"
              strokeDasharray="3 2"
            />
            {/* Client group icon */}
            <g transform={`translate(${grp.x + 22}, 48)`}>
              {grp.icon === 'web' && (
                <>
                  <rect x="0" y="2" width="44" height="31" rx="4" fill="#d9ecff" stroke="#3b82f6" strokeWidth="1.5" />
                  <path d="M 8 24 L 17 15 L 24 20 L 35 10" fill="none" stroke="#f59e0b" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" />
                  <line x1="14" y1="38" x2="30" y2="38" stroke="#3b82f6" strokeWidth="2" strokeLinecap="round" />
                  <line x1="22" y1="33" x2="22" y2="38" stroke="#3b82f6" strokeWidth="2" />
                </>
              )}
              {grp.icon === 'cli' && (
                <>
                  <rect x="0" y="2" width="44" height="33" rx="5" fill="#fde6c4" stroke="#e68a1e" strokeWidth="1.5" />
                  <path d="M 10 14 L 18 20 L 10 26" fill="none" stroke="#c25e00" strokeWidth="2.2" strokeLinecap="round" strokeLinejoin="round" />
                  <line x1="22" y1="26" x2="34" y2="26" stroke="#c25e00" strokeWidth="2.2" strokeLinecap="round" />
                </>
              )}
              {grp.icon === 'mcp' && (
                <>
                  <rect x="7" y="1" width="30" height="36" rx="5" fill="#d3f4f8" stroke="#0ea5c6" strokeWidth="1.5" />
                  <circle cx="22" cy="14" r="3.5" fill="#0ea5c6" />
                  <circle cx="14" cy="25" r="2.5" fill="#0284c7" />
                  <circle cx="30" cy="25" r="2.5" fill="#0284c7" />
                  <line x1="22" y1="17.5" x2="15.5" y2="23" stroke="#0ea5c6" strokeWidth="1.4" />
                  <line x1="22" y1="17.5" x2="28.5" y2="23" stroke="#0ea5c6" strokeWidth="1.4" />
                </>
              )}
            </g>
            <text
              x={grp.x + 44}
              y="108"
              textAnchor="middle"
              fontSize="11"
              fontWeight="600"
              fill="var(--arch-text)"
              fontFamily="var(--font-mono)"
            >
              {grp.title}
            </text>

            {/* 2x2 capability chips */}
            {grp.chips.map((chip, ci) => {
              const col = ci % 2
              const row = Math.floor(ci / 2)
              return (
                <ArchChip
                  key={chip}
                  x={grp.x + 88 + col * 112}
                  y={49 + row * 34}
                  w={104}
                  h={26}
                  label={chip}
                  bg="var(--arch-purple-chip)"
                  fg="var(--arch-purple-fg)"
                  fontSize={10.5}
                />
              )
            })}
          </g>
        ))}

        {/* Connector 1 <-> 2 */}
        <HollowBiArrow cx={280} y1={130} y2={160} />
        <text x="298" y="149" fontSize="10.5" fontWeight="500" fill="var(--arch-proto)" fontFamily="var(--font-mono)">
          HTTPS / WSS
        </text>
        <text x="608" y="149" textAnchor="middle" fontSize="10.5" fontWeight="500" fill="var(--arch-proto)" fontFamily="var(--font-sans)">
          {zh
            ? 'RESTful API : JSON / SSE 实时流 · Session + CSRF / OAuth Token'
            : 'RESTful API : JSON / SSE Streams · Session + CSRF / OAuth Token'}
        </text>
        <HollowBiArrow cx={845} y1={130} y2={160} />
        <text x="863" y="149" fontSize="10.5" fontWeight="500" fill="var(--arch-proto)" fontFamily="var(--font-mono)">
          HTTPS / MCP
        </text>

        {/* ==================== BAND 2: 接入与边缘网关层 ==================== */}
        <rect
          x="110"
          y="162"
          width="996"
          height="92"
          rx="6"
          fill="var(--arch-teal-bg)"
          stroke="var(--arch-teal-border)"
          strokeWidth="1"
          strokeDasharray="4 3"
        />
        <text x="122" y="180" fontSize="11.5" fontWeight="600" fill="var(--arch-text)" fontFamily="var(--font-sans)">
          {zh ? '入口与边缘网关' : 'Ingress & Edge Gateway'}
        </text>

        {gatewayNodes.map((node) => (
          <g key={node.title}>
            <g transform={`translate(${node.cx - 20}, 184)`}>
              {node.kind === 'traefik' && (
                <>
                  <circle cx="20" cy="18" r="17" fill="#eb822d" />
                  <path d="M 10 18 L 28 18 M 20 11 L 28 18 L 20 25 M 11 13 L 18 13 M 11 23 L 18 23" fill="none" stroke="#ffffff" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" />
                </>
              )}
              {node.kind === 'edge' && (
                <>
                  <rect x="0" y="3" width="40" height="9" rx="2.5" fill="#e56c24" />
                  <rect x="0" y="14" width="40" height="9" rx="2.5" fill="#ef8736" />
                  <rect x="0" y="25" width="40" height="9" rx="2.5" fill="#2563eb" />
                  <text x="20" y="10" textAnchor="middle" fontSize="6" fill="#ffffff" fontFamily="var(--font-mono)">:80/:443</text>
                  <text x="20" y="21" textAnchor="middle" fontSize="6" fill="#ffffff" fontFamily="var(--font-mono)">X-Berth</text>
                  <text x="20" y="32" textAnchor="middle" fontSize="6" fill="#ffffff" fontFamily="var(--font-mono)">TraceID</text>
                </>
              )}
              {node.kind === 'waf' && (
                <>
                  <rect x="3" y="2" width="34" height="32" rx="8" fill="#dbeafe" stroke="#2563eb" strokeWidth="1.5" />
                  <path d="M 20 8 L 29 12 L 29 19 C 29 24.5 25 28 20 30 C 15 28 11 24.5 11 19 L 11 12 Z" fill="#2563eb" />
                  <path d="M 16.5 18.5 L 19 21 L 24 15.5" fill="none" stroke="#ffffff" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" />
                </>
              )}
              {node.kind === 'auth' && (
                <>
                  <rect x="3" y="2" width="34" height="32" rx="8" fill="#e0e7ff" stroke="#3b82f6" strokeWidth="1.5" />
                  <path d="M 20 7 L 30 11 L 30 19 C 30 25 25.5 29 20 31 C 14.5 29 10 25 10 19 L 10 11 Z" fill="none" stroke="#2563eb" strokeWidth="2" />
                  <line x1="20" y1="12" x2="20" y2="24" stroke="#2563eb" strokeWidth="2" strokeLinecap="round" />
                  <line x1="14" y1="18" x2="26" y2="18" stroke="#2563eb" strokeWidth="2" strokeLinecap="round" />
                </>
              )}
              {node.kind === 'lb' && (
                <>
                  <rect x="3" y="2" width="34" height="32" rx="8" fill="#e0f2fe" stroke="#0ea5e9" strokeWidth="1.5" />
                  <circle cx="20" cy="12" r="3.2" fill="#0ea5e9" />
                  <circle cx="12" cy="24" r="3.2" fill="#0ea5e9" />
                  <circle cx="28" cy="24" r="3.2" fill="#0ea5e9" />
                  <path d="M 18 14.5 L 13.5 21.5 M 22 14.5 L 26.5 21.5 M 15 24 L 25 24" stroke="#0284c7" strokeWidth="1.5" />
                </>
              )}
            </g>
            <text x={node.cx} y="234" textAnchor="middle" fontSize="11" fontWeight="600" fill="var(--arch-text)" fontFamily="var(--font-sans)">
              {node.title}
            </text>
            <text x={node.cx} y="247" textAnchor="middle" fontSize="9.5" fill="var(--arch-subtext)" fontFamily="var(--font-mono)">
              {node.sub}
            </text>
          </g>
        ))}

        {/* Connector 2 <-> 3 */}
        <HollowBiArrow cx={300} y1={256} y2={284} />
        <text x="318" y="274" fontSize="10.5" fontWeight="500" fill="var(--arch-proto)" fontFamily="var(--font-mono)">
          HTTP(S) / SSE
        </text>
        <text x="608" y="274" textAnchor="middle" fontSize="10.5" fontWeight="500" fill="var(--arch-proto)" fontFamily="var(--font-sans)">
          {zh
            ? 'WireGuard Mesh (100.64.0.0/10) · Agent 主动拨号 Panel :7001'
            : 'WireGuard Mesh (100.64.0.0/10) · Agent Dials Panel :7001'}
        </text>
        <HollowBiArrow cx={845} y1={256} y2={284} />
        <text x="863" y="274" fontSize="10.5" fontWeight="500" fill="var(--arch-proto)" fontFamily="var(--font-mono)">
          mTLS gRPC
        </text>

        {/* ==================== BAND 3: 核心服务与节点执行层 ==================== */}
        {/* Left Pillar: 可观测与安全保障 */}
        <rect
          x="110"
          y="286"
          width="116"
          height="324"
          rx="6"
          fill="var(--arch-amber-bg)"
          stroke="var(--arch-amber-border)"
          strokeWidth="1"
          strokeDasharray="4 3"
        />
        <text x="168" y="306" textAnchor="middle" fontSize="11" fontWeight="600" fill="var(--arch-text)" fontFamily="var(--font-sans)">
          {zh ? '可观测与安全' : 'Observability'}
        </text>
        {leftPillar.map((item, idx) => {
          const y = 320 + idx * 70
          return (
            <g key={item.name}>
              <rect x="121" y={y} width="94" height="56" rx="5" fill="var(--arch-amber-chip)" />
              <text x="168" y={y + 24} textAnchor="middle" fontSize="11" fontWeight="600" fill="var(--arch-amber-fg)" fontFamily="var(--font-mono)">
                {item.name}
              </text>
              <text x="168" y={y + 42} textAnchor="middle" fontSize="9.5" fill="var(--arch-amber-fg)" fontFamily="var(--font-sans)">
                {item.desc}
              </text>
            </g>
          )
        })}

        {/* Right Pillar: 网格治理与插件托管 */}
        <rect
          x="990"
          y="286"
          width="116"
          height="324"
          rx="6"
          fill="var(--arch-rose-bg)"
          stroke="var(--arch-rose-border)"
          strokeWidth="1"
          strokeDasharray="4 3"
        />
        <text x="1048" y="306" textAnchor="middle" fontSize="11" fontWeight="600" fill="var(--arch-text)" fontFamily="var(--font-sans)">
          {zh ? '网格与插件托管' : 'Mesh & Plugins'}
        </text>
        {rightPillar.map((item, idx) => {
          const y = 318 + idx * 56
          return (
            <g key={item.name}>
              <rect x="1001" y={y} width="94" height="45" rx="5" fill="var(--arch-rose-chip)" />
              <text x="1048" y={y + 19} textAnchor="middle" fontSize="10.5" fontWeight="600" fill="var(--arch-rose-fg)" fontFamily="var(--font-mono)">
                {item.name}
              </text>
              <text x="1048" y={y + 35} textAnchor="middle" fontSize="9.5" fill="var(--arch-rose-fg)" fontFamily="var(--font-sans)">
                {item.desc}
              </text>
            </g>
          )
        })}

        {/* Center Main Core Stack */}
        <rect
          x="236"
          y="286"
          width="744"
          height="324"
          rx="6"
          fill="var(--arch-canvas)"
          stroke="var(--arch-arrow-stroke)"
          strokeWidth="1"
          strokeDasharray="4 3"
        />

        {/* Sub-band 3A: Control Plane */}
        <rect
          x="248"
          y="296"
          width="720"
          height="52"
          rx="5"
          fill="var(--arch-blue-bg)"
          stroke="var(--arch-blue-border)"
          strokeWidth="1"
          strokeDasharray="3 2"
        />
        <text x="258" y="311" fontSize="10.5" fontWeight="600" fill="var(--arch-text)" fontFamily="var(--font-sans)">
          {zh ? '控制平面（berth-panel）' : 'Control Plane (berth-panel)'}
        </text>
        {panelChips.map((chip, idx) => (
          <ArchChip
            key={chip}
            x={260 + idx * 176}
            y={318}
            w={166}
            h={24}
            label={chip}
            bg="var(--arch-blue-chip)"
            fg="var(--arch-blue-fg)"
            fontSize={10.5}
          />
        ))}

        {/* Mini connector 3A <-> 3B */}
        <HollowBiArrow cx={396} y1={349} y2={365} />
        <text x="608" y="361" textAnchor="middle" fontSize="9.5" fill="var(--arch-proto)" fontFamily="var(--font-sans)">
          {zh ? '双向 mTLS gRPC · 部署密钥仅经内存下发' : 'Mutual-TLS gRPC · Deploy secrets in RAM only'}
        </text>
        <HollowBiArrow cx={820} y1={349} y2={365} />

        {/* Sub-band 3B: Node Runtime & Build */}
        <rect
          x="248"
          y="366"
          width="720"
          height="90"
          rx="5"
          fill="var(--arch-green-bg)"
          stroke="var(--arch-green-border)"
          strokeWidth="1"
        />
        <text x="258" y="381" fontSize="10.5" fontWeight="600" fill="var(--arch-text)" fontFamily="var(--font-sans)">
          {zh ? '节点执行与构建引擎（berth-agent · buildkitd · dataplane）' : 'Node Runtime & Build Engine (berth-agent · buildkitd · dataplane)'}
        </text>
        {runtimeRow1.map((chip, idx) => (
          <ArchChip
            key={chip}
            x={260 + idx * 141}
            y={389}
            w={132}
            h={25}
            label={chip}
            bg="var(--arch-green-chip)"
            fg="var(--arch-green-fg)"
            fontSize={10.5}
          />
        ))}
        {runtimeRow2.map((chip, idx) => (
          <ArchChip
            key={chip}
            x={260 + idx * 141}
            y={422}
            w={132}
            h={25}
            label={chip}
            bg="var(--arch-green-chip)"
            fg="var(--arch-green-fg)"
            fontSize={10.5}
          />
        ))}

        {/* Mini connector 3B <-> 3C */}
        <HollowBiArrow cx={396} y1={457} y2={473} />
        <text x="608" y="469" textAnchor="middle" fontSize="9.5" fill="var(--arch-proto)" fontFamily="var(--font-mono)">
          {zh ? '环境网桥网关 (:7300–:7303) · 单实例 HMAC 鉴权' : 'Env Bridge (:7300–:7303) · Per-instance HMAC'}
        </text>
        <HollowBiArrow cx={820} y1={457} y2={473} />

        {/* Sub-band 3C: Platform Capabilities */}
        <rect
          x="248"
          y="474"
          width="720"
          height="52"
          rx="5"
          fill="var(--arch-sky-bg)"
          stroke="var(--arch-sky-border)"
          strokeWidth="1"
        />
        <text x="258" y="489" fontSize="10.5" fontWeight="600" fill="var(--arch-text)" fontFamily="var(--font-sans)">
          {zh ? '平台基础能力' : 'Platform Capabilities'}
        </text>
        {capabilityChips.map((chip, idx) => (
          <ArchChip
            key={chip}
            x={260 + idx * 117}
            y={496}
            w={109}
            h={24}
            label={chip}
            bg="var(--arch-sky-chip)"
            fg="var(--arch-sky-fg)"
            fontSize={10}
          />
        ))}

        {/* Mini connector 3C <-> 3D */}
        <HollowBiArrow cx={396} y1={527} y2={545} />
        <text x="608" y="540" textAnchor="middle" fontSize="9.5" fill="var(--arch-proto)" fontFamily="var(--font-sans)">
          {zh ? '按组织物理隔离访问 / EgressRelay + PublicGuard 出站保护' : 'Per-Org Isolated Access / EgressRelay + PublicGuard'}
        </text>
        <HollowBiArrow cx={820} y1={527} y2={545} />

        {/* Sub-band 3D: Data Access & Egress Relay */}
        <rect
          x="248"
          y="546"
          width="720"
          height="52"
          rx="5"
          fill="var(--arch-teal-bg)"
          stroke="var(--arch-teal-border)"
          strokeWidth="1"
        />
        <text x="258" y="561" fontSize="10.5" fontWeight="600" fill="var(--arch-text)" fontFamily="var(--font-sans)">
          {zh ? '数据访问与出站中继层' : 'Data Access & Egress Relay'}
        </text>
        {dataAccessChips.map((chip, idx) => (
          <ArchChip
            key={chip}
            x={260 + idx * 117}
            y={568}
            w={109}
            h={24}
            label={chip}
            bg="var(--arch-teal-chip)"
            fg="var(--arch-teal-fg)"
            fontSize={10}
          />
        ))}

        {/* Connector 3 <-> 4 */}
        <HollowBiArrow cx={396} y1={612} y2={642} />
        <text x="608" y="631" textAnchor="middle" fontSize="10" fontWeight="500" fill="var(--arch-proto)" fontFamily="var(--font-sans)">
          {zh
            ? 'SQLite WAL / PostgreSQL · 按组织 OTel 分库 · S3 / 镜像仓库 · 托管 DB TLS'
            : 'SQLite WAL / PostgreSQL · Per-Org OTel DBs · S3 / Registry · Managed DB TLS'}
        </text>
        <HollowBiArrow cx={820} y1={612} y2={642} />

        {/* ==================== BAND 4: 数据与持久化层 ==================== */}
        <rect
          x="110"
          y="644"
          width="996"
          height="132"
          rx="6"
          fill="var(--arch-teal-bg)"
          stroke="var(--arch-teal-border)"
          strokeWidth="1"
          strokeDasharray="4 3"
        />
        <text x="122" y="662" fontSize="11.5" fontWeight="600" fill="var(--arch-text)" fontFamily="var(--font-sans)">
          {zh ? '数据与持久化管理' : 'Data & Persistence Layer'}
        </text>

        {/* Left 6 storage icon tiles */}
        {storageTiles.map((tile, idx) => {
          const x = 122 + idx * 86
          return (
            <g key={tile.title}>
              <rect
                x={x}
                y="674"
                width="78"
                height="88"
                rx="5"
                fill="var(--arch-card-bg)"
                stroke="var(--arch-card-border)"
                strokeWidth="1"
              />
              <g transform={`translate(${x + 21}, 682)`}>
                {tile.kind === 'db' && (
                  <>
                    <ellipse cx="18" cy="7" rx="14" ry="5" fill="#60a5fa" stroke="#1d4ed8" strokeWidth="1.2" />
                    <path d="M 4 7 L 4 27 C 4 30 10.3 32 18 32 C 25.7 32 32 30 32 27 L 32 7" fill="#3b82f6" stroke="#1d4ed8" strokeWidth="1.2" />
                    <path d="M 4 17 C 4 20 10.3 22 18 22 C 25.7 22 32 20 32 17" fill="none" stroke="#dbeafe" strokeWidth="1.2" />
                  </>
                )}
                {tile.kind === 'otel' && (
                  <>
                    <ellipse cx="18" cy="7" rx="14" ry="4.5" fill="#2dd4bf" stroke="#0f766e" strokeWidth="1.2" />
                    <path d="M 4 7 L 4 27 C 4 29.8 10.3 32 18 32 C 25.7 32 32 29.8 32 27 L 32 7" fill="#14b8a6" stroke="#0f766e" strokeWidth="1.2" />
                    <path d="M 9 19 L 15 15 L 21 21 L 27 14" fill="none" stroke="#ffffff" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" />
                  </>
                )}
                {tile.kind === 'kv' && (
                  <>
                    <polygon points="18,4 33,11 18,18 3,11" fill="#ef4444" stroke="#991b1b" strokeWidth="1" />
                    <polygon points="3,17 18,24 33,17 33,22 18,29 3,22" fill="#dc2626" />
                    <polygon points="3,25 18,32 33,25 33,29 18,35 3,29" fill="#b91c1c" />
                  </>
                )}
                {tile.kind === 's3' && (
                  <>
                    <path d="M 7 10 L 29 10 L 26 32 L 10 32 Z" fill="#f59e0b" stroke="#b45309" strokeWidth="1.2" />
                    <ellipse cx="18" cy="10" rx="11" ry="3.5" fill="#fcd34d" stroke="#b45309" strokeWidth="1.2" />
                    <text x="18" y="25" textAnchor="middle" fontSize="9.5" fontWeight="700" fill="#ffffff" fontFamily="var(--font-mono)">S3</text>
                  </>
                )}
                {tile.kind === 'reg' && (
                  <>
                    <polygon points="18,3 32,10.5 32,26.5 18,34 4,26.5 4,10.5" fill="#6366f1" stroke="#3730a3" strokeWidth="1.2" />
                    <polyline points="4,10.5 18,18 32,10.5" fill="none" stroke="#e0e7ff" strokeWidth="1.2" />
                    <line x1="18" y1="18" x2="18" y2="34" stroke="#e0e7ff" strokeWidth="1.2" />
                  </>
                )}
                {tile.kind === 'mdb' && (
                  <>
                    <rect x="3" y="5" width="30" height="8" rx="3" fill="#10b981" />
                    <rect x="3" y="15" width="30" height="8" rx="3" fill="#059669" />
                    <rect x="3" y="25" width="30" height="8" rx="3" fill="#047857" />
                    <circle cx="9" cy="9" r="1.5" fill="#ffffff" />
                    <circle cx="9" cy="19" r="1.5" fill="#ffffff" />
                    <circle cx="9" cy="29" r="1.5" fill="#ffffff" />
                  </>
                )}
              </g>
              <text x={x + 39} y="734" textAnchor="middle" fontSize="10.5" fontWeight="600" fill="var(--arch-text)" fontFamily="var(--font-sans)">
                {tile.title}
              </text>
              <text x={x + 39} y="750" textAnchor="middle" fontSize="9" fill="var(--arch-subtext)" fontFamily="var(--font-sans)">
                {tile.sub}
              </text>
            </g>
          )
        })}

        {/* Right 3 horizontal pipeline strips */}
        {dataStrips.map((strip, idx) => {
          const y = 674 + idx * 31
          return (
            <g key={strip.label}>
              <rect
                x="646"
                y={y}
                width="448"
                height="26"
                rx="4"
                fill="var(--arch-canvas)"
                fillOpacity="0.45"
                stroke="var(--arch-teal-border)"
                strokeWidth="1"
                strokeDasharray="3 2"
              />
              <text x="654" y={y + 16.5} fontSize="10" fontWeight="600" fill="var(--arch-text)" fontFamily="var(--font-sans)">
                {strip.label}
              </text>
              {strip.chips.map((chip, ci) => (
                <ArchChip
                  key={chip}
                  x={716 + ci * 94}
                  y={y + 4}
                  w={88}
                  h={18}
                  label={chip}
                  bg="var(--arch-neutral-chip)"
                  fg="var(--arch-text)"
                  fontSize={9.5}
                />
              ))}
            </g>
          )
        })}
      </svg>
    </DiagramFrame>
  )
}

type HonkSampleKey = 'run' | 'ok' | 'bad' | 'warn' | 'info'

const HONK_TONES: Record<HonkSampleKey, { color: string; tint: string; status: string; glyph: string }> = {
  ok: { color: '#00b489', tint: 'rgba(0,180,137,.14)', status: '#00a37c', glyph: '✓' },
  run: { color: '#027fff', tint: 'rgba(2,127,255,.14)', status: '#1a7ff0', glyph: '↻' },
  info: { color: '#8e8e93', tint: 'rgba(142,142,147,.16)', status: 'var(--text-description)', glyph: '–' },
  bad: { color: '#f54b45', tint: 'rgba(245,75,69,.14)', status: '#e5484d', glyph: '!' },
  warn: { color: '#ff8e1d', tint: 'rgba(255,142,29,.16)', status: '#e07a10', glyph: '!' },
}

/**
 * Interactive preview of Berth's built-in Honk Widget card (internal/panel/notify/honk.go).
 * Mirrors the exact inline-style layout, tone palette, threshold meter bar, reason callout,
 * and in-place replacement payload sent to `<gateway>/bot<token>/sendMessage`.
 */
function HonkCardShowcase() {
  const zh = useLang() === 'zh'
  const [active, setActive] = React.useState<HonkSampleKey>('bad')

  const samples: Record<
    HonkSampleKey,
    {
      tab: string
      level: string
      refId: string
      status: string
      heading: string
      sub: string
      rows: [string, string, boolean?][]
      meter?: { value: string; threshold: string; pct: number; qPct: number }
      reason?: string
      cta: string
    }
  > = {
    run: {
      tab: zh ? '部署中 (run)' : 'Deploying (run)',
      level: 'passive',
      refId: 'deployment:dep_fv7nog5p5g3f',
      status: zh ? '部署中' : 'Deploying',
      heading: 'shop / checkout-api',
      sub: zh ? '部署 · production' : 'Deployment · production',
      rows: [[zh ? '部署 ID' : 'Deployment ID', 'dep_fv7nog5p5g3f', true]],
      cta: zh ? '在 Berth 查看部署' : 'View deployment in Berth',
    },
    ok: {
      tab: zh ? '已上线 (ok)' : 'Live (ok)',
      level: 'active',
      refId: 'deployment:dep_fv7nog5p5g3f',
      status: zh ? '已上线' : 'Live',
      heading: 'shop / checkout-api',
      sub: zh ? '部署 · production' : 'Deployment · production',
      rows: [[zh ? '部署 ID' : 'Deployment ID', 'dep_fv7nog5p5g3f', true]],
      cta: zh ? '在 Berth 查看部署' : 'View deployment in Berth',
    },
    bad: {
      tab: zh ? '告警触发 (bad)' : 'Alert firing (bad)',
      level: 'timeSensitive',
      refId: 'incident:inc_9k2m4p8x1q7v',
      status: zh ? '告警触发' : 'Firing',
      heading: 'shop / checkout-api',
      sub: zh ? 'OTel 错误率 · production' : 'OTel error rate · production',
      rows: [
        [zh ? '统计窗口' : 'Window', zh ? '5 分钟' : '5 min'],
        [zh ? '事件 ID' : 'Incident ID', 'inc_9k2m4p8x1q7v', true],
      ],
      meter: {
        value: '16.7%',
        threshold: zh ? '阈值 5.0%' : 'Threshold 5.0%',
        pct: 50.0,
        qPct: 15.0,
      },
      reason: zh
        ? 'POST /work 返回 500（upstream timeout），连续 5 分钟错误率超过 5.0%。'
        : 'POST /work returned 500 (upstream timeout); error rate stayed above 5.0% for 5 min.',
      cta: zh ? '在 Berth 查看告警' : 'Inspect incident in Berth',
    },
    warn: {
      tab: zh ? '证书预警 (warn)' : 'Cert expiring (warn)',
      level: 'active',
      refId: '',
      status: zh ? '7 天后过期' : 'Expires in 7 days',
      heading: 'api.example.com',
      sub: zh ? '证书' : 'Certificate',
      rows: [[zh ? '到期日' : 'Expires', '2026-12-08']],
      reason: zh
        ? 'ACME 自动续期已连续失败，请检查 DNS 解析或 80/443 入口连通性。'
        : 'Automatic ACME renewal failed; check DNS records or public 80/443 reachability.',
      cta: zh ? '检查域名证书' : 'Inspect certificate',
    },
    info: {
      tab: zh ? '已取消 (info)' : 'Cancelled (info)',
      level: 'active',
      refId: 'deployment:dep_fv7nog5p5g3f',
      status: zh ? '已取消' : 'Cancelled',
      heading: 'shop / checkout-api',
      sub: zh ? '部署 · production' : 'Deployment · production',
      rows: [[zh ? '部署 ID' : 'Deployment ID', 'dep_fv7nog5p5g3f', true]],
      cta: zh ? '在 Berth 查看部署' : 'View deployment in Berth',
    },
  }

  const cur = samples[active]
  const tone = HONK_TONES[active]

  return (
    <figure
      className="my-2 flex flex-col gap-4 rounded-xl border border-border-light bg-bg p-4 sm:p-5"
      data-testid="doc-diagram-honk"
    >
      {/* Tone / state tabs */}
      <div className="flex flex-wrap items-center gap-1.5" role="tablist" aria-label={zh ? 'Honk 卡片状态样式' : 'Honk card states'}>
        {(['run', 'ok', 'bad', 'warn', 'info'] as const).map((k) => {
          const t = HONK_TONES[k]
          const selected = active === k
          return (
            <button
              key={k}
              type="button"
              role="tab"
              aria-selected={selected}
              onClick={() => setActive(k)}
              className={`inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-xs font-medium transition-colors ${
                selected
                  ? 'border-border bg-surface text-title shadow-xs'
                  : 'border-transparent bg-fill-weak text-description hover:text-title'
              }`}
            >
              <span
                className="inline-flex size-4 items-center justify-center rounded-sm text-[10px] font-bold"
                style={{ background: t.tint, color: t.color }}
              >
                {t.glyph}
              </span>
              {samples[k].tab}
            </button>
          )
        })}
      </div>

      {/* Live Honk bubble card + metadata anatomy */}
      <div className="grid gap-4 lg:grid-cols-[minmax(0,360px)_1fr] lg:items-start">
        {/* Exact Honk Widget Bubble (mirrors honk.go honkCard inline layout) */}
        <div className="rounded-2xl border border-border bg-surface p-4 shadow-xs">
          {/* Header */}
          <div className="flex flex-row items-center gap-3">
            <div
              className="flex size-10 shrink-0 items-center justify-center rounded-xl text-lg font-semibold"
              style={{ background: tone.tint, color: tone.color }}
            >
              {tone.glyph}
            </div>
            <div className="min-w-0 flex-1">
              <div className="text-[13px] font-medium leading-[18px]" style={{ color: tone.status }}>
                {cur.status}
              </div>
              <div className="mt-0.5 truncate text-base font-semibold leading-[22px] text-title">
                {cur.heading}
              </div>
              <div className="truncate text-[13px] leading-[18px] text-description">{cur.sub}</div>
            </div>
          </div>

          {/* Label / Value Rows */}
          {cur.rows.length > 0 && (
            <div className="mt-3 flex flex-col gap-1 border-t border-border-light pt-3">
              {cur.rows.map(([k, v, mono]) => (
                <div key={k} className="flex flex-row gap-4 text-[13.5px]">
                  <span className="w-24 shrink-0 text-description">{k}</span>
                  <span className={`min-w-0 flex-1 truncate text-title ${mono ? 'font-mono text-[13px]' : ''}`}>{v}</span>
                </div>
              ))}
            </div>
          )}

          {/* Threshold Meter Bar */}
          {cur.meter && (
            <div className="mt-3">
              <div className="flex flex-row items-end justify-between">
                <span className="text-sm font-semibold tabular-nums text-title">{cur.meter.value}</span>
                <span className="text-xs text-description">{cur.meter.threshold}</span>
              </div>
              <div className="relative mt-1.5 h-1.5 rounded-full" style={{ background: 'rgba(127,127,127,.2)' }}>
                <div
                  className="absolute inset-y-0 left-0 rounded-full"
                  style={{ width: `${cur.meter.pct}%`, background: tone.color }}
                />
                <div
                  className="absolute -top-[3px] -bottom-[3px] w-0.5 rounded-xs bg-title"
                  style={{ left: `${cur.meter.qPct}%` }}
                />
              </div>
            </div>
          )}

          {/* Left-bordered Reason Block */}
          {cur.reason && (
            <div
              className="mt-3 rounded-sm px-3 py-2.5 text-[13px] leading-5 text-body"
              style={{ borderLeft: `3px solid ${tone.color}`, background: 'rgba(127,127,127,.1)' }}
            >
              {cur.reason}
            </div>
          )}

          {/* CTA Button */}
          <div className="mt-3.5">
            <div
              className="rounded-xl px-4 py-2.5 text-center text-[13.5px] font-semibold text-title"
              style={{ background: 'rgba(127,127,127,.14)' }}
            >
              {cur.cta}
            </div>
          </div>
        </div>

        {/* Right column: real delivery metadata + 5-tone token strip */}
        <div className="flex flex-col gap-3 rounded-xl border border-border-light bg-surface/60 p-3.5 text-xs">
          <div className="font-medium text-title">
            {zh ? '该状态的实际投递参数（honk.go）' : 'Wire parameters for this state (honk.go)'}
          </div>
          <div className="grid grid-cols-2 gap-x-4 gap-y-2 font-mono text-[11.5px]">
            <div>
              <div className="font-sans text-[10.5px] text-helper">tone (t / c)</div>
              <div className="mt-0.5 inline-flex items-center gap-1.5 text-title">
                <span className="size-2.5 rounded-xs" style={{ background: tone.color }} />
                {active} · {tone.color}
              </div>
            </div>
            <div>
              <div className="font-sans text-[10.5px] text-helper">push level</div>
              <div className="mt-0.5 text-title">{cur.level}</div>
            </div>
            <div className="col-span-2">
              <div className="font-sans text-[10.5px] text-helper">
                {zh ? '原地替换主体 ID (body.id)' : 'In-place replacement ID (body.id)'}
              </div>
              <div className="mt-0.5 truncate text-title">
                {cur.refId || (zh ? '（一次性事件，不覆盖历史消息）' : '(one-off event, does not replace prior cards)')}
              </div>
            </div>
          </div>

          <div className="border-t border-border-light pt-2.5">
            <div className="mb-1.5 font-sans text-[11px] font-medium text-subtitle">
              {zh ? '五种内置 Tone 色阶（浅色/深色气泡通用）' : 'Built-in 5-tone palette (light & dark bubbles)'}
            </div>
            <div className="flex flex-wrap gap-1.5">
              {(['ok', 'run', 'warn', 'bad', 'info'] as const).map((k) => {
                const tk = HONK_TONES[k]
                return (
                  <span
                    key={k}
                    className="inline-flex items-center gap-1 rounded-md px-2 py-0.5 font-mono text-[10.5px]"
                    style={{ background: tk.tint, color: tk.color }}
                  >
                    <span>{tk.glyph}</span>
                    <span>{k}</span>
                    <span>{tk.color}</span>
                  </span>
                )
              })}
            </div>
          </div>
        </div>
      </div>
    </figure>
  )
}
