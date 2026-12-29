import type { ReactNode } from 'react'
import { pickLang, useLang } from '@/i18n'
import { DiagramFrame } from './docs-diagrams'

type Pair = [name: string, hint: string]

const zh = {
  title: 'Berth 整体架构',
  rail: ['使用方式', '访客入口', '平台服务', '数据存储'],
  use: '你怎么使用 Berth',
  groups: [
    ['控制台', '一键部署', '实时日志', '监控图表', '在线终端'],
    ['命令行 / Git', 'berth 命令', '推送部署', 'PR 预览', 'CI 部署'],
    ['AI / 接口', 'AI 工具', '发布网页', 'REST 接口', '访问令牌'],
  ],
  toEntry: '网站和面板都走 HTTPS，证书自动续期',
  entry: '访客从这里进来',
  nodes: [
    ['Traefik', '域名、HTTPS、端口'],
    ['Berth Edge', '缓存、静态网站'],
    ['安全防护', '防火墙、防攻击'],
    ['登录保护', '只让指定的人看'],
    ['流量分配', '多副本、按地区'],
  ] as Pair[],
  toServices: '请求只转给健康的服务',
  watch: '监控',
  watchItems: [['日志', '实时查看、搜索'], ['指标', 'CPU、内存、流量'], ['调用链', '请求经过了哪里'], ['告警', '聊天、邮件通知']] as Pair[],
  servers: '服务器',
  serverItems: [['自己的机器', '一台就能开始'], ['云机器', '自动开机和删除'], ['加密内网', '连接多台机器'], ['gVisor', '隔离每个程序']] as Pair[],
  panel: '控制面板（berth-panel）',
  panelItems: ['构建和部署', '上线审批', '团队权限', '变量和密钥'],
  toRun: '向每台服务器下发指令，全程加密',
  run: '运行你的程序（berth-agent）',
  runItems: ['网站和接口', '后台任务', '定时任务', 'Worker', 'gRPC 服务', '隔离沙箱', 'GitHub Runner', '模板应用'],
  toPlatform: '程序直接调用',
  platform: '打开就能用的能力',
  platformItems: ['KV 缓存', '消息队列', '延时消息', '配置中心', '功能开关'],
  toData: '读写数据，定时备份',
  data: '数据放在哪里',
  dataItems: [['数据库', 'PG、MySQL'], ['D2', '轻量 SQL'], ['KV', '缓存数据'], ['对象存储', '图片和文件'], ['镜像仓库', '构建结果'], ['监控数据', '按团队分开']] as Pair[],
}

const en: typeof zh = {
  title: 'Berth architecture',
  rail: ['Use', 'Entry', 'Services', 'Data'],
  use: 'How you use Berth',
  groups: [
    ['Console', 'Deploy', 'Live logs', 'Charts', 'Terminal'],
    ['CLI / Git', 'berth CLI', 'Git push', 'PR previews', 'From CI'],
    ['AI / API', 'AI tools', 'Publish', 'REST API', 'Tokens'],
  ],
  toEntry: 'Sites and the panel use HTTPS, with certificates renewed for you',
  entry: 'Where visitors come in',
  nodes: [
    ['Traefik', 'Domains, HTTPS, ports'],
    ['Berth Edge', 'Cache, static sites'],
    ['Protection', 'Firewall, attacks'],
    ['Sign-in', 'Choose who can see it'],
    ['Balancing', 'Copies, regions'],
  ],
  toServices: 'Requests go to healthy services only',
  watch: 'Monitoring',
  watchItems: [['Logs', 'Live, searchable'], ['Metrics', 'CPU, traffic'], ['Traces', 'Path of a request'], ['Alerts', 'Chat and email']],
  servers: 'Servers',
  serverItems: [['Your own', 'One is enough'], ['Cloud', 'Added on demand'], ['Private net', 'Links servers'], ['gVisor', 'Isolates programs']],
  panel: 'Control panel (berth-panel)',
  panelItems: ['Build and deploy', 'Approvals', 'Team and roles', 'Secrets'],
  toRun: 'Encrypted instructions to every server',
  run: 'Runs your programs (berth-agent)',
  runItems: ['Sites and APIs', 'Background jobs', 'Cron jobs', 'Workers', 'gRPC services', 'Sandboxes', 'GitHub runners', 'Templates'],
  toPlatform: 'Your programs call these',
  platform: 'Built-in capabilities',
  platformItems: ['KV cache', 'Queues', 'Delayed jobs', 'Config', 'Feature flags'],
  toData: 'Reads, writes and scheduled backups',
  data: 'Where data is kept',
  dataItems: [['Databases', 'PG, MySQL'], ['D2', 'Small SQL'], ['KV', 'Cached data'], ['Objects', 'Images, files'], ['Registry', 'Built images'], ['Telemetry', 'Per team']],
}

