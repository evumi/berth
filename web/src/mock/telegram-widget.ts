// The Telegram widget preview for VITE_MOCK=1, mirroring notify.WidgetPreview
// (internal/panel/notify/preview.go): the real template, a TelegramWidget stand-in and
// sample public_data in the shape widgetFor produces. Production builds never import it.
import widgetHTML from '../../../internal/panel/notify/widget.html?raw'
import type { WidgetSample } from '@/components/telegram-widget-preview'

const dep = { h: 'shop / api', f: [['Deployment ID', 'dep_7f3k2q']] }
const depZh = { h: 'shop / api', f: [['部署 ID', 'dep_7f3k2q']] }
const alert = { h: 'shop / api', f: [['Window', '5 minutes']] }
const alertZh = { h: 'shop / api', f: [['统计窗口', '5 分钟']] }

const SAMPLES: Record<WidgetSample, Record<'zh' | 'en', object>> = {
  deploying: {
    en: { ...dep, t: 'run', b: 'Deploying', e: 'Deployment · production' },
    zh: { ...depZh, t: 'run', b: '部署中', e: '部署 · production' },
  },
  live: {
    en: { ...dep, t: 'ok', b: 'Live', e: 'Deployment · production' },
    zh: { ...depZh, t: 'ok', b: '已上线', e: '部署 · production' },
  },
  failed: {
    en: { ...dep, t: 'bad', b: 'Failed', e: 'Deployment · production', r: 'Instance ins_1 failed its health check: GET /health: 500.' },
    zh: { ...depZh, t: 'bad', b: '失败', e: '部署 · production', r: 'Instance ins_1 failed its health check: GET /health: 500.' },
  },
  firing: {
    en: { ...alert, t: 'bad', b: 'Firing', e: '5xx rate · production', m: { p: 12.4, q: 5, a: '12.4%', b: 'Threshold 5.0%' } },
    zh: { ...alertZh, t: 'bad', b: '告警中', e: '5xx 错误率 · production', m: { p: 12.4, q: 5, a: '12.4%', b: '阈值 5.0%' } },
  },
  resolved: {
    en: { ...alert, t: 'ok', b: 'Resolved', e: '5xx rate · production', m: { p: 0.8, q: 5, a: '0.8%', b: 'Threshold 5.0%' } },
    zh: { ...alertZh, t: 'ok', b: '已恢复', e: '5xx 错误率 · production', m: { p: 0.8, q: 5, a: '0.8%', b: '阈值 5.0%' } },
  },
}

export function mockWidgetPreview(sample: WidgetSample, lang: 'zh' | 'en', scheme: 'light' | 'dark'): string {
  const data = JSON.stringify(JSON.stringify({ v: 1, ...SAMPLES[sample][lang] })).replace(/</g, '\\u003c')
  const head = `<style>html{color-scheme:${scheme}!important}</style><script>window.TelegramWidget={publicData:${data},onEvent:function(){},offEvent:function(){},ready:function(){},openLink:function(){}};</script>`
  const tail = `<script>(function(){function h(){parent.postMessage({berthWidgetHeight:document.documentElement.scrollHeight},'*')}h();if(window.ResizeObserver)new ResizeObserver(h).observe(document.body)})();</script>`
  return widgetHTML.replace('<head>', '<head>' + head).replace('</body>', tail + '</body>')
}
