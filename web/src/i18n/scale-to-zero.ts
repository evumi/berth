import { pickLang, useLang } from '.'

const zh = {
  title: '空闲缩容至零（Scale-to-Zero）',
  description: '无状态公网 HTTP 服务在空闲超过阈值后自动停止生产容器以节省内存和 CPU；收到下一次 HTTP 请求时自动唤醒并放行流量。',
  enable: '启用空闲自动休眠',
  enableHint: '仅在生产环境生效。唤醒时直接复用上次在线镜像，无需重新构建。',
  idleMinutes: '空闲休眠阈值（分钟）',
  idleHint: '5–1440 分钟（默认 15 分钟）。',
  wakeTimeout: '唤醒等待超时（秒）',
  wakeTimeoutHint: '15–180 秒（默认 60 秒）。',
  statusSleeping: '休眠中',
  statusAwake: '运行中',
  statusOff: '未启用',
  sleepNow: '立即休眠',
  wakeNow: '立即唤醒',
  saved: '缩容至零设置已保存',
  slept: '服务已缩容至零进入休眠',
  woke: '已触发服务唤醒',
  ineligible: '当前服务不符合缩容至零条件：需要为无状态、未挂载持久化卷和 DuckDB、且对外公开的 HTTP 服务。',
  pausedNote: '服务处于手动暂停状态，恢复服务后缩容至零才会生效。',
}

const en: typeof zh = {
  title: 'Scale to zero',
  description: 'Automatically stop production containers after an idle period to free memory and CPU, then wake on the next HTTP request.',
  enable: 'Enable idle scale-to-zero',
  enableHint: 'Applies to production. Waking reuses the last live image with no rebuild.',
  idleMinutes: 'Idle timeout (minutes)',
  idleHint: '5–1440 minutes (default 15).',
  wakeTimeout: 'Wake wait timeout (seconds)',
  wakeTimeoutHint: '15–180 seconds (default 60).',
  statusSleeping: 'Sleeping',
  statusAwake: 'Awake',
  statusOff: 'Off',
  sleepNow: 'Sleep now',
  wakeNow: 'Wake now',
  saved: 'Scale-to-zero settings saved',
  slept: 'Service scaled to zero',
  woke: 'Service wake triggered',
  ineligible: 'Only stateless public HTTP services without volumes or DuckDB can scale to zero.',
  pausedNote: 'This service is manually paused. Resume it before scale-to-zero takes effect.',
}

const ja: typeof zh = {
  title: 'スケールトゥゼロ（アイドル時休止）',
  description: 'ステートレスな公開 HTTP サービスをアイドル時に自動停止してリソースを節約し、次の HTTP リクエストで自動的に起動します。',
  enable: 'アイドル時の自動休止を有効にする',
  enableHint: '本番環境に適用されます。復帰時は前回の稼働イメージを再利用するため再ビルド不要です。',
  idleMinutes: 'アイドル時間（分）',
  idleHint: '5〜1440 分（デフォルト 15 分）。',
  wakeTimeout: '起動待機タイムアウト（秒）',
  wakeTimeoutHint: '15〜180 秒（デフォルト 60 秒）。',
  statusSleeping: '休止中',
  statusAwake: '稼働中',
  statusOff: 'オフ',
  sleepNow: '今すぐ休止',
  wakeNow: '今すぐ起動',
  saved: 'スケールトゥゼロ設定を保存しました',
  slept: 'サービスを休止しました',
  woke: 'サービスの起動を開始しました',
  ineligible: 'ボリュームや DuckDB を持たないステートレスな公開 HTTP サービスのみ利用できます。',
  pausedNote: 'サービスは手動で一時停止中です。再開後にスケールトゥゼロが有効になります。',
}

const es: typeof zh = {
  title: 'Escalar a cero',
  description: 'Detiene los contenedores de producción tras un periodo de inactividad para liberar recursos y los despierta con la siguiente solicitud HTTP.',
  enable: 'Activar suspensión por inactividad',
  enableHint: 'Se aplica a producción. Al despertar reutiliza la última imagen activa sin reconstruir.',
  idleMinutes: 'Tiempo de inactividad (minutos)',
  idleHint: '5–1440 minutos (predeterminado 15).',
  wakeTimeout: 'Tiempo de espera al despertar (segundos)',
  wakeTimeoutHint: '15–180 segundos (predeterminado 60).',
  statusSleeping: 'Suspendido',
  statusAwake: 'Activo',
  statusOff: 'Desactivado',
  sleepNow: 'Suspender ahora',
  wakeNow: 'Despertar ahora',
  saved: 'Configuración de escalado a cero guardada',
  slept: 'Servicio escalado a cero',
  woke: 'Reactivación del servicio iniciada',
  ineligible: 'Solo los servicios HTTP públicos sin estado, volúmenes ni DuckDB admiten escalar a cero.',
  pausedNote: 'Este servicio está pausado manualmente. Reanúdalo para que aplique el escalado a cero.',
}

export const scaleToZeroText = { zh, en, ja, es }

export function useScaleToZeroText() {
  return pickLang(useLang(), scaleToZeroText)
}
