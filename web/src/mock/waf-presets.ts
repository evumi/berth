import type { WAFCondition, WAFPreset, WAFRule } from '@/lib/waf'

// The catalogue of internal/core/wafpresets.go as the API lists it. `build` fills the rules a
// preset generates for the given parameters (the defaults when none are given).
type Params = Record<string, string[]>
type Entry = Omit<WAFPreset, 'rules' | 'available'> & { name: string; build?: (p: Params) => { name: string; conditions: WAFCondition[]; rate?: WAFRule['rate'] }[] }

const path = (op: WAFCondition['op'], values: string[], not = false): WAFCondition => ({ field: 'path', op, values, ...(not ? { not } : {}) })
const method = (...values: string[]): WAFCondition => ({ field: 'method', op: 'in', values })
const ua = (...values: string[]): WAFCondition => ({ field: 'user_agent', op: 'contains', values })

const loginPaths = ['/login', '/signin', '/sign-in', '/session', '/auth/login', '/api/login', '/api/auth/login', '/users/sign_in']
const signupPaths = ['/signup', '/sign-up', '/register', '/api/register', '/api/auth/register', '/forgot-password', '/password/forgot', '/password/reset', '/api/auth/forgot-password', '/users/password']
const archives = ['backup', 'backups', 'site', 'www', 'wwwroot', 'website', 'dump', 'database', 'db', 'public_html', 'html', 'web', 'app', 'source'].flatMap(n => ['.zip', '.tar', '.tar.gz', '.tgz', '.rar', '.7z'].map(e => `/${n}${e}`))

