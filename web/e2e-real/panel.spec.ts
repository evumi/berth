import { test, expect, type Page, type Response } from '@playwright/test'

// One serial walk through the panel against the real API (see playwright.real.config.ts). Each
// step leaves state the next one uses, like a person setting Berth up for the first time.

const OUT = 'screenshots/real'
const OWNER = { name: 'Ada Admin', email: 'ada@example.com', password: 'ada-password-123', org: 'Acme Labs' }
const SEED = { email: 'bob@example.com' } // created by the devserver right after /setup
const SECRET = 'sk_live_REAL_E2E_never-shown-9QxZ'
const SECRET_LAST4 = SECRET.slice(-4)
const DOMAIN = 'whoami.example.org'
// More write-only secrets the UI sends once and must never get back.
const S3_SECRET = 'S3-secret-REAL-E2E-wJalrXUtnFEMI-K7MDENG'
const HOOK_URL = 'https://hooks.example.com/berth/T0-real-e2e-hook-path'

test.describe.configure({ mode: 'serial' })

let page: Page
const bodies: Promise<{ url: string; text: string }>[] = []
const apiErrors: string[] = []
// Chromium logs every blocked script/style/connection as a console message.
const cspViolations: string[] = []
let orgId = ''
let serviceUrl = ''
let projectId = ''
let dbUrl = ''

async function shot(name: string) {
  await page.evaluate(() => document.fonts.ready)
  // Full-page captures pin the sticky tab bar where the page was scrolled; start at the top.
  await page.evaluate(() => window.scrollTo(0, 0))
  await page.waitForTimeout(400)
  await page.screenshot({ path: `${OUT}/${name}.png`, fullPage: true, animations: 'disabled' })
}

function watch(p: Page) {
  p.on('response', (r: Response) => {
    const url = r.url()
    if (!url.includes('/api/v1/')) return
    // 501 (templates are P2) and 503 (no orchestrator) are expected here; the UI handles both.
    if (r.status() >= 500 && r.status() !== 501 && r.status() !== 503) apiErrors.push(`${r.status()} ${url}`)
    // SSE bodies never finish; nothing here opens one, but skip them to be safe.
    if ((r.headers()['content-type'] ?? '').includes('text/event-stream')) return
    bodies.push(
      r
        .text()
        .then((text) => ({ url, text }))
        .catch(() => ({ url, text: '' })),
    )
  })
  p.on('pageerror', (e) => apiErrors.push(`page error: ${e.message}`))
  p.on('console', (m) => {
    if (/Content Security Policy|CSP violation/i.test(m.text())) cspViolations.push(m.text().slice(0, 300))
  })
}

test.beforeAll(async ({ browser }) => {
  const ctx = await browser.newContext()
  await ctx.addInitScript(() => {
    // Name the directive and the blocked thing in the console, on top of Chromium's own line.
    document.addEventListener('securitypolicyviolation', (e) =>
      console.error(`CSP violation: ${e.violatedDirective} ${e.blockedURI} ${e.sample}`),
    )
    localStorage.setItem('berth_lang', 'en')
    localStorage.setItem('berth_theme', 'light')
  })
  page = await ctx.newPage()
  watch(page)
})

test.afterAll(async () => {
  await page.context().close()
})

test('first-run setup creates the owner and the team', async () => {
  await page.goto('/')
  await expect(page).toHaveURL(/\/setup/)
  await expect(page.getByRole('heading', { name: 'Create the admin account' })).toBeVisible()
  await page.getByLabel('Your name').fill(OWNER.name)
  await page.getByLabel('Email').fill(OWNER.email)
  await page.getByLabel('Password').fill(OWNER.password)
  await page.getByLabel('Team name').fill(OWNER.org)
  await shot('01-setup')
  await page.getByRole('button', { name: 'Create and continue' }).click()
  await expect(page.getByRole('heading', { name: 'Projects', exact: true })).toBeVisible()
  orgId = /\/o\/(org_[a-z0-9]+)/.exec(page.url())?.[1] ?? ''
  expect(orgId).not.toBe('')
  await shot('02-projects-empty')
})

test('sign out and sign back in', async () => {
  await page.context().clearCookies()
  await page.goto('/login')
  await expect(page.getByRole('heading', { name: 'Sign in to Berth' })).toBeVisible()
  await page.getByLabel('Email').fill(OWNER.email)
  await page.getByLabel('Password').fill('wrong password')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page.getByText('Email or password is incorrect.')).toBeVisible()
  await page.getByLabel('Password').fill(OWNER.password)
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page.getByRole('heading', { name: 'Projects', exact: true })).toBeVisible()
  // CSRF cookie is readable by the SPA (double submit), the session cookie is not.
  const cookies = await page.context().cookies()
  expect(cookies.find((c) => c.name === 'berth_csrf')?.httpOnly).toBe(false)
  expect(cookies.find((c) => c.name === 'berth_session')?.httpOnly).toBe(true)
  await shot('03-login-done')
})

test('create a project', async () => {
  await page.getByRole('button', { name: 'New project' }).first().click()
  await page.getByLabel('Project name').fill('Website')
  await page.getByRole('button', { name: 'Create', exact: true }).click()
  await expect(page.getByRole('heading', { name: 'Website' })).toBeVisible()
  await expect(page.getByText('No services in this project')).toBeVisible()
  projectId = /\/projects\/(prj_[a-z0-9]+)/.exec(page.url())?.[1] ?? ''
  expect(projectId).not.toBe('')
  await shot('04-project-empty')
})

test('create an image service without deploying', async () => {
  await page.getByRole('link', { name: 'New service' }).first().click()
  await expect(page.getByRole('heading', { name: 'New service' })).toBeVisible()
  await page.getByRole('radio', { name: /Docker image/ }).click()
  await page.getByLabel('Image').fill('traefik/whoami')
  await expect(page.getByLabel('Service name')).toHaveValue('whoami')
  await shot('05-wizard-source')
  await page.getByRole('button', { name: 'Next' }).click()
  // Generated address preview from /me base_domain + org slug, same rule as the API.
  await expect(page.getByText('https://whoami-production.acme-labs.berth.example.com')).toBeVisible()
  await shot('06-wizard-domain')
  await page.getByRole('button', { name: 'Next' }).click()
  await expect(page.getByRole('heading', { name: 'Looks good? Deploy it' })).toBeVisible()
  await expect(page.getByText('Port 80')).toBeVisible()
  await shot('07-wizard-confirm')
  await page.getByRole('button', { name: 'Create without deploying' }).click()
  await expect(page).toHaveURL(/\/services\/svc_/)
  serviceUrl = new URL(page.url()).pathname
  await expect(page.getByRole('heading', { name: 'whoami' })).toBeVisible()
  await expect(page.getByText('Never deployed')).toBeVisible()
  // Readiness hints come from the API's codes, translated.
  await expect(page.getByText('No health check path, so we only check that the port accepts connections.', { exact: false })).toBeVisible()
  await expect(page.getByText('Only 1 replica: deploys have no downtime', { exact: false })).toBeVisible()
  await shot('08-service-created')
})

test('settings: a command argument with spaces survives a port-only edit', async () => {
  const cmd = ['sh', '-c', 'echo migrate && exec /whoami']
  await page.getByRole('navigation', { name: 'whoami' }).getByRole('link', { name: 'Settings' }).click()
  for (const [i, arg] of cmd.entries()) {
    await page.getByRole('button', { name: 'Add argument' }).click()
    await page.getByRole('textbox', { name: `Argument ${i + 1}` }).fill(arg)
  }
  const patch = () => page.waitForResponse((r) => /\/services\/svc_[a-z0-9]+$/.test(r.url()) && r.request().method() === 'PATCH')
  let res = patch()
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  expect((await res).status()).toBe(200)
  expect((await res).request().postDataJSON().command).toEqual(cmd)

  await page.locator('#s-port').fill('8080')
  res = patch()
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  const r2 = await res
  expect(r2.status(), await r2.text()).toBe(200)
  // Only what changed goes out; the stored argv comes back as it was.
  expect('command' in r2.request().postDataJSON()).toBe(false)
  expect((await r2.json()).command).toEqual(cmd)
  await page.reload()
  const args = page.getByRole('group', { name: 'Start command' }).getByRole('textbox')
  await expect(args).toHaveCount(3)
  expect(await args.evaluateAll((els) => els.map((e) => (e as HTMLInputElement).value))).toEqual(cmd)
  // Back to port 80 so the steps below see the service as created.
  await page.locator('#s-port').fill('80')
  res = patch()
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  expect((await res).status()).toBe(200)
  await page.getByRole('navigation', { name: 'whoami' }).getByRole('link', { name: 'Deployments' }).click()
})