/** Drawn on a grid about 40 units wide. */
const ICONS = {
  web: (
    <>
      <rect x="0" y="2" width="44" height="31" rx="4" fill="#d9ecff" stroke="#3b82f6" strokeWidth="1.5" />
      <path d="M 8 24 L 17 15 L 24 20 L 35 10" fill="none" stroke="#f59e0b" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" />
      <line x1="14" y1="38" x2="30" y2="38" stroke="#3b82f6" strokeWidth="2" strokeLinecap="round" />
      <line x1="22" y1="33" x2="22" y2="38" stroke="#3b82f6" strokeWidth="2" />
    </>
  ),
  cli: (
    <>
      <rect x="0" y="2" width="44" height="33" rx="5" fill="#fde6c4" stroke="#e68a1e" strokeWidth="1.5" />
      <path d="M 10 14 L 18 20 L 10 26" fill="none" stroke="#c25e00" strokeWidth="2.2" strokeLinecap="round" strokeLinejoin="round" />
      <line x1="22" y1="26" x2="34" y2="26" stroke="#c25e00" strokeWidth="2.2" strokeLinecap="round" />
    </>
  ),
  mcp: (
    <>
      <rect x="7" y="1" width="30" height="36" rx="5" fill="#d3f4f8" stroke="#0ea5c6" strokeWidth="1.5" />
      <circle cx="22" cy="14" r="3.5" fill="#0ea5c6" />
      <circle cx="14" cy="25" r="2.5" fill="#0284c7" />
      <circle cx="30" cy="25" r="2.5" fill="#0284c7" />
      <line x1="22" y1="17.5" x2="15.5" y2="23" stroke="#0ea5c6" strokeWidth="1.4" />
      <line x1="22" y1="17.5" x2="28.5" y2="23" stroke="#0ea5c6" strokeWidth="1.4" />
    </>
  ),
  traefik: (
    <>
      <circle cx="20" cy="18" r="17" fill="#eb822d" />
      <path d="M 10 18 L 28 18 M 20 11 L 28 18 L 20 25 M 11 13 L 18 13 M 11 23 L 18 23" fill="none" stroke="#ffffff" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" />
    </>
  ),
  edge: (
    <>
      <rect x="0" y="3" width="40" height="9" rx="2.5" fill="#e56c24" />
      <rect x="0" y="14" width="40" height="9" rx="2.5" fill="#ef8736" />
      <rect x="0" y="25" width="40" height="9" rx="2.5" fill="#2563eb" />
      <circle cx="7" cy="7.5" r="1.5" fill="#ffffff" />
      <circle cx="7" cy="18.5" r="1.5" fill="#ffffff" />
      <circle cx="7" cy="29.5" r="1.5" fill="#ffffff" />
    </>
  ),
  waf: (
    <>
      <rect x="3" y="2" width="34" height="32" rx="8" fill="#dbeafe" stroke="#2563eb" strokeWidth="1.5" />
      <path d="M 20 8 L 29 12 L 29 19 C 29 24.5 25 28 20 30 C 15 28 11 24.5 11 19 L 11 12 Z" fill="#2563eb" />
      <path d="M 16.5 18.5 L 19 21 L 24 15.5" fill="none" stroke="#ffffff" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" />
    </>
  ),
  auth: (
    <>
      <rect x="3" y="2" width="34" height="32" rx="8" fill="#e0e7ff" stroke="#3b82f6" strokeWidth="1.5" />
      <path d="M 20 7 L 30 11 L 30 19 C 30 25 25.5 29 20 31 C 14.5 29 10 25 10 19 L 10 11 Z" fill="none" stroke="#2563eb" strokeWidth="2" />
      <line x1="20" y1="12" x2="20" y2="24" stroke="#2563eb" strokeWidth="2" strokeLinecap="round" />
      <line x1="14" y1="18" x2="26" y2="18" stroke="#2563eb" strokeWidth="2" strokeLinecap="round" />
    </>
  ),
  lb: (
    <>
      <rect x="3" y="2" width="34" height="32" rx="8" fill="#e0f2fe" stroke="#0ea5e9" strokeWidth="1.5" />
      <circle cx="20" cy="12" r="3.2" fill="#0ea5e9" />
      <circle cx="12" cy="24" r="3.2" fill="#0ea5e9" />
      <circle cx="28" cy="24" r="3.2" fill="#0ea5e9" />
      <path d="M 18 14.5 L 13.5 21.5 M 22 14.5 L 26.5 21.5 M 15 24 L 25 24" stroke="#0284c7" strokeWidth="1.5" />
    </>
  ),
  db: (
    <>
      <ellipse cx="18" cy="7" rx="14" ry="5" fill="#60a5fa" stroke="#1d4ed8" strokeWidth="1.2" />
      <path d="M 4 7 L 4 27 C 4 30 10.3 32 18 32 C 25.7 32 32 30 32 27 L 32 7" fill="#3b82f6" stroke="#1d4ed8" strokeWidth="1.2" />
      <path d="M 4 17 C 4 20 10.3 22 18 22 C 25.7 22 32 20 32 17" fill="none" stroke="#dbeafe" strokeWidth="1.2" />
    </>
  ),
  otel: (
    <>
      <ellipse cx="18" cy="7" rx="14" ry="4.5" fill="#2dd4bf" stroke="#0f766e" strokeWidth="1.2" />
      <path d="M 4 7 L 4 27 C 4 29.8 10.3 32 18 32 C 25.7 32 32 29.8 32 27 L 32 7" fill="#14b8a6" stroke="#0f766e" strokeWidth="1.2" />
      <path d="M 9 19 L 15 15 L 21 21 L 27 14" fill="none" stroke="#ffffff" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" />
    </>
  ),
  kv: (
    <>
      <polygon points="18,4 33,11 18,18 3,11" fill="#ef4444" stroke="#991b1b" strokeWidth="1" />
      <polygon points="3,17 18,24 33,17 33,22 18,29 3,22" fill="#dc2626" />
      <polygon points="3,25 18,32 33,25 33,29 18,35 3,29" fill="#b91c1c" />
    </>
  ),
  s3: (
    <>
      <path d="M 7 10 L 29 10 L 26 32 L 10 32 Z" fill="#f59e0b" stroke="#b45309" strokeWidth="1.2" />
      <ellipse cx="18" cy="10" rx="11" ry="3.5" fill="#fcd34d" stroke="#b45309" strokeWidth="1.2" />
      <text x="18" y="25" textAnchor="middle" fontSize="9.5" fontWeight="700" fill="#ffffff" fontFamily="var(--font-mono)">S3</text>
    </>
  ),
  reg: (
    <>
      <polygon points="18,3 32,10.5 32,26.5 18,34 4,26.5 4,10.5" fill="#6366f1" stroke="#3730a3" strokeWidth="1.2" />
      <polyline points="4,10.5 18,18 32,10.5" fill="none" stroke="#e0e7ff" strokeWidth="1.2" />
      <line x1="18" y1="18" x2="18" y2="34" stroke="#e0e7ff" strokeWidth="1.2" />
    </>
  ),
  mdb: (
    <>
      <rect x="3" y="5" width="30" height="8" rx="3" fill="#10b981" />
      <rect x="3" y="15" width="30" height="8" rx="3" fill="#059669" />
      <rect x="3" y="25" width="30" height="8" rx="3" fill="#047857" />
      <circle cx="9" cy="9" r="1.5" fill="#ffffff" />
      <circle cx="9" cy="19" r="1.5" fill="#ffffff" />
      <circle cx="9" cy="29" r="1.5" fill="#ffffff" />
    </>
  ),
} satisfies Record<string, ReactNode>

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

