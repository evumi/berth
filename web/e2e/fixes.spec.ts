import { expectSelectValue, selectOption } from './select'
import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'

// Regression checks against the mock backend (no screenshots). Each test starts a fresh tab, so
// the mock's fixtures start fresh too.

const ORG = '/o/org_harbor'
const MIGRATE = ['sh', '-c', 'npm run migrate && npm start']

type MockReq = { method: string; path: string; body: any }
type Mock = {
  requests: MockReq[]
  gets: string[]
  logUrls: string[]
  expireSession(): void
  dropLogStreams(): void
  burstLogs(n: number): void
  touchNotifications(): void
}

test.use({ viewport: { width: 1440, height: 900 } })

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth_lang', 'zh')
  })
})

const mock = <T,>(page: Page, fn: (m: Mock) => T) =>
  page.evaluate(`(${fn.toString()})(window.__berthMock)`) as Promise<Awaited<T>>
const writes = (page: Page, method: string, path: RegExp) =>
  mock(page, (m) => m.requests).then((rs) => rs.filter((r) => r.method === method && path.test(r.path)))

/** Mutations still in the cache whose variables or result contain `needle`. */
const cachedMutationsWith = (page: Page, needle: string) =>
  page.evaluate((needle) => {
    const qc = (window as any).__berthQueryClient
    return qc
      .getMutationCache()
      .getAll()
      .filter((m: any) => JSON.stringify([m.state.variables ?? null, m.state.data ?? null]).includes(needle)).length
  }, needle)