test('variables are write-only', async () => {
  await page.getByRole('link', { name: 'Variables' }).click()
  await expect(page.getByText('No variables yet')).toBeVisible()
  await page.getByRole('button', { name: 'Add variable' }).first().click()
  await page.getByLabel('Name').fill('API_TOKEN')
  await page.getByPlaceholder('Enter value').fill(SECRET)
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(page.getByText('Saved 1 variable', { exact: false })).toBeVisible()
  await expect(page.getByText('API_TOKEN', { exact: true })).toBeVisible()
  await expect(page.getByText(`••••${SECRET_LAST4}`).filter({ visible: true })).toBeVisible()
  await page.reload()
  await expect(page.getByText('API_TOKEN', { exact: true })).toBeVisible()
  // The value is not on the page, nor in the DOM (inputs included).
  expect(await page.content()).not.toContain(SECRET)
  await shot('09-variables')
})

test('add a custom domain', async () => {
  await page.getByRole('link', { name: 'Domains' }).click()
  await page.getByLabel('Domain', { exact: true }).fill(DOMAIN)
  await page.getByRole('button', { name: 'Add domain' }).click()
  await expect(page.getByText(DOMAIN, { exact: true }).first()).toBeVisible()
  await shot('10-domains')
  // The project page's service card links the custom domain (services list `url`).
  await page.getByRole('link', { name: 'Website' }).first().click()
  await expect(page).toHaveURL(/\/projects\/prj_/)
  await expect(page.getByRole('link', { name: DOMAIN })).toBeVisible()
  await shot('11-project-service-card')
})

