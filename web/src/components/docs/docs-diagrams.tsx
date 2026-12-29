import * as React from 'react'
import { Dialog as D } from 'radix-ui'
import { Maximize2, X } from 'lucide-react'
import { pickLang, useLang, useT } from '@/i18n'
import { BerthArchDiagram } from './docs-architecture'
import { BerthLayersDiagram } from './docs-layers'

/**
 * Vector architecture diagrams rendered in the Berth documentation portal for fenced
 * `diagram:*` blocks. Styled with light/dark CSS custom properties so themes stay crisp
 * without raster assets or third-party runtimes.
 */
export function DocDiagram({ kind }: { kind: string }) {
  if (kind === 'diagram:otel-architecture') return <OtelArchDiagram />
  if (kind === 'diagram:berth-layers') return <BerthLayersDiagram />
  if (kind === 'diagram:berth-architecture') return <BerthArchDiagram />
  if (kind === 'diagram:honk-card-styles') return <HonkCardShowcase />
  if (kind === 'diagram:cloud-compute-console') return <CloudComputeConsolePreview />
  if (kind === 'diagram:cloud-lifecycle-arch') return <CloudLifecycleDiagram />
  if (kind === 'diagram:runner-tiers-flow') return <RunnerTiersDiagram />
  if (kind === 'diagram:runner-console-preview') return <RunnerConsolePreview />
  return null
}

const diagramFrameCopy = {
  zh: { expandAria: '放大查看架构图', expandTitle: '全屏查看大图', expand: '查看大图' },
  en: { expandAria: 'Expand architecture diagram', expandTitle: 'Expand diagram', expand: 'Expand' },
  ja: { expandAria: 'アーキテクチャ図を拡大表示', expandTitle: '図を全画面で表示', expand: '拡大表示' },
  es: { expandAria: 'Ampliar diagrama de arquitectura', expandTitle: 'Ampliar diagrama', expand: 'Ampliar' },
}