test('settings: an argv with spaces survives a port-only edit, and arguments edit one by one', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_worker/settings`)
  const args = page.getByRole('group', { name: '启动命令' }).getByRole('textbox')
  await expect(args).toHaveCount(3)
  expect(await args.evaluateAll((els) => els.map((e) => (e as HTMLInputElement).value))).toEqual(MIGRATE)

  await page.getByRole('tab', { name: zh.settings.tabs.networking }).click()
  await page.locator('#s-port').fill('8081')
  await page.getByRole('button', { name: '保存', exact: true }).click()
  await expect(page.getByText(zh.settings.saveOk)).toBeVisible()
  const [first] = await writes(page, 'PATCH', /\/services\/svc_worker$/)
  expect(first!.body.port).toBe(8081)
  expect('command' in first!.body).toBe(false)
  // Reloaded from the server: still the same three arguments.
  await page.reload()
  await page.getByRole('tab', { name: zh.settings.tabs.general }).click()
  await expect(args).toHaveCount(3)
  expect(await args.evaluateAll((els) => els.map((e) => (e as HTMLInputElement).value))).toEqual(MIGRATE)

  // (The reload restarted the mock, so its request log starts over.)
  // Edit the third argument, add a fourth, remove nothing: exactly that list goes out.
  await page.getByRole('textbox', { name: '第 3 个参数' }).fill('npm run migrate && npm start -- --port 8081')
  await page.getByRole('button', { name: '添加参数' }).click()
  await page.getByRole('textbox', { name: '第 4 个参数' }).fill('extra arg')
  await page.getByRole('button', { name: '保存', exact: true }).click()
  await expect.poll(async () => (await writes(page, 'PATCH', /\/services\/svc_worker$/)).length).toBe(1)
  const second = (await writes(page, 'PATCH', /\/services\/svc_worker$/))[0]!
  expect(second.body.command).toEqual(['sh', '-c', 'npm run migrate && npm start -- --port 8081', 'extra arg'])

  // Removing every argument clears the command.
  for (let i = 4; i >= 1; i--) await page.getByRole('button', { name: `删除第 ${i} 个参数` }).click()
  await page.getByRole('button', { name: '保存', exact: true }).click()
  await expect.poll(async () => (await writes(page, 'PATCH', /\/services\/svc_worker$/)).length).toBe(2)
  expect((await writes(page, 'PATCH', /\/services\/svc_worker$/))[1]!.body.command).toEqual([])
})

test('wizard: the command is sent as the arguments typed, spaces kept', async ({ page }) => {
  await page.goto(`${ORG}/projects/prj_shop/new?gh=none`)
  await page.getByRole('radio', { name: /Docker 镜像/ }).click()
  await page.locator('#image').fill('node:22-alpine')
  await page.getByRole('button', { name: '下一步' }).click()
  await page.getByRole('button', { name: '下一步' }).click()
  await page.getByRole('button', { name: /高级设置/ }).click()
  for (const [i, arg] of MIGRATE.entries()) {
    await page.getByRole('button', { name: '添加参数' }).click()
    await page.getByRole('textbox', { name: `第 ${i + 1} 个参数` }).fill(arg)
  }
  await page.getByRole('button', { name: '只创建，先不部署' }).click()
  await expect.poll(async () => (await writes(page, 'POST', /\/projects\/prj_shop\/services$/)).length).toBe(1)
  expect((await writes(page, 'POST', /\/projects\/prj_shop\/services$/))[0]!.body.command).toEqual(MIGRATE)
})

test('variables: drafts stay with their environment; switching asks to discard', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_web/variables`)
  await expect(page.getByText('DATABASE_URL')).toBeVisible()
  await page.getByRole('button', { name: '添加变量' }).first().click()
  await page.getByPlaceholder('DATABASE_URL').fill('PROD_ONLY_KEY')
  await page.getByPlaceholder(zh.variables.valuePlaceholder).fill('prod-only-value')

  const picker = page.getByLabel(zh.service.environment)
  await selectOption(picker, { label: 'PR #42' })
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByText(zh.variables.discardTitle)).toBeVisible()
  // Keep editing: still production, draft still there.
  await dialog.getByRole('button', { name: zh.common.cancel }).click()
  await expect(page).not.toHaveURL(/env=/)
  await expectSelectValue(picker, 'env_shop_prod')
  await expect(page.getByPlaceholder('DATABASE_URL')).toHaveValue('PROD_ONLY_KEY')

  // Switch for real: the draft is dropped and nothing was written anywhere.
  await selectOption(picker, { label: 'PR #42' })
  await dialog.getByRole('button', { name: zh.variables.discardConfirm }).click()
  await expect(page).toHaveURL(/env=env_shop_pr42/)
  await expect(page.getByPlaceholder('DATABASE_URL')).toHaveCount(0)
  expect(await writes(page, 'PUT', /\/variables$/)).toEqual([])

  // Without drafts the picker switches straight away; a draft saved here goes to this env.
  await selectOption(picker, { label: '生产' })
  await expect(page).not.toHaveURL(/env=/)
  await page.getByRole('button', { name: '添加变量' }).first().click()
  await page.getByPlaceholder('DATABASE_URL').fill('PROD_KEY')
  await page.getByPlaceholder(zh.variables.valuePlaceholder).fill('secret-value-9f8e7d')
  await page.getByRole('button', { name: zh.common.save, exact: true }).click()
  await expect.poll(async () => (await writes(page, 'PUT', /\/variables$/)).map((r) => r.path)).toEqual([
    '/orgs/org_harbor/environments/env_shop_prod/variables',
  ])
  // Value fields are plain text but keep autofill and password managers out.
  await page.getByRole('button', { name: '添加变量' }).first().click()
  const value = page.getByPlaceholder(zh.variables.valuePlaceholder)
  await expect(value).toHaveAttribute('autocomplete', 'off')
  await expect(value).toHaveAttribute('data-1p-ignore', 'true')
  await expect(value).toHaveAttribute('data-lpignore', 'true')
  // Once the form is gone, the saved value is not left in the mutation cache.
  await page.getByRole('navigation', { name: 'web' }).getByRole('link', { name: zh.service.tabs.settings }).click()
  await expect(page).toHaveURL(/\/settings$/)
  await expect.poll(() => cachedMutationsWith(page, 'secret-value-9f8e7d')).toBe(0)
})