function Band({ x = 98, y, w = 888, h, tone, title, solid }: { x?: number; y: number; w?: number; h: number; tone: string; title: string; solid?: boolean }) {
  return (
    <>
      <rect x={x} y={y} width={w} height={h} rx={7} fill={`var(--arch-${tone}-bg)`} stroke={`var(--arch-${tone}-border)`} strokeDasharray={solid ? undefined : '4 3'} />
      <text x={x + 12} y={y + 21} fontSize={14} fontWeight={600} fill="var(--arch-text)">
        {title}
      </text>
    </>
  )
}

function Chip({ x, y, w, h = 32, tone, children }: { x: number; y: number; w: number; h?: number; tone: string; children: string }) {
  return (
    <>
      <rect x={x} y={y} width={w} height={h} rx={5} fill={`var(--arch-${tone}-chip)`} />
      <text x={x + w / 2} y={y + h / 2 + 5} textAnchor="middle" fontSize={13.5} fontWeight={500} fill={`var(--arch-${tone}-fg)`}>
        {children}
      </text>
    </>
  )
}

/** Arrows between two layers, with what passes between them. */
function Link({ y, h, x = 98, w = 888, children }: { y: number; h: number; x?: number; w?: number; children: string }) {
  return (
    <>
      <HollowBiArrow cx={x + w * 0.16} y1={y + 2} y2={y + h - 2} />
      <text x={x + w / 2} y={y + h / 2 + 4.5} textAnchor="middle" fontSize={13} fontWeight={500} fill="var(--arch-proto)">
        {children}
      </text>
      <HollowBiArrow cx={x + w * 0.84} y1={y + 2} y2={y + h - 2} />
    </>
  )
}

