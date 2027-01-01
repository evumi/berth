import * as React from 'react'
import { pickLang, useLang, type Lang } from '.'

const zh = {
  loginCta: '一键进入 Demo 体验',
  loginJoining: '正在进入 Demo…',
  loginBadge: '公开在线体验',
  loginHint: (hours: string) => `免注册直接体验部署服务、模板与监控。你创建的项目和服务将在 ${hours} 后自动清除，官方示例项目为只读展示。`,
  adminSignInToggle: '管理员账号登录',
  adminSignInHide: '收起管理员登录',
  bannerTitle: '演示模式',
  bannerBody: (hours: string) => `公开体验环境：新建的项目与服务将在 ${hours} 后自动清理；标记为官方示例的项目为只读保留。`,
  bannerManage: '管理演示模式',
  showcaseBadge: '官方示例 · 只读',
  clearsIn: (left: string) => `${left} 后清除`,
  clearingSoon: '即将清除',
  accountDisabledTitle: '共享 Demo 账号已锁定个人设置',
  accountDisabledBody: '当前登录的是公开共享 Demo 账号，为防止影响其他访客，不可修改姓名、邮箱、密码、两步验证、Passkey 或授权 CLI / OAuth 访问。',
  protectTitle: 'Demo 保留保护',
  protectHint: '开启后，此项目不会被演示模式定时清理，且对普通访客自动保持只读（不可修改、删除或查看敏感变量）。仅平台管理员可切换。',
  protectLabel: '保留此项目作为只读官方示例',
  protectSaved: (on: boolean): string => (on ? '已设为 Demo 保护项目（永不清理）' : '已取消 Demo 保护，将按 TTL 自动清理'),
  // Platform Demo Settings
  pageTitle: '演示模式',
  pageHint: '管理单机公开体验空间、共享体验账号与自动清理策略。',
  disabledTitle: '演示模式未开启',
  disabledBody: '为防止生产环境误操作清数据，演示模式仅通过启动参数开启。请使用 --demo-mode（或环境变量 BERTH_DEMO_MODE=true）启动 berth-panel。',
  disabledCmd: 'berth-panel --demo-mode --demo-ttl 4h',
  statusActive: '已开启',
  workspaceTitle: 'Demo 空间与共享账号',
  workspaceHint: '公开访客通过一键入口免密登录此组织下的普通工程师账号；官方示例项目需由平台管理员在此组织中标记保护。',
  notInitialized: '尚未初始化 Demo 空间，点击下方按钮立即创建独立的 Demo 组织与共享体验账号。',
  initButton: '初始化 Demo 空间',
  initDone: 'Demo 空间已初始化',
  orgLabel: 'Demo 组织',
  userLabel: '公开体验账号',
  protectedCount: '受保护示例项目',
  tempProjectsCount: '当前临时项目',
  tempServicesCount: '当前临时服务',
  ttlTitle: '自动清理周期（TTL）',
  ttlHint: '非保护项目与服务在创建超过此时间后会被后台自动清理（并联动回收镜像与构建缓存）。建议设为 3–5 小时。',
  ttlHoursLabel: '保留时长（小时，1–24）',
  ttlSaved: (hours: number) => `自动清理周期已更新为 ${hours} 小时`,
  cleanupTitle: '立即清理临时资源',
  cleanupHint: '立刻清除 Demo 空间中所有未标记保护的项目与服务，并触发节点镜像/缓存清理。First Org 与受保护示例项目不受影响。',
  cleanupButton: '立即清空临时资源',
  cleanupConfirmTitle: '确认清空所有临时资源？',
  cleanupConfirmBody: '此操作会立即停止并删除 Demo 空间内所有未保护的项目、服务与数据卷，受保护的官方示例项目将被保留。',
  cleanupConfirmLabel: '确认清空',
  cleanupDone: (p: number, s: number) => `已清理 ${p} 个临时项目、${s} 个临时服务`,
  lastSweepLabel: '上次巡检',
  lastSweepSummary: (p: number, s: number) => `清理 ${p} 个项目、${s} 个服务`,
  exemptTitle: '沙箱限制豁免',
  exemptHint: '被豁免的组织，成员和机器令牌创建沙箱时不受演示模式的规格上限限制；令牌权限和组织配额照常检查。共享 Demo 组织不能豁免。',
  exemptSaved: (on: boolean): string => (on ? '已豁免，不受演示模式沙箱上限限制' : '已恢复演示模式沙箱上限'),
}

