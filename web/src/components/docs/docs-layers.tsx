import {
  Archive, Bell, Bot, Boxes, CalendarClock, Cloud, Code2, Database, FileText, FlaskConical, GitBranch, GitPullRequest, Globe, HardDrive, KeyRound,
  Layers, ListOrdered, Lock, Monitor, Network, PlayCircle, Rocket, Server, Shield, Table2, Terminal, Users, Workflow, Zap,
  type LucideIcon,
} from 'lucide-react'
import { pickLang, useLang } from '@/i18n'
import { DiagramFrame } from './docs-diagrams'

type Item = [Icon: LucideIcon, name: string, hint: string]
interface Layer { tone: string; name: string; hint: string; items: Item[] }

const zh: { title: string; layers: Layer[] } = {
  title: 'Berth 由什么组成',
  layers: [
    { tone: 'purple', name: '怎么使用', hint: '选你顺手的', items: [
      [Monitor, '控制台', '在网页上操作'], [Terminal, '命令行', 'berth CLI'], [GitBranch, 'Git 推送', '推送后自动部署'],
      [Workflow, 'GitHub Action', '测试通过再部署'], [Bot, 'AI 工具', '通过 MCP 连接'] ] },
    { tone: 'teal', name: '访客入口', hint: '网站从这里打开', items: [
      [Globe, '域名和 HTTPS', '证书自动续期'], [Zap, '缓存加速', '常用内容直接返回'], [Shield, '安全防护', '防火墙、登录保护'],
      [FileText, '静态网站', '不用运行容器'], [Network, 'TCP / UDP 端口', '游戏、MQTT 等'] ] },
    { tone: 'blue', name: '平台管理', hint: '面板替你做的事', items: [
      [Rocket, '构建和部署', '上线、预览、回滚'], [Users, '团队和权限', '角色、上线审批'], [KeyRound, '变量和密钥', '加密保存'],
      [Bell, '监控和告警', '日志、指标、调用链'], [CalendarClock, '定时和备份', '到点自动执行'] ] },
    { tone: 'green', name: '运行程序', hint: '放进独立容器', items: [
      [Code2, '网站和接口', '可以运行多份'], [ListOrdered, '后台任务', '没有网址的程序'], [PlayCircle, 'Worker', '在线写，直接上线'],
      [FlaskConical, '隔离沙箱', '安全运行 AI 代码'], [GitPullRequest, 'GitHub Runner', '跑 GitHub 的任务'] ] },
    { tone: 'amber', name: '保存数据', hint: '需要哪个开哪个', items: [
      [Database, '数据库', 'PostgreSQL、MySQL 等'], [Table2, 'D2', '轻量 SQL 数据库'], [Layers, 'KV 和队列', '缓存、排队处理'],
      [Archive, '对象存储', '图片、附件等文件'], [HardDrive, '数据盘', '程序自己的文件'] ] },
    { tone: 'rose', name: '服务器', hint: '一台就能开始', items: [
      [Server, '自己的服务器', '不够用就再加'], [Cloud, '云机器', '自动开机和删除'], [Lock, '加密内网', '连接多台服务器'],
      [Boxes, '容器引擎', 'Docker 或 Podman'], [Shield, 'gVisor', '把程序和系统隔开'] ] },
  ],
}