export function DiagramFrame({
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

function ConsoleWindowChrome({ url, badge }: { url: string; badge?: string }) {
  return (
    <div className="flex items-center justify-between gap-3 border-b border-border-light bg-fill-weak/80 px-3.5 py-2">
      <div className="flex items-center gap-1.5" aria-hidden>
        <span className="size-2.5 rounded-full bg-border" />
        <span className="size-2.5 rounded-full bg-border" />
        <span className="size-2.5 rounded-full bg-border" />
      </div>
      <div className="min-w-0 flex-1 truncate rounded-md border border-border-light bg-surface px-2.5 py-0.5 text-center font-mono text-[11px] text-description">
        {url}
      </div>
      {badge ? (
        <span className="shrink-0 rounded-full border border-border-light bg-surface px-2 py-0.5 text-[10.5px] font-medium text-subtitle">
          {badge}
        </span>
      ) : (
        <div className="w-10 shrink-0" />
      )}
    </div>
  )
}

function CloudComputeConsolePreview() {
  const zh = useLang() === 'zh'
  type TabKey = 'providers' | 'pools' | 'machines' | 'killSwitch'
  const [tab, setTab] = React.useState<TabKey>('providers')
  const [pausedDemo, setPausedDemo] = React.useState(false)

  const tabs: { key: TabKey; label: string }[] = [
    { key: 'providers', label: zh ? '云厂商凭据' : 'Cloud Providers' },
    { key: 'pools', label: zh ? '弹性机器池' : 'Machine Pools' },
    { key: 'machines', label: zh ? '云主机实例' : 'Elastic Machines' },
    { key: 'killSwitch', label: zh ? '全局熔断开关' : 'Kill Switch' },
  ]

  return (
    <figure
      className="my-2 overflow-hidden rounded-xl border border-border-light bg-surface shadow-xs"
      data-testid="doc-diagram-cloud-console"
    >
      <ConsoleWindowChrome
        url={`berth.example.com/o/acme/settings/cloud?section=${tab}`}
        badge={zh ? '控制台交互预览' : 'Interactive console preview'}
      />
      <div className="flex flex-col gap-4 p-4 sm:p-5">
        <div>
          <div className="text-base font-semibold text-title">
            {zh ? '云算力与弹性机器' : 'Cloud Compute & Elastic Machines'}
          </div>
          <p className="mt-0.5 text-xs text-description">
            {zh
              ? '设置 → 云算力：独立分 Tab 管理多云凭据、机器池、活跃实例与全局熔断开关。'
              : 'Settings → Cloud Compute: dedicated tabs for multi-cloud credentials, machine pools, live VMs, and the global kill switch.'}
          </p>
        </div>

        <div
          className="flex flex-wrap gap-1 border-b border-border-light pb-2"
          role="tablist"
          aria-label={zh ? '云算力控制台预览标签' : 'Cloud Compute console preview tabs'}
        >
          {tabs.map((item) => {
            const active = tab === item.key
            return (
              <button
                key={item.key}
                type="button"
                role="tab"
                aria-selected={active}
                onClick={() => setTab(item.key)}
                className={`rounded-lg px-3 py-1.5 text-xs font-medium transition-colors ${
                  active
                    ? 'bg-fill text-title shadow-xs'
                    : 'text-description hover:bg-fill-weak hover:text-title'
                }`}
              >
                {item.label}
              </button>
            )
          })}
        </div>

        {tab === 'providers' && (
          <div className="grid gap-3 sm:grid-cols-2">
            {[
              {
                name: 'gcp-asia-spot',
                kind: 'Google Cloud (GCE)',
                last4: '••••9F2A',
                limits: zh ? '并发上限 10 · 每小时最多创建 30' : 'Max 10 instances · 30 creates/hr',
                status: zh ? '已启用 · 连通性已校验' : 'Active · Verified',
              },
              {
                name: 'vultr-tokyo-ci',
                kind: 'Vultr',
                last4: '••••IHYA',
                limits: zh ? '并发上限 4 · 每小时最多创建 10' : 'Max 4 instances · 10 creates/hr',
                status: zh ? '已启用 · 连通性已校验' : 'Active · Verified',
              },
            ].map((p) => (
              <div key={p.name} className="rounded-xl border border-border-light bg-bg p-3.5">
                <div className="flex items-center justify-between gap-2">
                  <div className="font-medium text-sm text-title">{p.name}</div>
                  <span className="rounded-full bg-success-bg px-2 py-0.5 text-[11px] font-medium text-success-fg">
                    {p.status}
                  </span>
                </div>
                <div className="mt-1 flex flex-wrap items-center gap-2 text-xs text-description">
                  <span>{p.kind}</span>
                  <span className="rounded bg-fill-weak px-1.5 py-0.5 font-mono text-[11px] text-title">{p.last4}</span>
                </div>
                <div className="mt-2 text-[11.5px] text-helper">{p.limits}</div>
              </div>
            ))}
          </div>
        )}

        {tab === 'pools' && (
          <div className="grid gap-3 sm:grid-cols-2">
            {[
              {
                name: 'gcp-spot-builder',
                provider: 'gcp-asia-spot (gcp)',
                mode: 'berth_node',
                chips: ['Tier 20', 'Spot', 'second', 'e2-standard-4', 'amd64', '$0.04/h'],
                meta: zh ? '角色: Builder + Runner · min 0 / max 6 · TTL 180s' : 'Roles: Builder + Runner · min 0 / max 6 · TTL 180s',
              },
              {
                name: 'vultr-hourly-runner',
                provider: 'vultr-tokyo-ci (vultr)',
                mode: 'standalone_runner',
                chips: ['Tier 10', 'same_org_hourly', 'hour', 'vc2-2c-4gb', 'nrt'],
                meta: zh ? '原生 Docker VM · 整点前 5 分钟自动回收 · min 0 / max 2' : 'Native Docker VM · Reclaims 5m before hour · min 0 / max 2',
              },
            ].map((pool) => (
              <div key={pool.name} className="rounded-xl border border-border-light bg-bg p-3.5">
                <div className="flex items-center justify-between gap-2">
                  <div className="font-medium text-sm text-title">{pool.name}</div>
                  <span className="rounded bg-fill-weak px-2 py-0.5 font-mono text-[11px] text-subtitle">
                    {pool.mode}
                  </span>
                </div>
                <div className="mt-0.5 text-xs text-description">{pool.provider}</div>
                <div className="mt-2.5 flex flex-wrap gap-1.5">
                  {pool.chips.map((c) => (
                    <span key={c} className="rounded-md border border-border-light bg-surface px-2 py-0.5 font-mono text-[11px] text-title">
                      {c}
                    </span>
                  ))}
                </div>
                <div className="mt-2 text-[11.5px] text-helper">{pool.meta}</div>
              </div>
            ))}
          </div>
        )}

        {tab === 'machines' && (
          <div className="overflow-x-auto rounded-xl border border-border-light bg-bg">
            <div className="grid min-w-[540px] grid-cols-[1.5fr_0.8fr_1.2fr_1fr] gap-3 border-b border-border-light px-3.5 py-2 text-[11px] font-medium text-description">
              <span>{zh ? '实例 / 机器池' : 'Machine / Pool'}</span>
              <span>{zh ? '状态' : 'State'}</span>
              <span>{zh ? '模式 / 区域 IP' : 'Mode / Region & IP'}</span>
              <span>{zh ? '作业与回收' : 'Jobs / Reclaim'}</span>
            </div>
            {[
              {
                name: 'berth-mch-oz75ty2lq7',
                pool: 'vultr-hourly-runner',
                state: zh ? '就绪' : 'Ready',
                mode: 'standalone_runner · same_org_hourly',
                net: 'nrt · 149.28.31.223',
                stats: zh ? '2 次作业 · 整点前 5m 回收' : '2 jobs · Reclaims 5m before hr',
              },
              {
                name: 'berth-mch-2s247xcifq',
                pool: 'gcp-spot-builder',
                state: zh ? '就绪' : 'Ready',
                mode: 'berth_node · ephemeral_vm',
                net: 'us-central1 · 10.77.0.8',
                stats: zh ? '活跃构建 · 空闲 180s 销毁' : 'Active build · 180s idle TTL',
              },
            ].map((m) => (
              <div
                key={m.name}
                className="grid min-w-[540px] grid-cols-[1.5fr_0.8fr_1.2fr_1fr] items-center gap-3 border-b border-border-light px-3.5 py-2.5 text-xs last:border-b-0"
              >
                <div className="min-w-0">
                  <div className="truncate font-mono text-[12px] font-medium text-title">{m.name}</div>
                  <div className="truncate text-[11px] text-description">{m.pool}</div>
                </div>
                <div>
                  <span className="inline-flex items-center gap-1 rounded-full bg-success-bg px-2 py-0.5 text-[11px] font-medium text-success-fg">
                    <span className="size-1.5 rounded-full bg-current" />
                    {m.state}
                  </span>
                </div>
                <div className="min-w-0">
                  <div className="truncate font-mono text-[11px] text-subtitle">{m.mode}</div>
                  <div className="truncate font-mono text-[11px] text-helper">{m.net}</div>
                </div>
                <div className="text-[11.5px] text-subtitle">{m.stats}</div>
              </div>
            ))}
          </div>
        )}

        {tab === 'killSwitch' && (
          <div className="rounded-xl border border-border-light bg-bg p-4">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div>
                <div className="text-sm font-medium text-title">
                  {zh ? '全局云算力熔断开关' : 'Global Cloud Compute Kill Switch'}
                </div>
                <p className="mt-0.5 text-xs text-description">
                  {zh
                    ? '开启后立即阻断所有云上新开机器（构建机 / 工作节点 / Runner），并在所有云算力 Tab 顶部置顶告警条。'
                    : 'Immediately halts all new cloud VM creation across every pool and shows a persistent banner across all Cloud Compute tabs.'}
                </p>
              </div>
              <span
                className={`rounded-full px-2.5 py-0.5 text-xs font-medium ${
                  pausedDemo ? 'bg-danger-bg text-danger-fg' : 'bg-success-bg text-success-fg'
                }`}
              >
                {pausedDemo
                  ? zh ? '已熔断暂停' : 'Provisioning Paused'
                  : zh ? '自动弹性正常' : 'Auto-Scaling Active'}
              </span>
            </div>
            <div className="mt-3 flex flex-wrap gap-2">
              <button
                type="button"
                onClick={() => setPausedDemo((v) => !v)}
                className="rounded-lg border border-border bg-surface px-3 py-1.5 text-xs font-medium text-title hover:bg-fill-weak"
              >
                {pausedDemo
                  ? zh ? '模拟恢复云扩容' : 'Simulate Resume'
                  : zh ? '模拟开启熔断暂停' : 'Simulate Pause'}
              </button>
              <span className="inline-flex items-center rounded-lg border border-danger-border bg-danger-bg px-3 py-1.5 text-xs font-medium text-danger-fg">
                {zh ? '暂停并立即销毁全部云机器' : 'Pause & Terminate All VMs'}
              </span>
            </div>
          </div>
        )}
      </div>
    </figure>
  )
}

function CloudLifecycleDiagram() {
  const zh = useLang() === 'zh'
  const title = zh ? 'Berth 统一多云开关机与双引导模式架构图' : 'Berth Unified Multi-Cloud Lifecycle & Dual Bootstrap Architecture'

  return (
    <DiagramFrame testId="doc-diagram-cloud-lifecycle" title={title} className="berth-arch-diagram">
      <svg viewBox="0 0 760 360" role="img" aria-label={title} className="mx-auto block h-auto w-full select-none">
        <defs>
          <marker id="cc-arr" viewBox="0 0 10 10" refX="8.5" refY="5" markerWidth="6.5" markerHeight="6.5" orient="auto-start-reverse">
            <path d="M 1 1.5 L 8.5 5 L 1 8.5 z" fill="var(--arch-arrow-stroke)" />
          </marker>
        </defs>

        {/* Top: Control Plane */}
        <rect x="30" y="16" width="700" height="86" rx="12" fill="var(--arch-purple-bg)" stroke="var(--arch-purple-border)" strokeWidth="1.2" />
        <text x="50" y="42" fontSize="13.5" fontWeight="600" fill="var(--arch-purple-fg)" fontFamily="var(--font-sans)">
          {zh ? 'Berth 控制面 · 统一多云生命周期引擎（berth-panel）' : 'Berth Control Plane · Unified Multi-Cloud Engine (berth-panel)'}
        </text>
        {[
          { x: 46, w: 186, label: zh ? 'Cloud Providers' : 'Cloud Providers', sub: 'GCP · Vultr · AWS · Hetzner · OCI' },
          { x: 242, w: 140, label: zh ? 'Machine Pools' : 'Machine Pools', sub: zh ? '规格 · Spot · 计费' : 'Plan · Spot · Billing' },
          { x: 392, w: 162, label: zh ? 'Reconciler & 熔断' : 'Reconciler & Kill Switch', sub: zh ? '暖机 · 对账 · 超时回收' : 'Warm pool · Reap · Alerts' },
          { x: 564, w: 150, label: zh ? '零密钥 Bootstrap' : 'Zero-Secret Bootstrap', sub: zh ? '一次性 HTTPS Token' : 'Single-use HTTPS Token' },
        ].map((box) => (
          <g key={box.x}>
            <rect x={box.x} y="54" width={box.w} height="38" rx="8" fill="var(--arch-card-bg)" stroke="var(--arch-purple-border)" strokeWidth="1" />
            <text x={box.x + 10} y="70" fontSize="11" fontWeight="600" fill="var(--arch-text)" fontFamily="var(--font-sans)">{box.label}</text>
            <text x={box.x + 10} y="84" fontSize="8.8" fill="var(--arch-subtext)" fontFamily="var(--font-mono)">{box.sub}</text>
          </g>
        ))}

        {/* Arrows down to Left and Right branches */}
        <path d="M 210 102 L 210 144" stroke="var(--arch-arrow-stroke)" strokeWidth="1.6" fill="none" markerEnd="url(#cc-arr)" />
        <text x="220" y="128" fontSize="10.5" fill="var(--arch-proto)" fontFamily="var(--font-mono)">
          {zh ? 'mTLS gRPC :7001 / 私网 VPC' : 'mTLS gRPC :7001 / Private VPC'}
        </text>

        <path d="M 550 102 L 550 144" stroke="var(--arch-arrow-stroke)" strokeWidth="1.6" fill="none" markerEnd="url(#cc-arr)" />
        <text x="560" y="128" fontSize="10.5" fill="var(--arch-proto)" fontFamily="var(--font-mono)">
          {zh ? '仅公网 HTTPS 引导与轮询' : 'HTTPS bootstrap & poll only'}
        </text>

        {/* Left: berth_node */}
        <rect x="30" y="150" width="335" height="190" rx="12" fill="var(--arch-blue-bg)" stroke="var(--arch-blue-border)" strokeWidth="1.2" />
        <text x="48" y="176" fontSize="13" fontWeight="600" fill="var(--arch-blue-fg)" fontFamily="var(--font-sans)">
          {zh ? '模式 A：berth_node（弹性集群节点）' : 'Mode A: berth_node (Elastic Cluster Node)'}
        </text>
        <text x="48" y="195" fontSize="10" fill="var(--arch-subtext)" fontFamily="var(--font-sans)">
          {zh ? '加入集群（ephemeral: true），禁止 Ingress 与有状态卷' : 'Joins mesh (ephemeral: true); blocks ingress & volumes'}
        </text>
        {[
          { y: 210, title: zh ? '弹性构建机（Builder）' : 'Elastic Builder', desc: zh ? '自动开启 BuildKit 远程镜像层缓存' : 'Auto BuildKit remote registry cache' },
          { y: 252, title: zh ? '无状态 Worker & AI 沙箱' : 'Stateless Worker & Sandbox', desc: zh ? 'gVisor (runsc) 隔离 · 存活容器免误删' : 'gVisor (runsc) · Live container guard' },
          { y: 294, title: zh ? 'gVisor GitHub Runner' : 'gVisor GitHub Runner', desc: zh ? '无 docker.sock · 按秒计费空闲即毁' : 'No docker.sock · Reclaimed on idle' },
        ].map((row) => (
          <g key={row.y}>
            <rect x="48" y={row.y} width="299" height="34" rx="8" fill="var(--arch-card-bg)" stroke="var(--arch-blue-border)" strokeWidth="1" />
            <text x="60" y={row.y + 15} fontSize="11" fontWeight="600" fill="var(--arch-text)" fontFamily="var(--font-sans)">{row.title}</text>
            <text x="60" y={row.y + 28} fontSize="10" fill="var(--arch-subtext)" fontFamily="var(--font-sans)">{row.desc}</text>
          </g>
        ))}

        {/* Right: standalone_runner */}
        <rect x="395" y="150" width="335" height="190" rx="12" fill="var(--arch-green-bg)" stroke="var(--arch-green-border)" strokeWidth="1.2" />
        <text x="413" y="176" fontSize="13" fontWeight="600" fill="var(--arch-green-fg)" fontFamily="var(--font-sans)">
          {zh ? '模式 B：standalone_runner（独立 CI VM）' : 'Mode B: standalone_runner (Isolated CI VM)'}
        </text>
        <text x="413" y="195" fontSize="10.5" fill="var(--arch-subtext)" fontFamily="var(--font-sans)">
          {zh ? '永不接入生产集群私网，独享整机内核与原生 Docker Engine' : 'Never joins production mesh; dedicated kernel & native Docker'}
        </text>
        {[
          { y: 210, title: zh ? '原生 Docker / Compose / Testcontainers' : 'Native Docker / Compose / Testcontainers', desc: zh ? '预装最新 actions/runner + 一次性 JIT Config' : 'Latest actions/runner + single-use JIT config' },
          { y: 252, title: zh ? 'same_org_hourly 整点暖机复用' : 'same_org_hourly Warm Reuse', desc: zh ? '单组织私有非 Fork 复用 · 作业间洗净 _work 与卷' : 'Private non-fork same-org · Wipes _work & Docker' },
          { y: 294, title: zh ? 'ephemeral_vm 用完即毁' : 'ephemeral_vm Destroy-After-Job', desc: zh ? '按秒云立即销毁 · 按小时云整点前 5 分钟销毁' : 'Per-second instant reap · Hourly 5m-before-hour' },
        ].map((row) => (
          <g key={row.y}>
            <rect x="413" y={row.y} width="299" height="34" rx="8" fill="var(--arch-card-bg)" stroke="var(--arch-green-border)" strokeWidth="1" />
            <text x="425" y={row.y + 15} fontSize="11" fontWeight="600" fill="var(--arch-text)" fontFamily="var(--font-sans)">{row.title}</text>
            <text x="425" y={row.y + 28} fontSize="10" fill="var(--arch-subtext)" fontFamily="var(--font-sans)">{row.desc}</text>
          </g>
        ))}
      </svg>
    </DiagramFrame>
  )
}

function RunnerTiersDiagram() {
  const zh = useLang() === 'zh'
  const title = zh ? 'GitHub Actions Runner 四层成本优先调度流程' : 'GitHub Actions Runner 4-Tier Cost-First Dispatch Flow'

  const tiers = [
    {
      tier: 'Tier 0a',
      name: zh ? '免费静态 gVisor 沙箱' : 'Free Static gVisor Sandbox',
      code: 'static_free · sandbox',
      cost: '$0',
      costBg: 'var(--arch-green-chip)',
      costFg: 'var(--arch-green-fg)',
      cardBg: 'var(--arch-green-bg)',
      border: 'var(--arch-green-border)',
      desc: zh
        ? '共享自有静态节点（cost_tier=0），gVisor (runsc) 一次性容器、非 root、无 docker.sock。适合 Go / Node / Python / Rust / 单测。'
        : 'Shared owned static nodes (cost_tier=0), ephemeral gVisor (runsc), non-root, no docker.sock. Ideal for Go, Node, Python, Rust, tests.',
    },
    {
      tier: 'Tier 0b',
      name: zh ? '免费专用 CI 静态机' : 'Free Dedicated CI Static Host',
      code: 'static_free · dedicated_ci',
      cost: '$0',
      costBg: 'var(--arch-teal-chip)',
      costFg: 'var(--arch-teal-fg)',
      cardBg: 'var(--arch-teal-bg)',
      border: 'var(--arch-teal-border)',
      desc: zh
        ? '闲置自有机器（worker=false, ingress=false）与生产业务物理隔离，免费运行完整 Docker / Compose / Testcontainers。'
        : 'Idle owned hardware (worker=false, ingress=false) isolated from production apps; runs full Docker / Compose / Testcontainers at $0.',
    },
    {
      tier: 'Tier 1',
      name: zh ? '已付小时暖机复用 VM' : 'Paid Hourly Warm Reuse VM',
      code: 'hourly_reuse · vm',
      cost: zh ? '$0 增量' : '$0 delta',
      costBg: 'var(--arch-blue-chip)',
      costFg: 'var(--arch-blue-fg)',
      cardBg: 'var(--arch-blue-bg)',
      border: 'var(--arch-blue-border)',
      desc: zh
        ? '按小时计费云（Vultr / Hetzner）上处于已付整点内的 standalone_runner；仅限同组织私有非 Fork 仓，作业间洗净工作区与 Docker。'
        : 'Warm standalone_runner VM within its paid hour (Vultr / Hetzner); same-org private non-fork repos only, workspace & Docker wiped between jobs.',
    },
    {
      tier: 'Tier 2',
      name: zh ? '全新弹性云 VM / 节点' : 'Fresh Elastic Cloud VM / Node',
      code: 'elastic_vm · elastic_node',
      cost: zh ? '按秒 / 按小时' : 'Per-sec / hr',
      costBg: 'var(--arch-amber-chip)',
      costFg: 'var(--arch-amber-fg)',
      cardBg: 'var(--arch-amber-bg)',
      border: 'var(--arch-amber-border)',
      desc: zh
        ? '静态与暖机耗尽时自动向最低 cost_tier 的 Spot / 按需云池扩容，支持多架构（amd64 / arm64）与完整整机隔离，用完自动销毁。'
        : 'Bursts to the lowest cost_tier Spot or On-Demand cloud pool when free/warm capacity is exhausted; supports amd64/arm64 and auto-reclaims.',
    },
  ]

  return (
    <DiagramFrame testId="doc-diagram-runner-tiers" title={title} className="berth-arch-diagram">
      <div className="flex flex-col gap-3">
        {/* Entry header */}
        <div
          className="flex flex-wrap items-center justify-between gap-2 rounded-xl border px-4 py-2.5"
          style={{ background: 'var(--arch-purple-bg)', borderColor: 'var(--arch-purple-border)' }}
        >
          <div className="text-xs font-semibold sm:text-sm" style={{ color: 'var(--arch-purple-fg)' }}>
            {zh
              ? 'GitHub workflow_job Webhook → 校验安全策略（拒绝公开/Fork PR）→ 签发一次性 JIT Config'
              : 'GitHub workflow_job Webhook → Policy Check (Fail-Closed Public/Fork) → Mint Single-Use JIT Config'}
          </div>
          <span
            className="rounded-full px-2.5 py-0.5 font-mono text-[11px] font-medium"
            style={{ background: 'var(--arch-purple-chip)', color: 'var(--arch-purple-fg)' }}
          >
            {zh ? '由低到高依次尝试' : 'Evaluated lowest-cost first'}
          </span>
        </div>

        {/* 4 spacious horizontal cards in a 2x2 grid (1 col on narrow screens) */}
        <div className="grid gap-3 md:grid-cols-2">
          {tiers.map((t, idx) => (
            <div
              key={t.tier}
              className="flex flex-col justify-between gap-2 rounded-xl border p-3.5"
              style={{ background: t.cardBg, borderColor: t.border }}
            >
              <div>
                <div className="flex items-center justify-between gap-2">
                  <div className="flex items-center gap-2">
                    <span
                      className="inline-flex size-5 items-center justify-center rounded-full font-mono text-[11px] font-bold"
                      style={{ background: t.costBg, color: t.costFg }}
                    >
                      {idx + 1}
                    </span>
                    <span className="text-xs font-semibold sm:text-[13px]" style={{ color: 'var(--arch-text)' }}>
                      {t.tier} · {t.name}
                    </span>
                  </div>
                  <span
                    className="shrink-0 rounded-full px-2 py-0.5 text-[11px] font-semibold"
                    style={{ background: t.costBg, color: t.costFg }}
                  >
                    {t.cost}
                  </span>
                </div>
                <div className="mt-1.5 font-mono text-[11px]" style={{ color: 'var(--arch-subtext)' }}>
                  {t.code}
                </div>
                <p className="mt-1.5 text-xs leading-5" style={{ color: 'var(--arch-text)' }}>
                  {t.desc}
                </p>
              </div>
            </div>
          ))}
        </div>
      </div>
    </DiagramFrame>
  )
}

function RunnerConsolePreview() {
  const zh = useLang() === 'zh'
  type ViewKey = 'profiles' | 'jobs' | 'nodes'
  const [view, setView] = React.useState<ViewKey>('jobs')

  const views: { key: ViewKey; label: string; url: string }[] = [
    { key: 'jobs', label: zh ? '最近 Runner 作业' : 'Recent Runner Jobs', url: 'berth.example.com/o/acme/settings/git?section=runners' },
    { key: 'profiles', label: zh ? 'Runner 路由配置' : 'Runner Profiles', url: 'berth.example.com/o/acme/settings/git?section=runners' },
    { key: 'nodes', label: zh ? '节点 Runner 角色' : 'Node Runner Roles', url: 'berth.example.com/o/acme/nodes' },
  ]
  const curUrl = views.find((v) => v.key === view)?.url ?? 'berth.example.com/o/acme/settings/git?section=runners'

  return (
    <figure
      className="my-2 overflow-hidden rounded-xl border border-border-light bg-surface shadow-xs"
      data-testid="doc-diagram-runner-console"
    >
      <ConsoleWindowChrome url={curUrl} badge={zh ? '控制台界面示例' : 'Console UI preview'} />
      <div className="flex flex-col gap-4 p-4 sm:p-5">
        <div
          className="flex flex-wrap gap-1.5"
          role="tablist"
          aria-label={zh ? 'Runner 控制台视图切换' : 'Runner console preview tabs'}
        >
          {views.map((v) => {
            const active = view === v.key
            return (
              <button
                key={v.key}
                type="button"
                role="tab"
                aria-selected={active}
                onClick={() => setView(v.key)}
                className={`rounded-lg border px-3 py-1.5 text-xs font-medium transition-colors ${
                  active
                    ? 'border-border bg-fill text-title shadow-xs'
                    : 'border-transparent bg-fill-weak text-description hover:text-title'
                }`}
              >
                {v.label}
              </button>
            )
          })}
        </div>

        {view === 'jobs' && (
          <div className="overflow-x-auto rounded-xl border border-border-light bg-bg">
            <div className="grid min-w-[540px] grid-cols-[1.45fr_0.75fr_1.25fr_1.15fr_0.6fr] gap-3 border-b border-border-light px-3.5 py-2 text-[11px] font-medium text-description">
              <span>{zh ? '仓库 / 标签' : 'Repo / Labels'}</span>
              <span>{zh ? '状态' : 'Status'}</span>
              <span>{zh ? '命中算力层级' : 'Compute Tier'}</span>
              <span>{zh ? '执行目标' : 'Target'}</span>
              <span>{zh ? '耗时' : 'Time'}</span>
            </div>
            {[
              {
                repo: 'acme/api-server',
                labels: 'self-hosted, berth',
                status: zh ? '已完成' : 'Completed',
                tier: zh ? '免费静态节点 ($0)' : 'Free Static ($0)',
                mode: 'sandbox',
                target: 'node: berth-dock-01',
                dur: '21s',
              },
              {
                repo: 'acme/web-e2e',
                labels: 'self-hosted, berth, docker',
                status: zh ? '已完成' : 'Completed',
                tier: zh ? '整点复用云机 ($0 增量)' : 'Hourly Warm Reuse ($0 delta)',
                mode: 'vm',
                target: 'vm: mch_oz75ty2lq7',
                dur: '12s',
              },
              {
                repo: 'acme/web-e2e',
                labels: 'self-hosted, berth, docker',
                status: zh ? '已完成' : 'Completed',
                tier: zh ? '弹性云 VM' : 'Elastic Cloud VM',
                mode: 'vm',
                target: 'vm: mch_oz75ty2lq7',
                dur: '16s',
              },
            ].map((j, idx) => (
              <div
                key={idx}
                className="grid min-w-[540px] grid-cols-[1.45fr_0.75fr_1.25fr_1.15fr_0.6fr] items-center gap-3 border-b border-border-light px-3.5 py-2.5 text-xs last:border-b-0"
              >
                <div className="min-w-0">
                  <div className="truncate font-medium text-title">{j.repo}</div>
                  <div className="truncate font-mono text-[10.5px] text-helper">{j.labels}</div>
                </div>
                <div>
                  <span className="rounded-full bg-success-bg px-2 py-0.5 text-[11px] font-medium text-success-fg">
                    {j.status}
                  </span>
                </div>
                <div className="min-w-0">
                  <div className="truncate font-medium text-title">{j.tier}</div>
                  <div className="font-mono text-[10.5px] text-helper">{j.mode}</div>
                </div>
                <div className="truncate font-mono text-[11px] text-subtitle">{j.target}</div>
                <div className="font-mono text-[11.5px] text-title">{j.dur}</div>
              </div>
            ))}
          </div>
        )}

        {view === 'profiles' && (
          <div className="grid gap-3 sm:grid-cols-2">
            {[
              {
                name: 'default-ci',
                badges: ['sandbox', 'Cache', zh ? '仅私有库' : 'Private only', zh ? '拦截 Fork PR' : 'Fork PRs blocked'],
                labels: ['self-hosted', 'berth'],
                spec: '2 vCPU · 4096 MB · 60m',
              },
              {
                name: 'docker-ci',
                badges: ['vm', 'Docker', 'Cache', zh ? '仅私有库' : 'Private only', zh ? '拦截 Fork PR' : 'Fork PRs blocked'],
                labels: ['self-hosted', 'berth', 'docker'],
                spec: '4 vCPU · 8192 MB · pools: vultr-hourly-runner',
              },
            ].map((p) => (
              <div key={p.name} className="rounded-xl border border-border-light bg-bg p-3.5">
                <div className="font-medium text-sm text-title">{p.name}</div>
                <div className="mt-2 flex flex-wrap gap-1.5">
                  {p.badges.map((b) => (
                    <span key={b} className="rounded-md bg-fill-weak px-2 py-0.5 text-[11px] font-medium text-subtitle">
                      {b}
                    </span>
                  ))}
                </div>
                <div className="mt-2.5 flex flex-wrap gap-1.5">
                  {p.labels.map((l) => (
                    <span key={l} className="rounded-md border border-border-light bg-surface px-2 py-0.5 font-mono text-[11px] text-title">
                      {l}
                    </span>
                  ))}
                </div>
                <div className="mt-2 font-mono text-[11px] text-helper">{p.spec}</div>
              </div>
            ))}
          </div>
        )}

        {view === 'nodes' && (
          <div className="grid gap-3 sm:grid-cols-2">
            {[
              {
                name: 'berth-dock-01',
                roles: [zh ? '运行' : 'Worker', 'Runner', zh ? 'Tier 0 · 免费优先' : 'Tier 0 · Free First'],
                iso: zh ? 'gVisor (runsc) 隔离 · Docker 29.10' : 'gVisor (runsc) · Docker 29.10',
                note: zh ? '与业务容器安全共部，纯语言 CI 零边际成本' : 'Safely co-located with apps; $0 pure-language CI',
              },
              {
                name: 'berth-ci-arm01',
                roles: [zh ? '专用 CI 机' : 'Dedicated CI', 'Runner', zh ? 'Tier 0 · 免费优先' : 'Tier 0 · Free First'],
                iso: zh ? 'worker=false · ingress=false · 原生 Docker' : 'worker=false · ingress=false · Native Docker',
                note: zh ? '免费闲置主机专跑 Docker / Compose / Testcontainers' : 'Free spare host dedicated to full-Docker CI',
              },
            ].map((n) => (
              <div key={n.name} className="rounded-xl border border-border-light bg-bg p-3.5">
                <div className="flex items-center justify-between gap-2">
                  <span className="font-mono text-sm font-medium text-title">{n.name}</span>
                  <span className="rounded-full bg-success-bg px-2 py-0.5 text-[11px] font-medium text-success-fg">
                    {zh ? '在线' : 'Online'}
                  </span>
                </div>
                <div className="mt-2 flex flex-wrap gap-1.5">
                  {n.roles.map((r) => (
                    <span key={r} className="rounded-md border border-border-light bg-surface px-2 py-0.5 text-[11px] font-medium text-title">
                      {r}
                    </span>
                  ))}
                </div>
                <div className="mt-2 font-mono text-[11px] text-subtitle">{n.iso}</div>
                <div className="mt-1 text-[11.5px] text-helper">{n.note}</div>
              </div>
            ))}
          </div>
        )}
      </div>
    </figure>
  )
}