test('members: add the seeded user and change the role', async () => {
  await page.goto(`/o/${orgId}/members`)
  await expect(page.getByRole('heading', { name: 'Members' })).toBeVisible()
  // Keep coverage of the existing direct-add API; invitation acceptance is covered in accounts.spec.ts.
  const csrf = (await page.context().cookies()).find((c) => c.name === 'berth_csrf')!.value
  const added = await page.request.post(`/api/v1/orgs/${orgId}/members`, {headers: {'X-Berth-CSRF': csrf}, data: {email: SEED.email, role: 'member'}})
  expect(added.status()).toBe(201)
  await page.reload()
  const row = page.getByRole('row').filter({ hasText: SEED.email })
  await expect(row).toBeVisible()
  await expect(row.getByRole('combobox')).toHaveValue('member')
  await row.getByRole('combobox').selectOption('viewer')
  await page.reload()
  await expect(page.getByRole('row').filter({ hasText: SEED.email }).getByRole('combobox')).toHaveValue('viewer')
  // A new email now gets a usable invitation instead of an account-not-found error.
  await page.getByRole('button', { name: 'Invite member' }).click()
  await page.getByRole('dialog').getByLabel('Email').fill('nobody@example.com')
  await page.getByRole('dialog').getByRole('button', { name: 'Invite member' }).click()
  await expect(page.getByRole('dialog').getByLabel('Link created')).toHaveValue(/invite#.*token=/)
  await shot('12-members-invitation')
  await page.getByRole('dialog').getByRole('button', { name: 'Done' }).click()
  await shot('13-members')
})

test('the audit log shows what happened', async () => {
  await page.goto(`/o/${orgId}/audit`)
  await expect(page.getByRole('heading', { name: 'Audit log' })).toBeVisible()
  for (const action of ['Created a project', 'Created a service', 'Changed variables', 'Added a domain', 'Added a member', 'Changed a role']) {
    await expect(page.getByText(action, { exact: true }).first()).toBeVisible()
  }
  await shot('14-audit')
})

test('deploy without an orchestrator explains itself', async () => {
  await page.goto(serviceUrl)
  const deploy = page.waitForResponse((r) => r.url().endsWith('/deployments') && r.request().method() === 'POST')
  await page.getByRole('button', { name: 'Deploy', exact: true }).click()
  const res = await deploy
  expect(res.status()).toBe(503)
  expect((await res.json()).error.code).toBe('unavailable')
  const alert = page.getByRole('alert').filter({ hasText: 'Deploys are not available yet' })
  await expect(alert).toBeVisible()
  await expect(alert).toContainText('The service, its variables and domains are saved.')
  await expect(page.getByText('Never deployed')).toBeVisible()
  await shot('15-deploy-unavailable')
  await alert.getByRole('button', { name: 'Close' }).click()
  await expect(alert).toBeHidden()
})

test('the same screens in Chinese', async () => {
  await page.goto(serviceUrl)
  await page.getByRole('button', { name: 'Switch language' }).first().click()
  await page.getByRole('menuitemradio', { name: '中文' }).click()
  await page.getByRole('button', { name: '部署', exact: true }).click()
  await expect(page.getByText('现在还不能部署')).toBeVisible()
  await expect(page.getByText('没设置健康检查路径', { exact: false })).toBeVisible()
  await shot('16-deploy-unavailable-zh')
  await page.getByRole('button', { name: '切换语言' }).first().click()
  await page.getByRole('menuitemradio', { name: 'English' }).click()
})

test('no GitHub App yet: the admin is offered to create one, nothing else breaks', async () => {
  await page.goto(`/o/${orgId}/settings/git`)
  const card = page.getByTestId('github-app-card')
  await expect(card.getByTestId('github-create-app')).toBeVisible()
  await expect(card.getByTestId('github-create-submit')).toBeVisible()
  await expect(page.getByTestId('github-connect')).toHaveCount(0)
  await shot('17-settings-github-not-configured')
  await page.goto(`/o/${orgId}/settings`)
  // Quota usage remains in general team settings.
  await expect(page.getByTestId('quota-usage').getByText('1 of 50')).toBeVisible()
  await page.goto(`/o/${orgId}/projects/${projectId}/new`)
  await expect(page.getByLabel('Repository URL')).toBeVisible()
  await expect(page.getByRole('radiogroup', { name: 'Repositories' })).toHaveCount(0)
  await expect(page.getByText('Connect GitHub to pick repositories', { exact: false })).toHaveCount(0)
})

test('nodes: single-node mode and no enrollment', async () => {
  await page.goto(`/o/${orgId}/nodes`)
  await expect(page.getByRole('heading', { name: 'Single-node mode' })).toBeVisible()
  await page.getByRole('button', { name: 'Add node' }).first().click()
  const dialog = page.getByRole('dialog')
  await dialog.getByRole('button', { name: 'Generate command' }).click()
  await expect(dialog.getByText('Node enrollment is off on this panel')).toBeVisible()
  await shot('18-nodes-single-node')
  await dialog.getByRole('button', { name: 'Cancel' }).click()
})

test('templates: preview, then create', async () => {
  await page.goto(`/o/${orgId}/projects/${projectId}/new`)
  await page.getByRole('link', { name: 'Start from a template' }).click()
  await expect(page.getByRole('heading', { name: 'Templates' })).toBeVisible()
  await expect(page.getByRole('button', { name: /Uptime Kuma/ })).toBeVisible()
  await shot('19-templates')
  await page.getByRole('button', { name: /Vaultwarden/ }).click()
  const dialog = page.getByRole('dialog')
  for (const input of await dialog.locator('input').all()) {
    if ((await input.getAttribute('type')) === 'password') continue
    if (!(await input.inputValue())) await input.fill('https://vault.example.org')
  }
  const dry = page.waitForResponse((r) => r.url().includes('/templates/vaultwarden?dry_run=1'))
  await dialog.getByRole('button', { name: 'Review what it creates' }).click()
  const d = await dry
  expect(d.status(), await d.text()).toBe(200)
  await expect(dialog.getByText(/^Will create \d+ service/)).toBeVisible()
  await shot('20-template-plan')
  await dialog.getByRole('button', { name: 'Create', exact: true }).click()
  await expect(page).toHaveURL(new RegExp(`/projects/${projectId}$`))
  await expect(page.getByRole('link', { name: /vaultwarden/ }).first()).toBeVisible()
})

test('compose import: plan with warnings, bind mounts rejected', async () => {
  await page.goto(`/o/${orgId}/projects/${projectId}/compose`)
  await page.getByLabel('docker-compose.yml').fill(
    [
      'services:',
      '  cache_store:',
      '    image: redis:7.4-alpine',
      '    ports: ["6380:6379"]',
      '    privileged: true',
      '    restart: always',
      '    volumes:',
      '      - cache-data:/data',
      'volumes:',
      '  cache-data: {}',
    ].join('\n'),
  )
  const dry = page.waitForResponse((r) => r.url().includes('/compose?dry_run=1'))
  await page.getByRole('button', { name: 'Check' }).click()
  const d = await dry
  expect(d.status(), await d.text()).toBe(200)
  await expect(page.getByText('Will create 1 service')).toBeVisible()
  await expect(page.getByTestId('import-warnings').getByText('Ports', { exact: true })).toBeVisible()
  await expect(page.getByTestId('import-warnings').getByText('Security-related settings')).toBeVisible()
  await shot('21-compose-plan')
  await page.getByRole('button', { name: 'Import 1 service' }).click()
  await expect(page).toHaveURL(new RegExp(`/projects/${projectId}$`))
  await expect(page.getByRole('link', { name: 'cache_store', exact: true })).toBeVisible()

  await page.goto(`/o/${orgId}/projects/${projectId}/compose`)
  await page.getByLabel('docker-compose.yml').fill('services:\n  web:\n    image: nginx:1.27\n    volumes:\n      - ./html:/usr/share/nginx/html\n')
  await page.getByRole('button', { name: 'Check' }).click()
  await expect(page.getByText('Fix these first')).toBeVisible()
  await shot('22-compose-rejected')
})

test('add a database linked to a service, see connection and backups', async () => {
  await page.goto(`/o/${orgId}/projects/${projectId}/database`)
  await page.getByLabel('Service name').fill('main-db')
  await page.locator('label').filter({ hasText: /^whoami/ }).getByRole('checkbox').check()
  await shot('23-database-new')
  await page.getByRole('button', { name: 'Create database' }).click()
  await expect(page).toHaveURL(/\/connection$/)
  dbUrl = page.url()
  await expect(page.getByText('main-db:5432')).toBeVisible()
  await expect(page.getByRole('link', { name: 'whoami' })).toBeVisible()
  await expect(page.getByRole('link', { name: 'Domains' })).toHaveCount(0)
  await shot('24-database-connection')
  await page.getByRole('link', { name: 'Backups', exact: true }).click()
  await expect(page.getByText('No backup storage yet')).toBeVisible()
  const sched = page.waitForResponse((r) => r.url().endsWith('/backup-schedule'))
  await page.getByLabel('Back up on a schedule').uncheck()
  await page.getByRole('button', { name: 'Save schedule' }).click()
  const res = await sched
  expect(res.status()).toBe(200)
  expect(((await res.json()) as { hour: number }).hour).toBe(-1)
})

test('database external access: internal info, custom port and allowlist', async () => {
  await page.goto(dbUrl)
  const internal = page.getByTestId('db-internal')
  await expect(internal.getByText('postgres://app:••••••••@main-db:5432/app?sslmode=disable', { exact: true })).toBeVisible()
  await expect(internal.getByText('Viewing or copying the password is recorded in the audit log.')).toBeVisible()
  // Reveal: an audited POST, never cached, the real generated password in the real URL.
  const reveal = page.waitForResponse((r) => r.url().includes('/connection/reveal') && r.request().method() === 'POST')
  await internal.getByRole('button', { name: 'Show Internal connection URL' }).click()
  const rv = await reveal
  expect(rv.status()).toBe(200)
  expect(rv.headers()['cache-control']).toBe('no-store')
  const revealed = (await rv.json()) as { password: string; internal_url: string }
  expect(revealed.password).toMatch(/^[A-Za-z0-9]{32}$/)
  await expect(internal.getByText(`postgres://app:${revealed.password}@main-db:5432/app?sslmode=disable`, { exact: true })).toBeVisible()
  await internal.getByRole('button', { name: 'Show Password' }).click()
  await expect(internal.getByText(revealed.password, { exact: true })).toBeVisible()
  await internal.getByRole('button', { name: 'Hide Password' }).click()
  await expect(internal.getByText(revealed.password, { exact: true })).toHaveCount(0)
  const ext = page.getByTestId('db-external')
  await expect(ext.getByRole('switch', { name: 'Allow external access' })).not.toBeChecked()
  await ext.getByRole('switch', { name: 'Allow external access' }).click()
  await expect(ext.getByText('Credentials travel over the internet in plain text', { exact: false })).toBeVisible()
  await expect(ext.getByText('Open to any address')).toBeVisible()
  await ext.getByRole('radio', { name: 'Custom' }).click()
  await ext.getByPlaceholder('e.g. 25432').fill('7001')
  await expect(ext.getByText('The platform uses this port; pick another')).toBeVisible()
  await ext.getByPlaceholder('e.g. 25432').fill('25432')
  await ext.getByRole('button', { name: 'Add IP range' }).click()
  await ext.getByLabel('Allowed IP ranges 1').fill('203.0.113.0/24')
  await expect(ext.getByText('Open to any address')).toHaveCount(0)
  await ext.getByRole('button', { name: 'Save', exact: true }).click()
  const put = page.waitForResponse((r) => r.url().endsWith('/external-access') && r.request().method() === 'PUT')
  await page.getByRole('button', { name: 'Save and recreate' }).click()
  const res = await put
  expect(res.status(), await res.text()).toBe(200)
  // The database is not placed on a node yet and the panel's --public-ip is the loopback
  // default: no public host is known, so the page says how to set one instead of a broken URL.
  await expect(ext.getByText("The server's public IP is not known yet")).toBeVisible()
  await expect(ext.getByText('The database has not been deployed yet; it opens to the outside on its first deploy.')).toBeVisible()
  await page.reload()
  await expect(ext.getByPlaceholder('e.g. 25432')).toHaveValue('25432')
  await expect(ext.getByLabel('Allowed IP ranges 1')).toHaveValue('203.0.113.0/24')
  await expect(ext.getByTestId('db-external-url')).toHaveCount(0)
  await shot('24b-database-external')

  // The API refuses reserved ports and bad ranges with the field to highlight.
  const svcId = dbUrl.match(/services\/([^/]+)\/connection/)![1]!
  const bad = await page.evaluate(
    async ([org, svc]) => {
      const csrf = document.cookie.match(/berth_csrf=([^;]+)/)?.[1] ?? ''
      const put = (body: unknown) =>
        fetch(`/api/v1/orgs/${org}/services/${svc}/external-access`, {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json', 'X-Berth-CSRF': csrf },
          body: JSON.stringify(body),
        }).then(async (r) => ({ status: r.status, body: await r.json() }))
      return [await put({ enabled: true, port: 7001, allow_cidrs: [] }), await put({ enabled: true, port: 0, allow_cidrs: ['10.0.0.0/8', 'nope'] })]
    },
    [orgId, svcId] as const,
  )
  expect(bad[0]!.status).toBe(422)
  expect(bad[0]!.body.error.field).toBe('port')
  expect(bad[1]!.status).toBe(422)
  expect(bad[1]!.body.error.field).toBe('allow_cidrs[1]')
})

test('backup storage: secret is write-only', async () => {
  await page.goto(`/o/${orgId}/settings/backups`)
  await page.getByLabel('S3 endpoint').fill('https://s3.example.com')
  await page.getByLabel('Bucket').fill('acme-backups')
  await page.getByLabel('Access key').fill('AKIAREALE2E')
  await page.getByLabel('Secret key').fill(S3_SECRET)
  const put = page.waitForResponse((r) => r.url().endsWith('/backup-target') && r.request().method() === 'PUT')
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  const p = await put
  expect(p.status(), await p.text()).toBe(200)
  await expect(page.getByText(`Saved (••••${S3_SECRET.slice(-4)}); leave empty to keep it.`)).toBeVisible()
  await page.reload()
  await expect(page.getByLabel('Bucket')).toHaveValue('acme-backups')
  await expect(page.getByLabel('Secret key')).toHaveValue('')
  expect(await page.content()).not.toContain(S3_SECRET)
  await shot('25-backup-storage')
})

test('notifications: add a webhook channel', async () => {
  await page.goto(`/o/${orgId}/settings/notifications`)
  await expect(page.getByText('No notification channels yet')).toBeVisible()
  await page.getByRole('button', { name: 'Add channel' }).first().click()
  const dialog = page.getByRole('dialog')
  await dialog.getByLabel('Webhook URL').fill(HOOK_URL)
  await dialog.getByRole('button', { name: 'Generate' }).click()
  const signing = await dialog.getByLabel('Signing secret').inputValue()
  expect(signing.length).toBeGreaterThanOrEqual(16)
  const put = page.waitForResponse((r) => r.url().endsWith('/notifications') && r.request().method() === 'PUT')
  await dialog.getByRole('button', { name: 'Save' }).click()
  const res = await put
  expect(res.status(), await res.text()).toBe(200)
  await expect(dialog).toBeHidden()
  await expect(page.getByText('All events')).toBeVisible()
  await page.reload()
  await expect(page.getByText(`••••${HOOK_URL.slice(-4)}`)).toBeVisible()
  expect(await page.content()).not.toContain(HOOK_URL)
  expect(await page.content()).not.toContain(signing)
  await shot('26-notifications')
})

test('previews, multi-node and logs with dev fixtures', async () => {
  const svcId = serviceUrl.split('/').pop()!
  const res = await page.request.post('/__dev/fixtures', { data: { org_id: orgId, project_id: projectId, service_id: svcId } })
  expect(res.status(), await res.text()).toBe(204)

  await page.goto(`/o/${orgId}/projects/${projectId}`)
  await expect(page.getByRole('tab', { name: /PR #14/ })).toBeVisible()
  await expect(page.getByRole('tab', { name: /PR #3\b/ })).toHaveCount(0)
  await expect(page.getByRole('heading', { name: /Previews/ })).toBeVisible()
  await shot('27-project-previews')
  await page.getByRole('tab', { name: /PR #14/ }).click()
  await expect(page.getByText('PR from a fork: it deploys only after approval.', { exact: false })).toBeVisible()
  await shot('28-preview-pending')
  await page.getByRole('button', { name: 'Approve' }).click()
  const approve = page.waitForResponse((r) => r.url().endsWith('/approve'))
  await page.getByRole('dialog').getByRole('button', { name: 'Approve and deploy' }).click()
  const a = await approve
  expect(a.status(), await a.text()).toBe(200)
  expect(a.request().postDataJSON()).toEqual({ head_sha: '9a8b7c6d5e4f30211234567890abcdef12345678' })
  await expect(page.getByRole('button', { name: 'Approve' })).toHaveCount(0)
})

test('a sleeping preview, and the wake button without a preview manager', async () => {
  await page.goto(`/o/${orgId}/projects/${projectId}`)
  await page.getByRole('tab', { name: /PR #9/ }).click()
  await expect(page.getByText('Asleep. It wakes up when someone visits.')).toBeVisible()
  const wake = page.waitForResponse((r) => r.url().endsWith('/wake'))
  await page.getByRole('button', { name: 'Wake up' }).click()
  expect((await wake).status()).toBe(503) // no preview manager on the devserver
  await expect(page.getByText('This part of the panel is not running right now', { exact: false })).toBeVisible()
})

test('deployment protection: project settings and share links against the real API', async () => {
  const p = await page.request.get(`/api/v1/orgs/${orgId}/projects/${projectId}`)
  const proj = await p.json()
  expect(proj.protection).toEqual({ previews: true, production: false, forward_user: false })
  expect(proj.toolbar).toEqual({ previews: true, production: false })

  // Old ?settings=1 links land on the settings page.
  await page.goto(`/o/${orgId}/projects/${projectId}?settings=1`)
  await expect(page).toHaveURL(new RegExp(`/projects/${projectId}/settings$`))
  await page.getByRole('navigation', { name: 'Settings sections' }).getByRole('link', { name: 'Previews & protection' }).click()
  const dialog = page.getByRole('main')
  const prodSwitch = dialog.getByRole('switch', { name: /Protect production/ })
  await expect(prodSwitch).toBeVisible()
  const patch = page.waitForResponse((r) => r.url().endsWith(`/projects/${projectId}`) && r.request().method() === 'PATCH')
  await prodSwitch.click()
  const pr = await patch
  expect(pr.status(), await pr.text()).toBe(200)
  expect(pr.request().postDataJSON()).toEqual({ protection: { production: true } })
  const after = await (await page.request.get(`/api/v1/orgs/${orgId}/projects/${projectId}`)).json()
  expect(after.protection.production).toBe(true)

  // The toolbar's "copy share link" deep link opens the dialog for that environment.
  const envs = await (await page.request.get(`/api/v1/orgs/${orgId}/projects/${projectId}/environments`)).json()
  const pr12 = envs.items.find((e: { name: string }) => e.name === 'pr-12')
  await page.goto(`/o/${orgId}/projects/${projectId}?env=${pr12.id}&share=1`)
  const share = page.getByRole('dialog')
  await expect(share.getByText('Share links for', { exact: false })).toBeVisible()
  await expect(page).not.toHaveURL(/share=1/)
  const create = page.waitForResponse((r) => r.url().endsWith(`/environments/${pr12.id}/share-links`) && r.request().method() === 'POST')
  await share.getByRole('button', { name: 'Create link' }).click()
  const cr = await create
  expect(cr.status(), await cr.text()).toBe(201)
  const created = await cr.json()
  expect(created.url).toMatch(/^https:\/\/[a-z0-9-]+-pr-12\.[a-z0-9-]+\.preview\.berth\.example\.com\/\?_berth_share=v1\./)
  await expect(share.getByText('Link created. It is shown only once.')).toBeVisible()
  await shot('29b-share-link-created')
  // The list never carries the token.
  const listed = await page.request.get(`/api/v1/orgs/${orgId}/environments/${pr12.id}/share-links`)
  const listText = await listed.text()
  expect(listText).toContain(created.share_link.id)
  expect(listText).not.toContain('_berth_share')
  expect(listText).not.toContain(created.url.split('=')[1])

  const del = await page.request.delete(`/api/v1/orgs/${orgId}/share-links/${created.share_link.id}`, {
    headers: { 'X-Berth-CSRF': (await page.context().cookies()).find((c) => c.name === 'berth_csrf')!.value },
  })
  expect(del.status()).toBe(204)
  const revoked = await (await page.request.get(`/api/v1/orgs/${orgId}/environments/${pr12.id}/share-links`)).json()
  expect(revoked.items.find((l: { id: string }) => l.id === created.share_link.id).revoked_at).toBeTruthy()

  // Production protection back off; the unprotected production environment refuses links.
  await page.goto(`/o/${orgId}/projects/${projectId}/settings/previews`)
  const off = page.waitForResponse((r) => r.url().endsWith(`/projects/${projectId}`) && r.request().method() === 'PATCH')
  await page.getByRole('main').getByRole('switch', { name: /Protect production/ }).click()
  expect((await off).status()).toBe(200)
})

test('preview sign-in: the gate sends a signed-out browser through the login page and back', async ({ browser }) => {
  const envs = await (await page.request.get(`/api/v1/orgs/${orgId}/projects/${projectId}/environments`)).json()
  const host = new URL(envs.items.find((e: { name: string }) => e.name === 'pr-12').url).hostname
  const ctx = await browser.newContext({ locale: 'en-US' })
  await ctx.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  const p2 = await ctx.newPage()
  // The tenant hostname does not resolve here: record the callback request the panel redirects
  // the browser to (it would reach the edge in a real install).
  const callbackReq = p2.waitForRequest((r) => r.url().startsWith(`https://${host}/_berth/callback`))
  const state = 'e2eState0123456789ab'
  await p2.goto(`/gate/authorize?host=${host}&rd=%2Fdash%3Ftab%3D1&state=${state}`)
  await expect(p2).toHaveURL(/\/login\?next=/)
  await p2.getByLabel('Email').fill(OWNER.email)
  await p2.getByLabel('Password').fill(OWNER.password)
  await p2.getByRole('button', { name: 'Sign in' }).click()
  const cb = new URL((await callbackReq).url())
  expect(cb.pathname).toBe('/_berth/callback')
  expect(cb.searchParams.get('rd')).toBe('/dash?tab=1')
  expect(cb.searchParams.get('t')).toMatch(/^v1\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$/)
  const claims = JSON.parse(Buffer.from(cb.searchParams.get('t')!.split('.')[1]!, 'base64url').toString())
  expect(claims).toMatchObject({ typ: 'gate', host, org: orgId, email: OWNER.email, nonce: state })
  // A hostname Berth does not serve is refused.
  const res = await p2.request.get(`/gate/authorize?host=unknown.example.com&rd=/&state=${state}`, { maxRedirects: 0 })
  expect(res.status()).toBe(404)
  await ctx.close()
})

test('nodes: several machines, a relayed one explained', async () => {
  await page.goto(`/o/${orgId}/nodes`)
  await expect(page.getByRole('table').getByText('home-nas')).toBeVisible()
  const warnings = page.getByTestId('node-warnings')
  await expect(warnings.getByText('Container network isolation is off')).toBeVisible()
  await expect(warnings.getByText('Reason: iptables: permission denied', { exact: false })).toBeVisible()
  await expect(warnings.getByText('Relayed: slower', { exact: true })).toBeVisible()
  await page.getByText('Relayed', { exact: true }).first().hover()
  await expect(page.getByRole('tooltip').getByText('Relayed: slower. Allow UDP 41641 for a direct connection.')).toBeVisible()
  await shot('29-nodes-multi')
})

test('logs: a deep link selects the tab; 503 shows a calm state without a retry loop', async () => {
  // Deep link to a tab; log streaming is not configured (503): one stream, one probe, no loop.
  const logHits: string[] = []
  page.on('request', (r) => {
    if (/\/services\/[^/]+\/logs\?/.test(r.url())) logHits.push(r.url())
  })
  await page.goto(`${serviceUrl}?tab=logs`)
  await expect(page).toHaveURL(/\/logs$/)
  await expect(page.getByText('Logs are unavailable right now')).toBeVisible()
  await page.waitForTimeout(5000)
  expect(logHits.length).toBeLessThanOrEqual(2)
  await shot('30-logs-unavailable')
  await page.getByRole('button', { name: 'Try again' }).click()
  await expect(page.getByText('Logs are unavailable right now')).toBeVisible()
})

test('deployments tab: a deep link lands on the list, the real API pages and filters it', async () => {
  const listCalls: string[] = []
  page.on('request', (r) => {
    if (/\/services\/[^/]+\/deployments\?/.test(r.url())) listCalls.push(r.url())
  })
  await page.goto(`${serviceUrl}?tab=deployments`)
  await expect(page).toHaveURL(/\/deployments$/)
  await expect(page.getByText('Deployment logs are kept for the 10 newest deployments')).toBeVisible()
  await page.getByLabel('Filter by status').selectOption('failed')
  await expect(page.getByText('No deployments match')).toBeVisible()
  // The filter lives in the URL, so a reload keeps it.
  await expect(page).toHaveURL(/\/deployments\?status=failed$/)
  await page.reload()
  await expect(page.getByLabel('Filter by status')).toHaveValue('failed')
  expect(listCalls.some((u) => u.includes('status=failed') && u.includes('limit=20'))).toBe(true)
  await page.getByRole('button', { name: 'Clear filters' }).click()
  await expect(page).toHaveURL(/\/deployments$/)
  await page.getByRole('link', { name: 'Overview', exact: true }).click()
  await expect(page).toHaveURL(new RegExp(`${serviceUrl}$`))
})

test('terminal: the fixture instance has no connected node, and the UI says so', async () => {
  // The devserver has no agents: the live fixture instance is on no connected node.
  await page.goto(`${serviceUrl}?tab=terminal`)
  await expect(page).toHaveURL(/\/terminal$/)
  await expect(page.getByTestId('terminal-warning')).toHaveText(
    'Commands run in the live container; the terminal can see environment variable values',
  )
  const ws = page.waitForEvent('websocket')
  await page.getByRole('button', { name: 'Connect' }).click()
  const socket = await ws
  expect(new URL(socket.url()).pathname).toMatch(/^\/api\/v1\/orgs\/[^/]+\/instances\/ins_[a-z0-9]+\/terminal$/)
  await expect(page.getByTestId('terminal-error')).toHaveText(
    /The node running this instance is offline|The panel has no nodes connected right now/,
  )
  // Nothing was mounted for a session that never started.
  await expect(page.locator('.wterm')).toHaveCount(0)
  await shot('31-terminal-node-offline')
})

test('terminal: a session through the real panel, built SPA and CSP (devserver echo shell)', async () => {
  // The devserver answers terminals on its second fixture node with a small echo shell, so this
  // runs the real WebSocket handler, the built wterm (WebAssembly) and the production CSP.
  await page.goto(`${serviceUrl}?tab=terminal`)
  const picker = page.getByRole('combobox', { name: 'Instance' })
  const option = picker.locator('option', { hasText: 'tokyo-2' })
  await picker.selectOption(await option.getAttribute('value'))
  const ws = page.waitForEvent('websocket')
  await page.getByRole('button', { name: 'Connect' }).click()
  const socket = await ws
  expect(new URL(socket.url()).searchParams.get('csrf')).toBeTruthy()
  const box = page.locator('.wterm')
  await expect(box).toContainText('devserver echo shell')
  await expect(page.getByTestId('terminal-status')).toContainText('Connected')
  await box.click()
  await page.keyboard.type('echo hello-from-the-real-panel')
  await page.keyboard.press('Enter')
  await expect(box).toContainText('hello-from-the-real-panel')
  // the measured size reached the server as a resize frame
  await page.keyboard.type('stty size')
  await page.keyboard.press('Enter')
  const size = (await page.getByTestId('terminal-status').locator('..').textContent()) ?? ''
  const m = size.match(/(\d+)×(\d+)/)
  expect(m).not.toBeNull()
  await expect(box).toContainText(`${m![2]} ${m![1]}`)
  await shot('32-terminal-real-echo')
  await page.keyboard.type('exit')
  await page.keyboard.press('Enter')
  await expect(page.getByTestId('terminal-ended')).toHaveText('The process exited (exit code 0)')
})

test('team settings: the owner lets members use the terminal', async () => {
  await page.goto(`/o/${orgId}/settings`)
  const sw = page.getByRole('switch', { name: 'Members can use the terminal too' })
  await expect(sw).not.toBeChecked()
  const patch = page.waitForResponse((r) => r.request().method() === 'PATCH' && new URL(r.url()).pathname === `/api/v1/orgs/${orgId}`)
  await sw.click()
  const res = await patch
  expect(res.status(), await res.text()).toBe(200)
  expect((await res.json()).terminal_for_members).toBe(true)
  await page.reload()
  await expect(page.getByRole('switch', { name: 'Members can use the terminal too' })).toBeChecked()
  await page.getByRole('switch', { name: 'Members can use the terminal too' }).click()
  await expect(page.getByRole('switch', { name: 'Members can use the terminal too' })).not.toBeChecked()
})

test('config: edit, review the diff, save, then roll back against the real API', async () => {
  await page.goto(`/o/${orgId}/projects/${projectId}`)
  await page.getByRole('navigation').getByRole('link', { name: 'Config', exact: true }).click()
  await expect(page).toHaveURL(new RegExp(`/projects/${projectId}/config`))
  // Nothing saved yet: version 0, the usage intro and an empty history.
  await expect(page.getByTestId('config-empty')).toBeVisible()
  await expect(page.getByText('No versions saved yet.')).toBeVisible()
  const editor = page.getByTestId('config-editor')
  await expect(editor).toHaveValue('{}')

  const save = (path: RegExp) => page.waitForResponse((r) => path.test(new URL(r.url()).pathname) && r.request().method() !== 'GET')
  // Version 1.
  await editor.fill('{"site": {"name": "Website"}, "features": {"beta": false}}')
  await page.getByRole('button', { name: 'Review changes' }).click()
  let dialog = page.getByRole('dialog')
  await expect(dialog.getByText('features', { exact: true })).toBeVisible()
  let put = save(/\/environments\/env_[a-z0-9]+\/config$/)
  await dialog.getByRole('button', { name: 'Save as version 1' }).click()
  expect((await put).status()).toBe(200)
  await expect(page.getByTestId('config-history').getByRole('listitem')).toHaveCount(1)

  // Version 2 with a secret-looking value: saved, with a warning naming the key only.
  const doc = JSON.parse(await editor.inputValue())
  doc.features.beta = true
  doc.payment_token = 'sk_live_CONFIG_E2E_0123456789abcdef'
  await editor.fill(JSON.stringify(doc, null, 2))
  await page.getByRole('button', { name: 'Review changes' }).click()
  dialog = page.getByRole('dialog')
  await expect(dialog.getByTestId('config-diff')).toContainText('"beta": true')
  // Under the production CSP: the editor's WebAssembly highlighter ran, and the diff view's
  // theme <style> (nonce'd, in its shadow root) applied. The CSP test at the end asserts that
  // nothing on the way was blocked.
  await expect(page.locator('[data-code-language="json"] span[style*="--hl-key"]').first()).toBeAttached()
  await expect(dialog.getByTestId('config-diff').locator('span[style*="--hl-key"]').first()).toBeVisible()
  expect(
    await dialog
      .getByTestId('config-diff')
      .locator('diffs-container')
      .evaluate((el) => {
        const style = el.shadowRoot?.querySelector<HTMLStyleElement>('style[data-theme-css]')
        return !!style && !!style.sheet && style.sheet.cssRules.length > 0
      }),
  ).toBe(true)
  await expect(dialog.getByText('payment_token', { exact: true })).toBeVisible()
  await shot('40-config-diff')
  put = save(/\/environments\/env_[a-z0-9]+\/config$/)
  await dialog.getByRole('button', { name: 'Save as version 2' }).click()
  const body = await (await put).json()
  expect(body.version).toBe(2)
  await expect(page.getByText('These values look like secrets')).toBeVisible()
  await expect(page.getByText('payment_token', { exact: true })).toBeVisible()
  await expect(page.getByTestId('config-history').getByRole('listitem')).toHaveCount(2)
  await shot('41-config-saved')

  // Roll back to version 1: a new version 3 with version 1's document.
  await page.getByTestId('config-history').getByRole('listitem').filter({ hasText: 'Version 1' }).getByRole('button', { name: 'Roll back' }).click()
  const rb = save(/\/config\/rollback$/)
  await page.getByRole('dialog').getByRole('button', { name: 'Roll back' }).click()
  const rolled = await (await rb).json()
  expect(rolled.version).toBe(3)
  expect(rolled.document).toEqual({ features: { beta: false }, site: { name: 'Website' } })
  await expect(page.getByText('Rolled back to version 1')).toBeVisible()
  await expect(editor).not.toHaveValue(/payment_token/)

  // Project settings list config tokens without ever showing one (none exist without a deployment).
  await page.goto(`/o/${orgId}/projects/${projectId}/settings/config`)
  await expect(page.getByTestId('config-tokens')).toBeVisible()
})

test('capabilities: switches and the KV page against the real API (skipped until the panel has them)', async () => {
  const caps = await page.request.get(`/api/v1/orgs/${orgId}/projects/${projectId}/capabilities`)
  test.skip(caps.status() === 404 || caps.status() === 405, 'this panel has no capabilities endpoint yet')
  expect(caps.status(), await caps.text()).toBe(200)
  const body = await caps.json()
  for (const n of ['cron', 'kv', 'queues', 'alarms']) expect(typeof body[n].enabled).toBe('boolean')
  expect(typeof body.valkey.status).toBe('string')

  await page.goto(`/o/${orgId}/projects/${projectId}/settings/capabilities`)
  const tabs = page.getByRole('navigation', { name: 'Services' })
  const cron = page.getByRole('switch', { name: 'Cron jobs' })
  await expect(cron).toBeVisible()
  // Cron needs no Valkey: flip it on and off, and its tab follows.
  if (!body.cron.enabled) {
    const on = page.waitForResponse((r) => r.url().endsWith('/capabilities/cron') && r.request().method() === 'PUT')
    await cron.click()
    expect((await on).status()).toBe(200)
    await expect(tabs.getByRole('link', { name: 'Cron', exact: true })).toBeVisible()
    await tabs.getByRole('link', { name: 'Cron', exact: true }).click()
    await expect(page.getByTestId('cron-files')).toBeVisible()
    await page.goto(`/o/${orgId}/projects/${projectId}/settings/capabilities`)
    const off = page.waitForResponse((r) => r.url().endsWith('/capabilities/cron') && r.request().method() === 'PUT')
    await page.getByRole('switch', { name: 'Cron jobs' }).click()
    expect((await off).status()).toBe(200)
    await expect(tabs.getByRole('link', { name: 'Cron', exact: true })).toHaveCount(0)
  }
  // KV while off: the page explains it; the API says capability_disabled.
  if (!body.kv.enabled) {
    await page.goto(`/o/${orgId}/projects/${projectId}/kv`)
    await expect(page.getByTestId('capability-empty')).toBeVisible()
    await expect(page.getByRole('button', { name: 'Turn on KV' })).toBeVisible()
  }
})

test('queues and alarms: definitions against the real API while the Valkey is not ready (skipped until the panel has them)', async () => {
  const csrf = (await page.context().cookies()).find((c) => c.name === 'berth_csrf')!.value
  const headers = { 'X-Berth-CSRF': csrf }
  const envs = await (await page.request.get(`/api/v1/orgs/${orgId}/projects/${projectId}/environments`)).json()
  const prod = envs.items.find((e: { kind: string }) => e.kind === 'production')
  const base = `/api/v1/orgs/${orgId}/projects/${projectId}/environments/${prod.id}`
  const probe = await page.request.get(`${base}/queues`)
  // Before the panel has queue routes this is a plain 404/405; with queues off it is capability_disabled.
  const probeBody = await probe.json().catch(() => ({}))
  test.skip((probe.status() === 404 && probeBody?.error?.code !== 'capability_disabled') || probe.status() === 405, 'this panel has no queue routes yet')

  const caps = await (await page.request.get(`/api/v1/orgs/${orgId}/projects/${projectId}/capabilities`)).json()
  for (const n of ['queues', 'alarms'] as const)
    if (!caps[n].enabled) {
      const r = await page.request.put(`/api/v1/orgs/${orgId}/projects/${projectId}/capabilities/${n}`, { headers, data: { enabled: true } })
      expect(r.status(), await r.text()).toBe(200)
    }
  // The devserver runs no agents: the Valkey never becomes ready, so message routes answer 503.
  const after = await (await page.request.get(`/api/v1/orgs/${orgId}/projects/${projectId}/capabilities`)).json()
  const ready = after.valkey.status === 'ready'

  await page.goto(`/o/${orgId}/projects/${projectId}/queues`)
  const list = page.getByTestId('queue-list')
  await expect(list).toBeVisible()
  if (!ready) await expect(page.getByText(/Creating the Valkey instance|Valkey instance failed/).first()).toBeVisible()

  // Create a pull queue (needs no consumer service).
  await list.getByRole('button', { name: 'New queue' }).click()
  const dialog = page.getByRole('dialog', { name: 'New queue' })
  await dialog.getByLabel('Name').fill('e2e-jobs')
  await dialog.getByRole('radio', { name: 'Pull' }).click()
  await dialog.getByLabel('Max attempts').fill('3')
  const created = page.waitForResponse((r) => r.url().endsWith(`${base}/queues`) && r.request().method() === 'POST')
  await dialog.getByRole('button', { name: 'Create' }).click()
  const c = await created
  expect(c.status(), await c.text()).toBe(201)
  const q = await c.json()
  expect(q).toMatchObject({ name: 'e2e-jobs', mode: 'pull', max_attempts: 3, max_batch_size: 10, concurrency: 10, retention_seconds: 604800 })
  await expect(page).toHaveURL(/queue=e2e-jobs/)
  await expect(page.getByTestId('queue-detail').getByRole('heading', { name: 'e2e-jobs' })).toBeVisible()
  if (!ready) await expect(page.getByTestId('queue-deliveries').getByText(/not ready yet/)).toBeVisible()

  // Edit: only the changed field travels.
  await page.getByTestId('queue-detail').getByRole('button', { name: 'Edit', exact: true }).click()
  const edit = page.getByRole('dialog', { name: 'Edit queue e2e-jobs' })
  await edit.getByLabel('Timeout (seconds)').fill('45')
  const patched = page.waitForResponse((r) => r.url().endsWith('/queues/e2e-jobs') && r.request().method() === 'PATCH')
  await edit.getByRole('button', { name: 'Save' }).click()
  const p = await patched
  expect(p.status(), await p.text()).toBe(200)
  expect(p.request().postDataJSON()).toEqual({ timeout_seconds: 45 })
  await expect(page.getByTestId('queue-settings')).toContainText('45')

  // Alarms: the target is a definition too.
  await page.getByRole('radio', { name: 'Alarms' }).click()
  await expect(page.getByTestId('alarms-view').or(page.getByTestId('queue-unavailable'))).toBeVisible()

  // Delete asks for the name.
  await page.goto(`/o/${orgId}/projects/${projectId}/queues?queue=e2e-jobs`)
  await page.getByRole('button', { name: 'Delete queue' }).click()
  const del = page.getByRole('dialog', { name: 'Delete queue e2e-jobs?' })
  await del.getByRole('textbox').fill('e2e-jobs')
  const deleted = page.waitForResponse((r) => r.url().endsWith('/queues/e2e-jobs') && r.request().method() === 'DELETE')
  await del.getByRole('button', { name: 'Delete queue' }).click()
  expect((await deleted).status()).toBe(204)
  await expect(page.getByTestId('queue-list')).toBeVisible()
  await expect(page.getByTestId('queue-list').getByText('e2e-jobs')).toHaveCount(0)

  // Put the capabilities back as they were.
  const project = await (await page.request.get(`/api/v1/orgs/${orgId}/projects/${projectId}`)).json()
  for (const n of ['alarms', 'queues'] as const)
    if (!caps[n].enabled) {
      const r = await page.request.put(`/api/v1/orgs/${orgId}/projects/${projectId}/capabilities/${n}`, { headers, data: { enabled: false, confirm: project.name } })
      expect(r.status(), await r.text()).toBe(200)
    }
})

test('cron: create, list, edit and delete a job against the real API (no agents: nothing runs)', async () => {
  const base = `/api/v1/orgs/${orgId}/projects/${projectId}`
  const probe = await page.request.get(`${base}/cron/jobs`)
  // The job list answers even while cron is off; a 404 means a panel without the cron API.
  test.skip(probe.status() === 404 || probe.status() === 405, 'this panel has no cron API yet')
  const headers = { 'X-Berth-CSRF': (await page.context().cookies()).find((c) => c.name === 'berth_csrf')!.value }
  const caps = await (await page.request.get(`${base}/capabilities`)).json()
  const wasOn = !!caps.cron?.enabled
  if (!wasOn) expect((await page.request.put(`${base}/capabilities/cron`, { headers, data: { enabled: true } })).status()).toBe(200)
  try {
    const sched = await page.request.get(`${base}/cron/schedule`, { params: { expr: '*/15 * * * *', count: 3 } })
    expect(sched.status(), await sched.text()).toBe(200)
    expect((await sched.json()).next).toHaveLength(3)
    expect((await page.request.get(`${base}/cron/schedule`, { params: { expr: '61 * * * *' } })).status()).toBe(422)

    const svcs = (await (await page.request.get(`${base}/services`)).json()).items as { id: string; name: string; stateful?: boolean; volumes?: unknown[]; port?: number }[]
    const svc = svcs.find((s) => !(s.stateful && s.volumes?.length))
    test.skip(!svc, 'no service without volumes to attach a job to')

    await page.goto(`/o/${orgId}/projects/${projectId}/cron`)
    await expect(page.getByTestId('cron-jobs')).toBeVisible()
    await page.getByRole('button', { name: 'New job' }).click()
    const d = page.getByRole('dialog')
    await d.getByLabel('Service').selectOption(svc!.id)
    await d.getByLabel('Name', { exact: true }).fill('e2e-cleanup')
    await d.getByRole('button', { name: 'Hourly' }).click()
    await expect(d.getByTestId('cron-next-runs').getByRole('listitem')).toHaveCount(5)
    await d.getByRole('textbox', { name: 'Argument 1' }).fill('node')
    await d.getByRole('button', { name: 'Add argument' }).click()
    await d.getByRole('textbox', { name: 'Argument 2' }).fill('scripts/cleanup.js')
    const created = page.waitForResponse((r) => r.url().endsWith('/cron/jobs') && r.request().method() === 'POST')
    await d.getByRole('button', { name: 'Create' }).click()
    const res = await created
    expect(res.status(), await res.text()).toBe(201)
    const job = await res.json()
    expect(job.target).toEqual({ kind: 'command', command: ['node', 'scripts/cleanup.js'] })
    expect(job.source).toBe('ui')
    const row = page.getByTestId('cron-jobs').getByRole('row').filter({ hasText: 'e2e-cleanup' })
    await expect(row).toBeVisible()
    // Without agents the service has no live deployment, so the job does not run (any reason is fine).
    await expect(row).toContainText(/Hourly at :00/)

    const patched = await page.request.patch(`${base}/cron/jobs/${job.id}`, { headers, data: { schedule: '0 3 * * *' } })
    expect(patched.status(), await patched.text()).toBe(200)
    await page.reload()
    await expect(row).toContainText('Daily at 03:00 UTC')
    const runs = await page.request.get(`${base}/cron/jobs/${job.id}/runs`)
    expect(runs.status()).toBe(200)
    expect(Array.isArray((await runs.json()).items)).toBe(true)

    await row.getByRole('button', { name: 'Actions e2e-cleanup' }).click()
    await page.getByRole('menuitem', { name: 'Delete job' }).click()
    const deleted = page.waitForResponse((r) => r.url().endsWith(`/cron/jobs/${job.id}`) && r.request().method() === 'DELETE')
    await page.getByRole('dialog').getByRole('button', { name: 'Delete' }).click()
    expect((await deleted).status()).toBe(204)
    await expect(row).toHaveCount(0)
  } finally {
    if (!wasOn) await page.request.put(`${base}/capabilities/cron`, { headers, data: { enabled: false } })
  }
})

test('deleting a service with a volume says the data goes, asks for its name, and removes it', async () => {
  const csrf = (await page.context().cookies()).find((c) => c.name === 'berth_csrf')!.value
  const created = await page.request.post(`/api/v1/orgs/${orgId}/projects/${projectId}/services`, {
    headers: { 'X-Berth-CSRF': csrf },
    data: { name: 'scratch', source: { type: 'image', image: 'nginx:1.27' }, port: 80, volumes: [{ name: 'uploads', mount_path: '/srv/uploads' }] },
  })
  expect(created.status(), await created.text()).toBe(201)
  const svc = await created.json()
  await page.goto(`/o/${orgId}/services/${svc.id}/settings`)
  const impact = page.getByTestId('delete-impact')
  await expect(impact.getByText(/Deletes the volumes uploads with their data/)).toBeVisible()
  const del = page.getByRole('button', { name: 'Delete service' })
  await expect(del).toBeDisabled()
  await page.getByRole('textbox', { name: 'Type scratch to confirm' }).fill('scratch')
  const done = page.waitForResponse((r) => r.url().endsWith(`/services/${svc.id}`) && r.request().method() === 'DELETE')
  await del.click()
  expect((await done).ok()).toBe(true)
  await expect(page).toHaveURL(new RegExp(`/projects/${projectId}`))
  const after = await page.request.get(`/api/v1/orgs/${orgId}/services/${svc.id}`)
  expect(after.status()).toBe(404)
})

test('platform: bind a panel domain, get its certificate, switch, https only, remove', async () => {
  // The devserver resolves names offline: "missing." → no records, "wrong." → 203.0.113.99,
  // anything else → the fixture ingress node tokyo-1 (198.51.100.20) and --public-ip.
  const PD = 'panel.example.net'
  const putDomain = () => page.waitForResponse((r) => r.url().endsWith('/api/v1/platform/panel-domain') && r.request().method() === 'PUT')
  await page.goto(`/o/${orgId}/settings`)
  const origin = new URL(page.url()).origin
  await page.getByRole('link', { name: 'Platform', exact: true }).click()
  await expect(page.getByRole('heading', { name: 'Panel domain' })).toBeVisible()
  await expect(page.getByTestId('panel-url')).toContainText(origin)
  await expect(page.getByTestId('panel-cert')).toHaveCount(0)

  const input = page.getByLabel('Domain', { exact: true })
  const checkDns = page.getByRole('button', { name: 'Check DNS' })
  const dns = page.getByTestId('dns-result')
  await input.fill('missing.example.net')
  await checkDns.click()
  await expect(dns.getByText('No DNS records')).toBeVisible()
  await input.fill('wrong.example.net')
  await checkDns.click()
  await expect(dns.getByText('Resolves somewhere else')).toBeVisible()
  await expect(dns.getByText('203.0.113.99')).toBeVisible()
  await expect(dns.getByRole('button', { name: 'Save anyway' })).toBeVisible()
  // Saving it anyway without the flag: the API refuses, the page keeps the DNS answer.
  let put = putDomain()
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  expect((await put).status()).toBe(422)
  await expect(dns.getByText('Resolves somewhere else')).toBeVisible()

  await input.fill(PD)
  await checkDns.click()
  await expect(dns.getByText('Resolves correctly')).toBeVisible()
  // Resolved and expected both list the ingress node's address, with its name.
  await expect(dns.getByText('198.51.100.20')).toHaveCount(2)
  await expect(dns.getByText('tokyo-1')).toBeVisible()
  await shot('40-panel-domain-dns-ok')
  put = putDomain()
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  const saved = await put
  expect(saved.status(), await saved.text()).toBe(200)
  expect(saved.request().postDataJSON()).toEqual({ domain: PD })
  const cert = page.getByTestId('panel-cert')
  await expect(cert.getByText('Waiting for issue')).toBeVisible()
  // Saving does not change the panel URL.
  await expect(page.getByTestId('panel-url')).toContainText(origin)
  await expect(page.getByTestId('panel-github-urls').getByText(`https://${PD}/api/v1/github/webhook`)).toBeVisible()
  await shot('41-panel-domain-pending')

  // The CA refuses: the page (polling while pending) shows the error and the retry.
  let dev = await page.request.post('/__dev/panel-domain-cert', { data: { status: 'failed' } })
  expect(dev.status(), await dev.text()).toBe(204)
  await expect(cert.getByText('The certificate could not be issued')).toBeVisible({ timeout: 15_000 })
  await expect(cert.getByText(/urn:ietf:params:acme:error:unauthorized/)).toBeVisible()
  await expect(cert.getByRole('button', { name: /Switch to/ })).toHaveCount(0)
  const sw = await page.request.post('/api/v1/platform/panel-domain/switch', {
    headers: { 'X-Berth-CSRF': (await page.context().cookies()).find((c) => c.name === 'berth_csrf')!.value },
  })
  expect(sw.status()).toBe(409)
  await shot('42-panel-domain-failed')

  dev = await page.request.post('/__dev/panel-domain-cert', { data: { status: 'issued' } })
  expect(dev.status(), await dev.text()).toBe(204)
  await page.reload()
  await expect(cert.getByText('Issued', { exact: true })).toBeVisible()
  await expect(cert.getByText(/^Valid until /)).toBeVisible()
  const httpsOnly = page.getByRole('switch', { name: /Only allow access through the domain/ })
  await expect(httpsOnly).toBeDisabled()
  await cert.getByRole('button', { name: `Switch to https://${PD}` }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByText('The old address keeps working.')).toBeVisible()
  const switched = page.waitForResponse((r) => r.url().endsWith('/api/v1/platform/panel-domain/switch'))
  await dialog.getByRole('button', { name: 'Switch', exact: true }).click()
  const swr = await switched
  expect(swr.status(), await swr.text()).toBe(200)
  expect((await swr.json()).panel_url).toBe(`https://${PD}`)
  await expect(page.getByTestId('panel-url')).toContainText(`https://${PD}`)
  await expect(page.getByRole('link', { name: `Open https://${PD}` })).toHaveAttribute('href', `https://${PD}/o/${orgId}/settings/platform`)

  // Loopback keeps working with https only on, so this page stays usable.
  put = putDomain()
  await httpsOnly.click()
  const on = await put
  expect(on.status(), await on.text()).toBe(200)
  expect(on.request().postDataJSON()).toEqual({ domain: PD, https_only: true })
  await expect(httpsOnly).toBeChecked()
  await page.reload()
  await expect(httpsOnly).toBeChecked()
  await expect(page.getByText(`The panel uses https://${PD}`)).toBeVisible()
  await shot('43-panel-domain-switched')

  await page.getByRole('button', { name: 'Remove domain' }).click()
  await expect(page.getByRole('dialog').getByText(`The panel URL goes back to ${origin}`, { exact: false })).toBeVisible()
  const removed = page.waitForResponse((r) => r.url().endsWith('/api/v1/platform/panel-domain') && r.request().method() === 'DELETE')
  await page.getByRole('dialog').getByRole('button', { name: 'Remove domain' }).click()
  expect((await removed).status()).toBe(204)
  await expect(page.getByTestId('panel-cert')).toHaveCount(0)
  await expect(page.getByTestId('panel-url')).toContainText(origin)
  await expect(input).toHaveValue('')
  const after = await (await page.request.get('/api/v1/platform/panel-domain')).json()
  expect(after).toMatchObject({ domain: '', active: '', https_only: false })
})

test('platform: someone who is not a platform admin gets no Platform tab and a 403', async ({ browser }) => {
  const ctx = await browser.newContext({ locale: 'en-US' })
  await ctx.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  const p2 = await ctx.newPage()
  const platformCalls: string[] = []
  p2.on('request', (r) => {
    if (r.url().includes('/api/v1/platform/')) platformCalls.push(r.url())
  })
  await p2.goto('/login')
  await p2.getByLabel('Email').fill(SEED.email)
  await p2.getByLabel('Password').fill('bob-password-123')
  await p2.getByRole('button', { name: 'Sign in' }).click()
  await expect(p2.getByRole('heading', { name: 'Projects', exact: true })).toBeVisible()
  await p2.goto(`/o/${orgId}/settings`)
  await expect(p2.getByRole('link', { name: 'Notifications' })).toBeVisible()
  await expect(p2.getByRole('link', { name: 'Platform', exact: true })).toHaveCount(0)
  await p2.goto(`/o/${orgId}/settings/platform`)
  await expect(p2.getByText('Only platform admins can change platform settings')).toBeVisible()
  expect(platformCalls).toEqual([])
  const res = await p2.request.get('/api/v1/platform/panel-domain')
  expect(res.status()).toBe(403)
  await ctx.close()
})

test('no response ever carried the secret, and nothing failed', async () => {
  const all = await Promise.all(bodies)
  expect(all.length).toBeGreaterThan(20)
  const leaks = all.filter((b) => [SECRET, S3_SECRET, HOOK_URL].some((x) => b.text.includes(x))).map((b) => b.url)
  expect(leaks).toEqual([])
  // The variables list was fetched and only carries last4.
  const varLists = all.filter((b) => /\/environments\/env_[a-z0-9]+\/variables$/.test(new URL(b.url).pathname))
  expect(varLists.some((b) => b.text.includes(`"last4":"${SECRET_LAST4}"`))).toBe(true)
  expect(apiErrors).toEqual([])
})

test('the panel UI sends a strict CSP and nothing on the way violated it', async () => {
  const res = await page.request.get('/')
  const csp = res.headers()['content-security-policy'] ?? ''
  for (const d of ["default-src 'self'", "connect-src 'self'", "img-src 'self' data:", "style-src 'self'", "frame-ancestors 'none'", "base-uri 'none'", "form-action 'self'"])
    expect(csp).toContain(d)
  expect(csp).toMatch(/script-src 'self'( 'sha256-[A-Za-z0-9+/=]+')+/)
  // The terminal's emulator is WebAssembly; compiling it needs 'wasm-unsafe-eval', which allows
  // no JavaScript eval. Its colored cells are inline style attributes (style-src-attr only).
  expect(csp.replace("'wasm-unsafe-eval'", '').replace("style-src-attr 'unsafe-inline'", '')).not.toContain('unsafe-')
  // Plain HTTP here: no HSTS.
  expect(res.headers()['strict-transport-security']).toBeUndefined()
  // Every page this walk opened (dialogs, menus, tooltips, charts, SSE) ran under that policy.
  expect(cspViolations).toEqual([])
})