const en: typeof zh = {
  title: 'What Berth is made of',
  layers: [
    { tone: 'purple', name: 'How you use it', hint: 'Pick what suits you', items: [
      [Monitor, 'Console', 'In your browser'], [Terminal, 'Command line', 'berth CLI'], [GitBranch, 'Git push', 'Deploys by itself'],
      [Workflow, 'GitHub Action', 'Deploy after tests'], [Bot, 'AI tools', 'Connected by MCP'] ] },
    { tone: 'teal', name: 'Visitors enter', hint: 'Your sites open here', items: [
      [Globe, 'Domains and HTTPS', 'Certificates renewed'], [Zap, 'Caching', 'Faster repeat visits'], [Shield, 'Protection', 'Firewall and sign-in'],
      [FileText, 'Static sites', 'No container needed'], [Network, 'TCP / UDP ports', 'Games, MQTT'] ] },
    { tone: 'blue', name: 'Management', hint: 'Done by the panel', items: [
      [Rocket, 'Build and deploy', 'Previews, rollback'], [Users, 'Team and roles', 'Release approvals'], [KeyRound, 'Variables', 'Stored encrypted'],
      [Bell, 'Monitoring', 'Logs, metrics, alerts'], [CalendarClock, 'Cron and backups', 'Run on schedule'] ] },
    { tone: 'green', name: 'Your programs', hint: 'In containers', items: [
      [Code2, 'Websites and APIs', 'Several copies'], [ListOrdered, 'Background jobs', 'No address needed'], [PlayCircle, 'Workers', 'Write code online'],
      [FlaskConical, 'Sandboxes', 'Run AI code safely'], [GitPullRequest, 'GitHub runners', 'Run GitHub jobs'] ] },
    { tone: 'amber', name: 'Your data', hint: 'Turn on as needed', items: [
      [Database, 'Databases', 'PostgreSQL, MySQL'], [Table2, 'D2', 'Small SQL database'], [Layers, 'KV and queues', 'Cache, async work'],
      [Archive, 'Object storage', 'Images and files'], [HardDrive, 'Data disks', 'Files of a program'] ] },
    { tone: 'rose', name: 'Servers', hint: 'One is enough', items: [
      [Server, 'Your servers', 'Add more any time'], [Cloud, 'Cloud machines', 'Started as needed'], [Lock, 'Private network', 'Links your servers'],
      [Boxes, 'Container engine', 'Docker or Podman'], [Shield, 'gVisor', 'Isolates programs'] ] },
  ],
}

const W = 960
const ROW = 98
const GAP = 10
const RAIL = 132
const CARD = 154

/** Everything Berth offers, one layer per question a newcomer asks. */
export function BerthLayersDiagram() {
  const c = pickLang(useLang(), { zh, en, ja: en, es: en })
  const height = c.layers.length * (ROW + GAP) - GAP + 4
  const label = `${c.title}. ${c.layers.map((l) => `${l.name}: ${l.items.map((i) => i[1]).join(', ')}`).join('. ')}`

  return (
    <DiagramFrame testId="doc-diagram-layers" title={c.title} className="berth-arch-diagram">
      {/* Scrolls on a phone: shrunk to its width, the text could not be read. */}
      <div className="overflow-x-auto max-sm:pt-9" tabIndex={0} role="group" aria-label={c.title}>
        <svg viewBox={`0 0 ${W} ${height}`} role="img" aria-label={label} className="mx-auto block h-auto w-full min-w-[680px] select-none" fontFamily="var(--font-sans)">
          {c.layers.map((l, row) => {
            const y = 2 + row * (ROW + GAP)
            const fg = `var(--arch-${l.tone}-fg)`
            return (
              <g key={l.tone}>
                <rect x={1} y={y} width={W - 2} height={ROW} rx={12} fill={`var(--arch-${l.tone}-bg)`} stroke={`var(--arch-${l.tone}-border)`} />
                <text x={16} y={y + 46} fontSize={15} fontWeight={500} fill={fg}>
                  {l.name}
                </text>
                <text x={16} y={y + 66} fontSize={12} fill="var(--arch-subtext)">
                  {l.hint}
                </text>
                {l.items.map(([Icon, name, hint], i) => {
                  const x = RAIL + 8 + i * (CARD + 8)
                  return (
                    <g key={name}>
                      <rect x={x} y={y + 9} width={CARD} height={ROW - 18} rx={8} fill="var(--arch-card-bg)" stroke="var(--arch-card-border)" />
                      <Icon x={x + CARD / 2 - 9} y={y + 17} width={18} height={18} color={fg} strokeWidth={1.75} />
                      <text x={x + CARD / 2} y={y + 55} textAnchor="middle" fontSize={13.5} fontWeight={500} fill="var(--arch-text)">
                        {name}
                      </text>
                      <text x={x + CARD / 2} y={y + 74} textAnchor="middle" fontSize={12} fill="var(--arch-subtext)">
                        {hint}
                      </text>
                    </g>
                  )
                })}
              </g>
            )
          })}
        </svg>
      </div>
    </DiagramFrame>
  )
}
