import * as React from 'react'
import { pickLang, useLang } from '@/i18n'
import { DiagramFrame } from './docs-diagrams'

const en = {
  title: 'How Berth fits together',
  desc: 'Visitors reach your services through an ingress server. You manage everything through the panel on the control server, which sends instructions to the ingress and worker servers.',
  visitor: ['Visitors', 'Open your site'],
  team: ['You and your team', 'Console, CLI, Git push, AI tools'],
  ingress: ['Ingress servers', 'Receive visitors'],
  control: ['Control server', 'Manages everything'],
  worker: ['Worker servers', 'Run your programs. Add as many as you need'],
  traefik: ['Traefik', 'Receives HTTPS and picks the service'],
  edge: ['Berth Edge', 'Cache, sign-in, firewall, static sites'],
  panel: ['berth-panel', 'Console, API, scheduling, certificates, alerts'],
  db: ['Panel database', 'SQLite or PostgreSQL'],
  registry: ['Image registry', 'Built images'],
  mesh: ['Headscale', 'Private network'],
  apps: ['Your services', 'Websites, APIs, background jobs, Workers'],
  data: ['Databases and storage', 'PostgreSQL, MySQL, Redis, files'],
  jobs: ['Sandboxes and CI', 'AI code, GitHub Actions jobs'],
  agent: ['berth-agent', 'Carries out what the panel asks'],
  dataplane: ['berth-dataplane', 'Connects services to each other'],
  builder: ['berth-builder', 'Starts only while building'],
  request: 'Visitor request',
  manage: 'Management',
  forward: 'Forward the request',
  routes: 'Routes, certificates',
  deploy: 'Deploy, stop, scale',
}
type Copy = typeof en

const zh: Copy = {
  title: 'Berth 的整体结构',
  desc: '访客经过入口服务器访问你的服务。你通过控制服务器上的面板管理一切，面板再向入口服务器和工作服务器下达指令。',
  visitor: ['访客', '打开你的网站'],
  team: ['你和团队', '控制台、命令行、Git 推送、AI 工具'],
  ingress: ['入口服务器', '接待访客'],
  control: ['控制服务器', '负责管理'],
  worker: ['工作服务器', '运行你的程序，不够用就再加一台'],
  traefik: ['Traefik', '接收 HTTPS 请求，找到对应的服务'],
  edge: ['Berth Edge', '缓存、登录保护、防火墙、静态网站'],
  panel: ['berth-panel', '控制台、接口、调度、证书、告警'],
  db: ['面板数据库', 'SQLite 或 PostgreSQL'],
  registry: ['镜像仓库', '存放构建结果'],
  mesh: ['Headscale', '组成加密内网'],
  apps: ['你的服务', '网站、接口、后台任务、Worker'],
  data: ['数据库和存储', 'PostgreSQL、MySQL、Redis、文件'],
  jobs: ['沙箱和 CI', '运行 AI 代码和 GitHub Actions'],
  agent: ['berth-agent', '执行面板的指令'],
  dataplane: ['berth-dataplane', '让服务之间互相连通'],
  builder: ['berth-builder', '只在构建时启动'],
  request: '访客的请求',
  manage: '管理操作',
  forward: '转发请求',
  routes: '网址规则、证书',
  deploy: '部署、停止、加副本',
}

const W = 960
const H = 640

function Zone({ x, y, w, h, tone, text }: { x: number; y: number; w: number; h: number; tone: string; text: string[] }) {
  return (
    <g>
      <rect x={x} y={y} width={w} height={h} rx={12} fill={`var(--arch-${tone}-bg)`} stroke={`var(--arch-${tone}-border)`} />
      <text x={x + 18} y={y + 28} fontSize={14.5} fontWeight={500} fill="var(--arch-text)">
        {text[0]}
        <tspan dx={10} fontSize={12.5} fontWeight={400} fill="var(--arch-subtext)">
          {text[1]}
        </tspan>
      </text>
    </g>
  )
}