function Pillar({ x, y, h, tone, title, items }: { x: number; y: number; h: number; tone: string; title: string; items: Pair[] }) {
  return (
    <>
      <rect x={x} y={y} width={128} height={h} rx={7} fill={`var(--arch-${tone}-bg)`} stroke={`var(--arch-${tone}-border)`} strokeDasharray="4 3" />
      <text x={x + 64} y={y + 23} textAnchor="middle" fontSize={14} fontWeight={600} fill="var(--arch-text)">
        {title}
      </text>
      {items.map(([name, hint], i) => {
        const top = y + 36 + i * 79
        return (
          <g key={name}>
            <rect x={x + 9} y={top} width={110} height={68} rx={6} fill={`var(--arch-${tone}-chip)`} />
            <text x={x + 64} y={top + 30} textAnchor="middle" fontSize={14} fontWeight={600} fill={`var(--arch-${tone}-fg)`}>
              {name}
            </text>
            <text x={x + 64} y={top + 50} textAnchor="middle" fontSize={12} fill={`var(--arch-${tone}-fg)`}>
              {hint}
            </text>
          </g>
        )
      })}
    </>
  )
}

const GROUP_ICONS = ['web', 'cli', 'mcp'] as const
const NODE_ICONS = ['traefik', 'edge', 'waf', 'auth', 'lb'] as const
const DATA_ICONS = ['mdb', 'db', 'kv', 's3', 'reg', 'otel'] as const
// The y and the height of each rail label's layer.
const LAYERS = [[14, 136], [184, 118], [336, 352], [722, 108]] as const

