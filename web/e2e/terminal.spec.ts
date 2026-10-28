import { selectOption } from './select'
import { test, expect, type Page } from '@playwright/test'

// The terminal tab against the mock's fake PTY (src/mock/server.ts MockWebSocket).

const ORG = '/o/org_harbor'

type Term = { urls: string[]; resizes: { cols: number; rows: number }[]; typed: string }
const term = (page: Page) => page.evaluate(() => (window as unknown as { __berthMock: { terminal: Term } }).__berthMock.terminal)

test.use({ viewport: { width: 1440, height: 900 } })

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth_lang', 'zh')
  })
})

async function connect(page: Page, path = `${ORG}/services/svc_web/terminal`) {
  await page.goto(path)
  await page.getByRole('button', { name: '连接' }).click()
}

test('connect, type, see the echo, resize, exit code', async ({ page }) => {
  await connect(page)
  await expect(page.getByTestId('terminal-status')).toContainText('已连接')
  const box = page.locator('.wterm')
  await expect(box).toContainText('root@web')
  // The socket carries the CSRF token, the size and no shell (automatic).
  const url = new URL((await term(page)).urls[0]!)
  expect(url.pathname).toMatch(/^\/api\/v1\/orgs\/org_harbor\/instances\/ins_[a-z0-9]+\/terminal$/)
  expect(url.searchParams.get('csrf')).toBe('mock-csrf')
  expect(Number(url.searchParams.get('cols'))).toBeGreaterThan(20)
  expect(url.searchParams.has('shell')).toBe(false)
  // Once mounted the terminal reports its measured size.
  await expect.poll(async () => (await term(page)).resizes.length).toBeGreaterThan(0)

  await box.click()
  await page.keyboard.type('echo marco-polo')
  await page.keyboard.press('Enter')
  await expect(box).toContainText('marco-polo')
  expect((await term(page)).typed).toContain('echo marco-polo\r')

  // A container resize becomes a resize frame with the new grid.
  const before = (await term(page)).resizes.length
  await page.setViewportSize({ width: 1000, height: 700 })
  await expect.poll(async () => (await term(page)).resizes.length).toBeGreaterThan(before)
  const last = (await term(page)).resizes.at(-1)!
  await page.keyboard.type('stty size')
  await page.keyboard.press('Enter')
  await expect(box).toContainText(`${last.rows} ${last.cols}`)

  await page.keyboard.type('exit 3')
  await page.keyboard.press('Enter')
  await expect(page.getByTestId('terminal-ended')).toHaveText('进程已退出（退出码 3）')
  await expect(page.getByTestId('terminal-status')).toContainText('退出码 3')
  // The output stays readable after the exit.
  await expect(box).toContainText('marco-polo')

  // Reconnect opens a fresh session.
  await page.getByRole('button', { name: '重新连接' }).last().click()
  await expect(page.getByTestId('terminal-status')).toContainText('已连接')
  expect((await term(page)).urls.length).toBe(2)
  await page.getByRole('button', { name: '断开' }).click()
  await expect(page.getByTestId('terminal-status')).toContainText('已断开')
})

test('a bash pick goes to the server', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_web/terminal`)
  await selectOption(page.getByRole('combobox', { name: 'Shell' }), 'bash')
  await page.getByRole('button', { name: '连接' }).click()
  await expect(page.getByTestId('terminal-status')).toContainText('/bin/bash')
  expect(new URL((await term(page)).urls[0]!).searchParams.get('shell')).toBe('bash')
})

test('an instance on an offline node explains itself', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_blog/terminal`)
  await expect(page.getByRole('combobox', { name: '实例' })).toContainText('singapore-1 (节点离线)')
  await page.getByRole('button', { name: '连接' }).click()
  await expect(page.getByTestId('terminal-error')).toContainText('实例所在的节点离线了，节点恢复后再试。')
  // No terminal was created for a session that never started.
  await expect(page.locator('.wterm')).toHaveCount(0)
  await expect(page.getByRole('button', { name: '重试' })).toBeVisible()
})

test('session limit is a friendly message', async ({ page }) => {
  await connect(page, `${ORG}/services/svc_web/terminal?term=limit`)
  await expect(page.getByTestId('terminal-error')).toContainText('同时打开的终端太多了')
})

test('viewers get no terminal tab, and a deep link explains why', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_web?role=viewer`)
  await expect(page.getByRole('link', { name: '日志' })).toBeVisible()
  await expect(page.getByRole('link', { name: '终端' })).toHaveCount(0)
  await page.goto(`${ORG}/services/svc_web/terminal`)
  await expect(page.getByText('查看者不能打开终端。')).toBeVisible()
  await expect(page.getByRole('button', { name: '连接' })).toHaveCount(0)
})

test('members need the team setting', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_web/terminal?role=member`)
  await expect(page.getByRole('link', { name: '终端' })).toBeVisible()
  await expect(page.getByText('所有者可以在「团队设置」里允许成员使用。', { exact: false })).toBeVisible()
  await expect(page.getByRole('button', { name: '连接' })).toHaveCount(0)
  // Only owners can flip the switch.
  await page.goto(`${ORG}/settings`)
  await expect(page.getByRole('switch', { name: '成员也可以使用终端' })).toBeDisabled()
})

test('a member can connect once the owner allowed it', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_web/terminal?role=member&termmembers=1`)
  await page.getByRole('button', { name: '连接' }).click()
  await expect(page.getByTestId('terminal-status')).toContainText('已连接')
})