const en: typeof zh = {
  loginCta: 'Try Live Demo',
  loginJoining: 'Entering demo…',
  loginBadge: 'Public Live Demo',
  loginHint: (hours: string) => `Explore deployments, templates, and logs without signing up. Projects and services you create are removed automatically after ${hours}; official showcase projects are read-only.`,
  adminSignInToggle: 'Platform admin sign in',
  adminSignInHide: 'Hide admin sign in',
  bannerTitle: 'Demo mode',
  bannerBody: (hours: string) => `Public demo workspace: new projects and services are automatically cleaned up after ${hours}; showcase projects stay read-only.`,
  bannerManage: 'Demo settings',
  showcaseBadge: 'Showcase · Read-only',
  clearsIn: (left: string) => `Clears in ${left}`,
  clearingSoon: 'Clearing soon',
  accountDisabledTitle: 'Account settings are locked on the shared demo account',
  accountDisabledBody: 'You are signed in with the public shared demo account. Profile, email, password, 2FA, passkeys, and OAuth grants cannot be modified so other visitors are unaffected.',
  protectTitle: 'Demo protection',
  protectHint: 'Protected projects are never removed by the demo TTL sweeper and appear read-only to visitors (no edits, deletes, terminal, or secret reveals). Platform admins only.',
  protectLabel: 'Keep this project as a read-only official showcase',
  protectSaved: (on: boolean) => (on ? 'Project protected from demo cleanup' : 'Demo protection removed; project will follow demo TTL'),
  pageTitle: 'Demo mode',
  pageHint: 'Manage the public single-VM demo workspace, shared visitor account, and automatic TTL cleanup.',
  disabledTitle: 'Demo mode is off',
  disabledBody: 'To prevent accidental data loss in production, demo mode can only be enabled at startup. Start berth-panel with --demo-mode (or BERTH_DEMO_MODE=true).',
  disabledCmd: 'berth-panel --demo-mode --demo-ttl 4h',
  statusActive: 'Active',
  workspaceTitle: 'Demo workspace & shared account',
  workspaceHint: 'Visitors enter via one-click sign-in as an eng member of this dedicated org. Mark showcase projects as protected inside this org to keep them read-only.',
  notInitialized: 'The demo workspace has not been initialized yet. Initialize it now to create the dedicated demo org and shared visitor account.',
  initButton: 'Initialize demo workspace',
  initDone: 'Demo workspace initialized',
  orgLabel: 'Demo org',
  userLabel: 'Shared demo account',
  protectedCount: 'Protected showcases',
  tempProjectsCount: 'Temporary projects',
  tempServicesCount: 'Temporary services',
  ttlTitle: 'Auto-cleanup lifetime (TTL)',
  ttlHint: 'Unprotected projects and services older than this lifetime are automatically torn down along with unused images and build cache. Recommended: 3–5 hours.',
  ttlHoursLabel: 'Retention (hours, 1–24)',
  ttlSaved: (hours: number) => `Demo cleanup TTL updated to ${hours}h`,
  cleanupTitle: 'Clean temporary resources now',
  cleanupHint: 'Immediately delete every unprotected project and service in the demo workspace and trigger node cache cleanup. First Org and protected showcase projects are untouched.',
  cleanupButton: 'Clean temporary resources',
  cleanupConfirmTitle: 'Clean all temporary demo resources?',
  cleanupConfirmBody: 'This immediately stops and removes every unprotected project, service, and volume in the demo workspace. Protected showcase projects remain intact.',
  cleanupConfirmLabel: 'Clean now',
  cleanupDone: (p: number, s: number) => `Cleaned ${p} temporary projects and ${s} services`,
  lastSweepLabel: 'Last sweep',
  lastSweepSummary: (p: number, s: number) => `${p} projects, ${s} services deleted`,
  exemptTitle: 'Sandbox limit exemptions',
  exemptHint: 'Members and machine tokens of an exempt organization can create sandboxes above the demo limits. Token scopes and organization quotas still apply. The shared demo organization cannot be exempt.',
  exemptSaved: (on: boolean): string => (on ? 'Demo sandbox limits lifted' : 'Demo sandbox limits restored'),
}