function Card({ x, y, w, h = 58, text }: { x: number; y: number; w: number; h?: number; text: string[] }) {
  return (
    <g>
      <rect x={x} y={y} width={w} height={h} rx={8} fill="var(--arch-card-bg)" stroke="var(--arch-card-border)" />
      <text x={x + w / 2} y={y + h / 2 - 4} textAnchor="middle" fontSize={13.5} fontWeight={500} fill="var(--arch-text)">
        {text[0]}
      </text>
      <text x={x + w / 2} y={y + h / 2 + 15} textAnchor="middle" fontSize={12} fill="var(--arch-subtext)">
        {text[1]}
      </text>
    </g>
  )
}

/** Three kinds of servers, what runs on each, and who talks to whom. */
export function BerthArchDiagram() {
  const c = pickLang(useLang(), { zh, en, ja: en, es: en })
  const id = React.useId()
  const line = { fill: 'none', stroke: 'var(--arch-subtext)', strokeWidth: 1.4, markerEnd: `url(#${id})` }
  const dashed = { ...line, strokeDasharray: '5 4' }
  const label = { fontSize: 12, fill: 'var(--arch-text)' }

  return (
    <DiagramFrame testId="doc-diagram-berth" title={c.title} className="berth-arch-diagram">
      {/* Scrolls on a phone: shrunk to its width, the text could not be read. */}
      <div className="overflow-x-auto max-sm:pt-9" tabIndex={0} role="group" aria-label={c.title}>
        <svg viewBox={`0 0 ${W} ${H}`} role="img" aria-label={`${c.title}. ${c.desc}`} className="mx-auto block h-auto w-full min-w-[680px] select-none" fontFamily="var(--font-sans)">
          <defs>
            <marker id={id} viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto">
              <path d="M 0 1 L 9 5 L 0 9 z" fill="var(--arch-subtext)" />
            </marker>
          </defs>

          <Card x={110} y={8} w={220} text={c.visitor} />
          <Card x={570} y={8} w={270} text={c.team} />
          <path d="M 220 66 V 108" {...line} />
          <path d="M 705 66 V 108" {...dashed} />

          <Zone x={10} y={110} w={420} h={206} tone="teal" text={c.ingress} />
          <Card x={28} y={156} w={384} text={c.traefik} />
          <path d="M 220 214 V 236" {...line} />
          <Card x={28} y={238} w={384} text={c.edge} />

          <Zone x={550} y={110} w={400} h={206} tone="blue" text={c.control} />
          <Card x={568} y={156} w={364} text={c.panel} />
          <Card x={568} y={238} w={148} text={c.db} />
          <Card x={724} y={238} w={100} text={c.registry} />
          <Card x={832} y={238} w={100} text={c.mesh} />

          <path d="M 568 185 H 414" {...dashed} />
          <text x={490} y={176} textAnchor="middle" {...label}>
            {c.routes}
          </text>
          <path d="M 220 316 V 398" {...line} />
          <text x={232} y={361} {...label}>
            {c.forward}
          </text>
          <path d="M 750 316 V 398" {...dashed} />
          <text x={762} y={361} {...label}>
            {c.deploy}
          </text>

          <Zone x={10} y={400} w={940} h={196} tone="green" text={c.worker} />
          <Card x={28} y={444} w={296} text={c.apps} />
          <Card x={332} y={444} w={296} text={c.data} />
          <Card x={636} y={444} w={296} text={c.jobs} />
          <Card x={28} y={520} w={296} text={c.dataplane} />
          <Card x={332} y={520} w={296} text={c.builder} />
          <Card x={636} y={520} w={296} text={c.agent} />

          <path d="M 330 622 H 370" {...line} />
          <text x={380} y={626} {...label}>
            {c.request}
          </text>
          <path d="M 510 622 H 550" {...dashed} />
          <text x={560} y={626} {...label}>
            {c.manage}
          </text>
        </svg>
      </div>
    </DiagramFrame>
  )
}