export const CATALOGUE: Entry[] = [
  { id: 'rest-api-compat', name: 'REST API compatibility', version: 1, category: 'compat', kind: 'setting', recommended: true, risk: 'low', requires: ['api_compat'], params: [] },
  { id: 'dotfile-probes', name: 'Dotfile probes', version: 1, category: 'probes', kind: 'rules', action: 'block', recommended: true, risk: 'low', params: [], build: () => [{ name: 'Dotfile probes', conditions: [path('contains', ['/.']), path('under', ['/.well-known'], true)] }] },
  { id: 'wordpress-probes', name: 'WordPress probes', version: 2, category: 'probes', kind: 'rules', action: 'block', recommended: true, risk: 'low', params: [], build: () => [{ name: 'WordPress probes', conditions: [path('under', ['/wp-admin', '/wp-login.php', '/wp-content', '/wp-includes', '/xmlrpc.php'])] }] },
  { id: 'admin-tool-probes', name: 'Admin tool probes', version: 1, category: 'probes', kind: 'rules', action: 'block', recommended: true, risk: 'low', params: [], build: () => [{ name: 'Admin tool probes', conditions: [path('under', ['/phpmyadmin', '/pma', '/myadmin', '/mysqladmin', '/dbadmin', '/adminer', '/adminer.php', '/manager/html', '/jmx-console', '/web-console', '/solr'])] }] },
  { id: 'backup-archive-probes', name: 'Backup archive probes', version: 1, category: 'probes', kind: 'rules', action: 'block', recommended: true, risk: 'low', params: [], build: () => [{ name: 'Backup archive probes', conditions: [path('equals', archives)] }] },
  { id: 'framework-debug', name: 'Framework debug endpoints', version: 1, category: 'probes', kind: 'rules', action: 'block', recommended: false, risk: 'medium', params: [], build: () => [{ name: 'Framework debug endpoints', conditions: [path('under', ['/actuator', '/server-status', '/server-info', '/cgi-bin', '/debug/pprof', '/_profiler', '/telescope', '/_debugbar', '/elmah.axd', '/trace.axd']), path('under', ['/actuator/health'], true)] }] },
  { id: 'script-clients', name: 'Script clients', version: 1, category: 'bots', kind: 'rules', action: 'log', recommended: false, risk: 'high', params: [{ name: 'paths', kind: 'paths', required: false }],
    build: p => [{ name: 'Script clients', conditions: [ua('python-requests', 'python-urllib', 'go-http-client', 'okhttp', 'libwww-perl', 'scrapy', 'aiohttp', 'httpx', 'node-fetch', 'axios', 'curl/', 'wget/', 'java/', 'php/'), ...(p.paths?.length ? [path('under', p.paths)] : [])] }] },
  { id: 'ai-crawlers', name: 'AI crawlers', version: 1, category: 'bots', kind: 'rules', action: 'block', recommended: false, risk: 'medium', params: [], build: () => [{ name: 'AI crawlers', conditions: [ua('gptbot', 'claudebot', 'claude-web', 'anthropic-ai', 'ccbot', 'bytespider', 'perplexitybot', 'amazonbot', 'meta-externalagent', 'diffbot', 'petalbot', 'imagesiftbot', 'omgilibot', 'youbot', 'cohere-ai')] }] },
  { id: 'empty-user-agent', name: 'Empty user agent', version: 1, category: 'bots', kind: 'rules', action: 'log', recommended: false, risk: 'medium', params: [], build: () => [{ name: 'Empty user agent', conditions: [{ field: 'user_agent', op: 'empty' }] }] },
  { id: 'login-rate-limit', name: 'Login rate limit', version: 1, category: 'rate', kind: 'rules', action: 'block', recommended: true, risk: 'medium', requires: ['rate_limit'], params: [{ name: 'paths', kind: 'paths', required: false, default: loginPaths }], build: p => [{ name: 'Login rate limit', conditions: [path('equals', p.paths ?? loginPaths), method('POST')], rate: { requests: 10, window_seconds: 60 } }] },
  { id: 'signup-rate-limit', name: 'Signup and reset rate limit', version: 1, category: 'rate', kind: 'rules', action: 'block', recommended: false, risk: 'medium', requires: ['rate_limit'], params: [{ name: 'paths', kind: 'paths', required: false, default: signupPaths }], build: p => [{ name: 'Signup and reset rate limit', conditions: [path('equals', p.paths ?? signupPaths), method('POST')], rate: { requests: 5, window_seconds: 60 } }] },
  { id: 'api-rate-limit', name: 'API flood guard', version: 1, category: 'rate', kind: 'rules', action: 'log', recommended: false, risk: 'medium', requires: ['rate_limit'], params: [{ name: 'paths', kind: 'paths', required: false, default: ['/api'] }], build: p => [{ name: 'API flood guard', conditions: [path('under', p.paths ?? ['/api'])], rate: { requests: 600, window_seconds: 60 } }] },
  { id: 'admin-allowlist', name: 'Admin allowlist', version: 1, category: 'access', kind: 'rules', action: 'block', recommended: false, risk: 'medium', params: [{ name: 'paths', kind: 'paths', required: false, default: ['/admin'] }, { name: 'allowed', kind: 'cidrs', required: true }],
    build: p => (p.allowed?.length ? [{ name: 'Admin allowlist', conditions: [path('under', p.paths ?? ['/admin']), { field: 'client_ip', op: 'in', values: p.allowed, not: true }] }] : []) },
  { id: 'ip-denylist', name: 'IP denylist', version: 1, category: 'access', kind: 'rules', action: 'block', recommended: false, risk: 'low', params: [{ name: 'cidrs', kind: 'cidrs', required: true }], build: p => (p.cidrs?.length ? [{ name: 'IP denylist', conditions: [{ field: 'client_ip', op: 'in', values: p.cidrs }] }] : []) },
  { id: 'readonly-paths', name: 'Read-only paths', version: 1, category: 'access', kind: 'rules', action: 'block', recommended: false, risk: 'low', params: [{ name: 'paths', kind: 'paths', required: false, default: ['/static', '/assets', '/public'] }], build: p => [{ name: 'Read-only paths', conditions: [path('under', p.paths ?? ['/static', '/assets', '/public']), method('POST', 'PUT', 'PATCH', 'DELETE')] }] },
  { id: 'country-block', name: 'Blocked countries', version: 1, category: 'geo', kind: 'rules', action: 'block', recommended: false, risk: 'medium', requires: ['geo'], params: [{ name: 'countries', kind: 'countries', required: true }], build: p => (p.countries?.length ? [{ name: 'Blocked countries', conditions: [{ field: 'country', op: 'in', values: p.countries }] }] : []) },
  { id: 'country-allow', name: 'Allowed countries only', version: 1, category: 'geo', kind: 'rules', action: 'block', recommended: false, risk: 'medium', requires: ['geo'], params: [{ name: 'countries', kind: 'countries', required: true }], build: p => (p.countries?.length ? [{ name: 'Allowed countries only', conditions: [{ field: 'country', op: 'in', values: p.countries, not: true }] }] : []) },
]

const NOT_YET: Record<string, string> = { rate_limit: 'rate limiting is not available yet' }

export function presetViews(): WAFPreset[] {
  return CATALOGUE.map(({ build, name: _name, ...p }) => {
    const reason = p.requires?.map(r => NOT_YET[r]).find(Boolean)
    const defaults = Object.fromEntries(p.params.map(d => [d.name, d.default ?? []]))
    const rules = (build?.(defaults) ?? []).map(r => ({ id: '', code: 0, enabled: true, scope: 'all' as const, action: p.action ?? 'block', preset: { id: p.id, version: p.version }, ...r }))
    return { ...p, available: !reason, ...(reason ? { unavailable_reason: reason } : {}), rules }
  })
}

export const WAF_PRESETS = CATALOGUE