/** The whole platform in four layers: how it is used, where visitors enter, what it runs, where data is kept. */
export function BerthLayersDiagram() {
  const c = pickLang(useLang(), { zh, en, ja: en, es: en })
  const label = `${c.title}. ${[
    [c.use, ...c.groups.flat()],
    [c.entry, ...c.nodes.map((n) => n[0])],
    [c.panel, ...c.panelItems],
    [c.run, ...c.runItems],
    [c.platform, ...c.platformItems],
    [c.watch, ...c.watchItems.map((n) => n[0])],
    [c.servers, ...c.serverItems.map((n) => n[0])],
    [c.data, ...c.dataItems.map((n) => n[0])],
  ]
    .map(([name, ...items]) => `${name}: ${items.join(', ')}`)
    .join('. ')}`

  return (
    <DiagramFrame testId="doc-diagram-layers" title={c.title} className="berth-arch-diagram">
      {/* Scrolls on a phone: shrunk to its width, the text could not be read. */}
      <div className="overflow-x-auto max-sm:pt-9" tabIndex={0} role="group" aria-label={c.title}>
        <svg viewBox="0 0 1000 844" role="img" aria-label={label} className="mx-auto block h-auto w-full min-w-[700px] select-none" fontFamily="var(--font-sans)">
          <rect width={1000} height={844} rx={10} fill="var(--arch-canvas)" />
          <rect x={14} y={14} width={74} height={816} rx={8} fill="var(--arch-rail-bg)" />
          {c.rail.map((name, i) => {
            const cy = LAYERS[i]![0] + LAYERS[i]![1] / 2
            return (
              <g key={name}>
                <rect x={18} y={cy - 17} width={66} height={34} rx={6} fill="var(--arch-rail-pill)" />
                <text x={51} y={cy + 5} textAnchor="middle" fontSize={14} fontWeight={600} fill="var(--arch-rail-fg)">
                  {name}
                </text>
              </g>
            )
          })}

          <Band y={14} h={136} tone="purple" title={c.use} />
          {c.groups.map(([name, ...chips], i) => {
            const x = 110 + i * 290
            return (
              <g key={name}>
                <rect x={x} y={44} width={284} height={96} rx={6} fill="var(--arch-canvas)" fillOpacity={0.5} stroke="var(--arch-purple-border)" strokeDasharray="3 2" />
                <g transform={`translate(${x + 21}, 57)`}>{ICONS[GROUP_ICONS[i]!]}</g>
                <text x={x + 43} y={123} textAnchor="middle" fontSize={13} fontWeight={600} fill="var(--arch-text)">
                  {name}
                </text>
                {chips.map((chip, n) => (
                  <Chip key={chip} x={x + 88 + (n % 2) * 96} y={56 + Math.floor(n / 2) * 40} w={90} tone="purple">
                    {chip}
                  </Chip>
                ))}
              </g>
            )
          })}
          <Link y={150} h={34}>{c.toEntry}</Link>

          <Band y={184} h={118} tone="teal" title={c.entry} />
          {c.nodes.map(([name, hint], i) => {
            const cx = 187 + i * 177.5
            return (
              <g key={name}>
                <g transform={`translate(${cx - 20}, 211)`}>{ICONS[NODE_ICONS[i]!]}</g>
                <text x={cx} y={267} textAnchor="middle" fontSize={14} fontWeight={600} fill="var(--arch-text)">
                  {name}
                </text>
                <text x={cx} y={287} textAnchor="middle" fontSize={12.5} fill="var(--arch-subtext)">
                  {hint}
                </text>
              </g>
            )
          })}
          <Link y={302} h={34}>{c.toServices}</Link>

          <Pillar x={98} y={336} h={352} tone="amber" title={c.watch} items={c.watchItems} />
          <Pillar x={858} y={336} h={352} tone="rose" title={c.servers} items={c.serverItems} />
          <rect x={236} y={336} width={612} height={352} rx={7} fill="var(--arch-canvas)" stroke="var(--arch-arrow-stroke)" strokeDasharray="4 3" />

          <Band x={248} y={348} w={588} h={74} tone="blue" title={c.panel} solid />
          {c.panelItems.map((name, i) => (
            <Chip key={name} x={258 + i * 143} y={380} w={136} tone="blue">
              {name}
            </Chip>
          ))}
          <Link x={248} w={588} y={422} h={28}>{c.toRun}</Link>

          <Band x={248} y={450} w={588} h={112} tone="green" title={c.run} solid />
          {c.runItems.map((name, i) => (
            <Chip key={name} x={258 + (i % 4) * 143} y={481 + Math.floor(i / 4) * 39} w={136} tone="green">
              {name}
            </Chip>
          ))}
          <Link x={248} w={588} y={562} h={28}>{c.toPlatform}</Link>

          <Band x={248} y={590} w={588} h={86} tone="sky" title={c.platform} solid />
          {c.platformItems.map((name, i) => (
            <Chip key={name} x={258 + i * 114.5} y={628} w={108} tone="sky">
              {name}
            </Chip>
          ))}
          <Link y={688} h={34}>{c.toData}</Link>

          <Band y={722} h={108} tone="teal" title={c.data} />
          {c.dataItems.map(([name, hint], i) => {
            const x = 110 + i * 145.4
            return (
              <g key={name}>
                <rect x={x} y={754} width={137} height={64} rx={6} fill="var(--arch-card-bg)" stroke="var(--arch-card-border)" />
                <g transform={`translate(${x + 9}, 767)`}>{ICONS[DATA_ICONS[i]!]}</g>
                <text x={x + 54} y={783} fontSize={14} fontWeight={600} fill="var(--arch-text)">
                  {name}
                </text>
                <text x={x + 54} y={803} fontSize={12} fill="var(--arch-subtext)">
                  {hint}
                </text>
              </g>
            )
          })}
        </svg>
      </div>
    </DiagramFrame>
  )
}