test('logs: selection pauses updates and copying uses the filtered buffer', async ({ page, context }) => {
  await context.grantPermissions(['clipboard-read', 'clipboard-write'])
  await page.goto(`${ORG}/services/svc_web/logs`)
  await expect(page.getByText('已连接')).toBeVisible()
  const log = page.getByRole('log')
  const rows = log.locator(':scope > div')
  await expect.poll(() => rows.count()).toBeGreaterThan(30)
  const message = rows.first().locator('span').last()
  const selected = await message.innerText()
  await message.click({ clickCount: 3 })
  await expect(page.getByRole('button', { name: '继续', exact: true })).toBeVisible()
  const before = await rows.allInnerTexts()
  await mock(page, (m) => m.burstLogs(10))
  await expect(page.getByText(/已暂停，有 \d+ 条新日志/)).toBeVisible()
  expect(await rows.allInnerTexts()).toEqual(before)
  expect(await message.evaluate((el) => getComputedStyle(el).userSelect)).toBe('text')
  expect(await page.evaluate(() => window.getSelection()?.toString())).toContain(selected)

  await page.getByRole('textbox', { name: '搜索日志' }).fill(selected)
  const matching = before.filter((line) => line.includes(selected))
  await expect(rows).toHaveCount(matching.length)
  expect(matching.length).toBeLessThan(before.length)
  await page.getByRole('button', { name: '复制当前日志' }).click()
  const copied = await page.evaluate(() => navigator.clipboard.readText())
  expect(copied).toContain(selected)
  expect(copied).toMatch(/^\d{4}-\d\d-\d\dT\S+ \[\S+\] (stdout|stderr) /)
  expect(copied.split('\n')).toHaveLength(matching.length)
  for (const line of copied.split('\n')) expect(line).toContain(selected)
})

test('logs: a reconnect resumes with since= and shows nothing twice', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_web/logs`)
  await expect(page.getByText('已连接')).toBeVisible()
  await page.waitForTimeout(2500)
  const rows = page.getByRole('log').locator(':scope > div')
  const before = await rows.count()
  expect(before).toBeGreaterThan(30)
  await mock(page, (m) => m.dropLogStreams())
  await expect.poll(() => mock(page, (m) => m.logUrls.length), { timeout: 10_000 }).toBe(2)
  const [firstUrl, again] = await mock(page, (m) => m.logUrls)
  expect(new URL(firstUrl!, 'http://x').searchParams.get('since')).toBeNull()
  const since = new URL(again!, 'http://x').searchParams.get('since')
  expect(since).toMatch(/^\d{4}-\d\d-\d\dT/)
  expect(Date.now() - Date.parse(since!)).toBeLessThan(10_000)
  await expect(page.getByText('已连接')).toBeVisible()
  await page.waitForTimeout(1500)
  const texts = await rows.allInnerTexts()
  // The mock replays the rest of the last second (like the agent); none of it shows twice.
  expect(new Set(texts).size).toBe(texts.length)
  // No second copy of the 60-line tail: a few live lines at most.
  expect(texts.length - before).toBeLessThan(10)
})

test('logs: the paused buffer is capped and says how much it left out', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_web/logs`)
  await expect(page.getByText('已连接')).toBeVisible()
  await page.getByRole('button', { name: '暂停' }).click()
  await mock(page, (m) => m.burstLogs(6000))
  const footer = page.getByText(/已暂停，有 \d+ 条新日志/)
  await expect(footer).toContainText('已暂停，有 5000 条新日志')
  // The buffer is full (5000) before the burst's last lines arrive; wait for the count to settle.
  await expect.poll(async () => Number((await footer.innerText()).match(/已省略 (\d+) 行/)?.[1])).toBeGreaterThanOrEqual(1000)
  await page.getByRole('button', { name: '继续' }).first().click()
  await expect(page.getByText('5000 行')).toBeVisible()
  await expect(page.getByText(/已省略/)).toHaveCount(0)
})