const ja: typeof zh = {
  ...en,
  loginCta: 'デモをすぐに体験',
  loginJoining: 'デモに入っています…',
  loginBadge: '公開ライブデモ',
  loginHint: (hours: string) => `登録不要でデプロイやログを体験できます。作成したプロジェクトとサービスは ${hours} 後に自動削除されます（公式サンプルは読み取り専用）。`,
  adminSignInToggle: '管理者ログイン',
  adminSignInHide: '管理者ログインを隠す',
  bannerTitle: 'デモモード',
  bannerBody: (hours: string) => `公開デモ環境：作成したプロジェクトとサービスは ${hours} 後に自動削除されます。サンプルプロジェクトは読み取り専用です。`,
  bannerManage: 'デモ設定',
  showcaseBadge: '公式サンプル · 読取専用',
  clearsIn: (left: string) => `${left} 後に削除`,
  clearingSoon: 'まもなく削除',
  accountDisabledTitle: '共有デモアカウントの設定は変更できません',
  accountDisabledBody: '公開デモアカウントでは、プロフィール、メール、パスワード、2FA、パスキー、OAuth の変更は無効化されています。',
  protectTitle: 'デモ保護',
  protectLabel: '読み取り専用の公式サンプルとして保持する',
  pageTitle: 'デモモード',
  disabledTitle: 'デモモードは無効です',
  statusActive: '有効',
  cleanupButton: '一時リソースを今すぐ削除',
  exemptTitle: 'サンドボックス上限の免除',
  exemptHint: '免除した組織のメンバーとマシントークンは、デモモードの上限を超えるサンドボックスを作成できます。トークンの権限と組織のクォータは引き続き適用されます。共有デモ組織は免除できません。',
  exemptSaved: (on: boolean): string => (on ? 'デモの上限を免除しました' : 'デモの上限を元に戻しました'),
}

const es: typeof zh = {
  ...en,
  loginCta: 'Probar Demo en Vivo',
  loginJoining: 'Entrando al demo…',
  loginBadge: 'Demo Público',
  loginHint: (hours: string) => `Explora despliegues, plantillas y registros sin registrarte. Los proyectos y servicios creados se eliminan automáticamente tras ${hours}; los ejemplos oficiales son de solo lectura.`,
  adminSignInToggle: 'Acceso de administrador',
  adminSignInHide: 'Ocultar acceso de administrador',
  bannerTitle: 'Modo demo',
  bannerBody: (hours: string) => `Espacio demo público: los nuevos proyectos y servicios se eliminan tras ${hours}; los ejemplos protegidos son de solo lectura.`,
  bannerManage: 'Ajustes de demo',
  showcaseBadge: 'Ejemplo · Solo lectura',
  clearsIn: (left: string) => `Se limpia en ${left}`,
  clearingSoon: 'Limpiando pronto',
  accountDisabledTitle: 'Ajustes bloqueados en la cuenta demo compartida',
  accountDisabledBody: 'Has iniciado sesión con la cuenta demo pública. No se pueden modificar el perfil, correo, contraseña, 2FA, passkeys ni accesos OAuth.',
  protectTitle: 'Protección demo',
  protectLabel: 'Mantener como ejemplo oficial de solo lectura',
  pageTitle: 'Modo demo',
  disabledTitle: 'Modo demo desactivado',
  statusActive: 'Activo',
  cleanupButton: 'Limpiar recursos temporales',
  exemptTitle: 'Exenciones del límite de sandboxes',
  exemptHint: 'Los miembros y tokens de máquina de una organización exenta pueden crear sandboxes por encima de los límites de la demo. Se siguen aplicando los permisos del token y las cuotas. La organización demo compartida no puede estar exenta.',
  exemptSaved: (on: boolean): string => (on ? 'Límites de demo eliminados' : 'Límites de demo restaurados'),
}

export function useDemoText() {
  return pickLang(useLang(), { zh, en, ja, es })
}

/** Ticks once per minute while enabled so demo expiration countdowns stay fresh. */
export function useDemoNow(enabled: boolean): number {
  const [now, setNow] = React.useState(() => Date.now())
  React.useEffect(() => {
    if (!enabled) return
    const id = window.setInterval(() => setNow(Date.now()), 60_000)
    return () => window.clearInterval(id)
  }, [enabled])
  return now
}

export function formatDemoHours(lang: Lang, ttlSeconds: number): string {
  const hrs = Math.max(1, Math.round(ttlSeconds / 3600))
  if (lang === 'zh') return `${hrs} 小时`
  if (lang === 'ja') return `${hrs} 時間`
  if (lang === 'es') return `${hrs} h`
  return hrs === 1 ? '1 hour' : `${hrs} hours`
}

export function formatDemoRemaining(lang: Lang, createdAt: string, ttlSeconds: number, nowMs = Date.now()): string | null {
  const createdMs = Date.parse(createdAt)
  if (!Number.isFinite(createdMs) || ttlSeconds <= 0) return null
  const leftMs = createdMs + ttlSeconds * 1000 - nowMs
  if (leftMs <= 60_000) return null
  const totalMin = Math.floor(leftMs / 60_000)
  const h = Math.floor(totalMin / 60)
  const m = totalMin % 60
  if (lang === 'zh') return h > 0 ? `${h}小时${m > 0 ? `${m}分` : ''}` : `${m}分钟`
  if (lang === 'ja') return h > 0 ? `${h}時間${m > 0 ? `${m}分` : ''}` : `${m}分`
  return h > 0 ? `${h}h${m > 0 ? ` ${m}m` : ''}` : `${m}m`
}