test('logs: the instance filter does not survive an environment switch', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_web/logs`)
  await expect(page.getByText('已连接')).toBeVisible()
  const filter = page.getByLabel('所有实例')
  await filter.click()
  const choice = page.getByRole('listbox').getByRole('option').nth(1)
  const option = await choice.getAttribute('data-value')
  await choice.click()
  await expect.poll(async () => (await mock(page, (m) => m.logUrls)).at(-1)).toContain(`instance=${option}`)
  await selectOption(page.getByLabel(zh.service.environment), { label: 'PR #42' })
  await expect(page).toHaveURL(/env=env_shop_pr42/)
  await expectSelectValue(filter, '')
  await expect.poll(async () => (await mock(page, (m) => m.logUrls)).at(-1)).toContain('environment=env_shop_pr42')
  expect((await mock(page, (m) => m.logUrls)).at(-1)).not.toContain('instance=')
})

test('github return: ?reason=__proto__ shows the generic text instead of crashing', async ({ page }) => {
  const errors: string[] = []
  page.on('pageerror', (e) => errors.push(e.message))
  await page.goto(`${ORG}/settings?github=error&reason=__proto__`)
  const reasons = zh.github.errorReasons as Record<string, string>
  await expect(page.getByTestId('github-card').getByText(reasons.default!)).toBeVisible()
  expect(errors).toEqual([])
})

test('a 401 drops every cached query; signing in starts from an empty cache', async ({ page }) => {
  await page.goto(`${ORG}/projects/prj_shop`)
  await expect(page.getByRole('link', { name: 'web', exact: true })).toBeVisible()
  const orgKeys = () =>
    page.evaluate(() =>
      (window as any).__berthQueryClient
        .getQueryCache()
        .getAll()
        .filter((q: any) => q.queryKey[0] === 'org').length,
    )
  expect(await orgKeys()).toBeGreaterThan(0)
  await mock(page, (m) => m.expireSession())
  // Any request now gets the 401. Refetch on purpose: clicking a link raced the page's own
  // polling (which could redirect first) and could land on a cached page that fetched nothing.
  await page.evaluate(() => (window as any).__berthQueryClient.invalidateQueries())
  await expect(page).toHaveURL(/\/login/)
  await expect.poll(orgKeys).toBe(0)

  // Something left behind (say, by a request in flight) must not outlive the next sign-in.
  await page.evaluate(() => (window as any).__berthQueryClient.setQueryData(['org', 'org_harbor', 'leftover'], { stale: true }))
  await page.getByLabel('邮箱').fill('lin@harbor.dev')
  await page.getByLabel('密码').fill('berth1234')
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await expect(page).toHaveURL(/\/o\/org_harbor/)
  expect(await page.evaluate(() => (window as any).__berthQueryClient.getQueryData(['org', 'org_harbor', 'leftover']))).toBeUndefined()
})

test('notifications: a save refetches first and stops when someone else changed the list', async ({ page }) => {
  await page.goto(`${ORG}/settings/notifications`)
  await expect(page.getByText('ops@harbor.dev')).toBeVisible()
  await mock(page, (m) => m.touchNotifications())
  await page.getByRole('radio', { name: 'English' }).click()
  await expect(page.getByText(zh.notify.changedElsewhere)).toBeVisible()
  expect(await writes(page, 'PUT', /\/notifications$/)).toEqual([])
  // The page now shows the other change; saving again goes through and keeps it.
  await page.getByRole('radio', { name: 'English' }).click()
  await expect.poll(async () => (await writes(page, 'PUT', /\/notifications$/)).length).toBe(1)
  const put = (await writes(page, 'PUT', /\/notifications$/))[0]!
  expect(put.body.language).toBe('en')
  expect(put.body.items[0].events).toEqual(['backup.failed'])

  await page.getByRole('button', { name: '添加渠道' }).click()
  const dialog = page.getByRole('dialog')
  for (const input of [dialog.getByLabel(zh.notify.fields.url), dialog.getByLabel(zh.notify.fields.signing_secret)]) {
    await expect(input).toHaveAttribute('autocomplete', 'new-password')
    await expect(input).toHaveAttribute('data-1p-ignore', 'true')
  }
})

test('notifications: a Feishu bot channel checks its URL and sends the signing secret', async ({ page }) => {
  await page.goto(`${ORG}/settings/notifications`)
  await page.getByRole('button', { name: '添加渠道' }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByRole('radio', { name: zh.notify.kinds.feishu }).click()
  const url = dialog.getByLabel(zh.notify.fields.feishuUrl)
  await expect(url).toHaveAttribute('autocomplete', 'new-password')
  await url.fill('https://oapi.dingtalk.com/robot/send?access_token=abc')
  await expect(dialog.getByText('这不像机器人的 Webhook 地址', { exact: false })).toBeVisible()
  await expect(dialog.getByRole('button', { name: zh.common.save })).toBeDisabled()
  await url.fill('https://open.feishu.cn/open-apis/bot/v2/hook/3f0c-feishu-token')
  await dialog.getByLabel(zh.notify.fields.botSigning).fill('feishu-signing-secret')
  await dialog.getByRole('button', { name: zh.common.save }).click()
  await expect.poll(async () => (await writes(page, 'PUT', /\/notifications$/)).length).toBe(1)
  const put = (await writes(page, 'PUT', /\/notifications$/))[0]!
  const added = put.body.items.at(-1)
  expect(added).toMatchObject({ kind: 'feishu', url: 'https://open.feishu.cn/open-apis/bot/v2/hook/3f0c-feishu-token', signing_secret: 'feishu-signing-secret' })
  await expect(page.getByText('••••oken')).toBeVisible()
})

test('backup storage: the secret key input keeps password managers out', async ({ page }) => {
  await page.goto(`${ORG}/settings/backups`)
  const sk = page.locator('#bt-sk')
  await expect(sk).toHaveAttribute('autocomplete', 'new-password')
  await expect(sk).toHaveAttribute('data-1p-ignore', 'true')
})

test('nodes: the join command does not stay in the mutation cache', async ({ page }) => {
  await page.goto(`${ORG}/nodes`)
  await page.getByRole('button', { name: '添加节点' }).first().click()
  await page.getByRole('button', { name: '生成命令' }).click()
  await expect(page.getByText('这条命令只显示这一次', { exact: false })).toBeVisible()
  await page.getByRole('button', { name: zh.common.done }).click()
  await expect.poll(() => cachedMutationsWith(page, 'BERTH_TOKEN')).toBe(0)
})

test('non-admins never poll /nodes', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_web?admin=0`)
  await expect(page.getByText(zh.deployments.instances, { exact: true }).first()).toBeVisible()
  await page.goto(`${ORG}/nodes`)
  await expect(page.getByText(zh.nodes.forbidden)).toBeVisible()
  await page.waitForTimeout(1000)
  expect((await mock(page, (m) => m.gets)).filter((p) => p.startsWith('/nodes'))).toEqual([])
})

test('mock check hints: no HTTP health path hint for a database (like the API)', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_pg`)
  // Postgres is a member cluster (like the API's Hints): its readiness hint is about members.
  await expect(page.getByText(zh.hints.database_single_member!)).toBeVisible()
  await expect(page.getByText(zh.hints.no_health_path!)).toHaveCount(0)
})

test('settings: a database has no stateful or volume-sharing switch, and its readiness copy does not offer one', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_pg/settings?tab=networking`)
  await expect(page.getByRole('switch', { name: zh.wizard.public })).toBeVisible()
  await page.getByRole('tab', { name: zh.settings.tabs.resources }).click()
  await expect(page.locator('#s-replicas')).toBeVisible()
  await expect(page.getByRole('switch', { name: zh.wizard.stateful })).toHaveCount(0)
  await expect(page.getByRole('switch', { name: zh.settings.volumeOverlap })).toHaveCount(0)
  await page.goto(`${ORG}/services/svc_pg`)
  await expect(page.getByText(zh.hints.database_single_member!)).toBeVisible()
  await expect(page.getByText(zh.hints.stateful_recreate!)).toHaveCount(0)
})

test('settings: turning volume sharing off again makes the service stateful with one replica', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_blog/settings?tab=resources`)
  const sw = page.getByRole('switch', { name: zh.settings.volumeOverlap })
  await sw.click()
  await page.locator('#s-replicas').fill('2')
  await page.getByRole('button', { name: '保存', exact: true }).click()
  await expect(page.getByText(zh.settings.saveOk)).toBeVisible()
  const [on] = await writes(page, 'PATCH', /\/services\/svc_blog$/)
  expect(on!.body).toMatchObject({ volume_overlap: true, stateful: false, replicas: 2, strategy: 'bluegreen' })
  await sw.click()
  await expect(page.locator('#s-replicas')).toBeDisabled()
  await page.getByRole('button', { name: '保存', exact: true }).click()
  await expect.poll(async () => (await writes(page, 'PATCH', /\/services\/svc_blog$/)).length).toBe(2)
  const [, off] = await writes(page, 'PATCH', /\/services\/svc_blog$/)
  expect(off!.body).toMatchObject({ volume_overlap: false, stateful: true, replicas: 1, strategy: 'recreate' })
})
