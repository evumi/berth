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

test('the Ghostty core renders graphemes, underline styles, links and the alternate screen', async ({ page }) => {
  const wasm: string[] = []
  const builtin: string[] = []
  page.on('request', (r) => {
    if (r.url().includes('ghostty-vt')) wasm.push(r.url())
    if (r.url().includes('wasm-inline')) builtin.push(r.url())
  })
  const warnings: string[] = []
  page.on('console', (m) => {
    if (m.text().includes('Ghostty core unavailable')) warnings.push(m.text())
  })
  await connect(page)
  const box = page.locator('.wterm')
  await expect(box).toContainText('root@web')
  await box.click()
  await page.keyboard.type('vtdemo')
  await page.keyboard.press('Enter')
  // A ZWJ family and a combining accent stay whole clusters.
  const graphemes = box.locator('.term-row', { hasText: 'graphemes:' })
  await expect(graphemes).toContainText('[\u{1F468}\u200D\u{1F469}\u200D\u{1F467}\u200D\u{1F466}] [\u{1F1EF}\u{1F1F5}] [e\u0301] [क्षि]')
  // SGR 4:3 with an SGR 58 colour is a coloured curly underline; 4:4 is dotted.
  await expect(box.locator('span', { hasText: /^curly$/ })).toHaveAttribute('style', /text-decoration-style:wavy.*text-decoration-color:rgb\(247, ?110, ?102\)/)
  await expect(box.locator('span', { hasText: /^dotted$/ })).toHaveAttribute('style', /text-decoration-style:dotted/)
  // OSC 8 becomes a real link that opens without an opener.
  const link = box.locator('a.term-link')
  await expect(link).toHaveAttribute('href', 'https://berth.example.com/docs')
  await expect(link).toHaveAttribute('rel', 'noopener noreferrer')

  // A full-screen app owns the alternate screen; quitting restores the shell's output.
  await page.keyboard.type('less')
  await page.keyboard.press('Enter')
  await expect(box).toContainText('PAGER-SCREEN')
  await expect(box).not.toContainText('graphemes:')
  await page.keyboard.type('q')
  await expect(box).not.toContainText('PAGER-SCREEN')
  await expect(box).toContainText('graphemes:')

  expect(wasm.length).toBeGreaterThan(0)
  // A silent fallback to wterm's built-in core would still pass the checks above.
  expect(warnings).toEqual([])
  expect(builtin).toEqual([])
})

test('the emulator loads only once a terminal connects', async ({ page }) => {
  const loaded: string[] = []
  page.on('request', (r) => {
    if (/ghostty|wasm-inline|\.wasm/.test(r.url())) loaded.push(r.url())
  })
  await page.goto(`${ORG}/services/svc_web`)
  await page.getByRole('link', { name: '终端' }).click()
  await expect(page.getByRole('button', { name: '连接' })).toBeVisible()
  expect(loaded).toEqual([])
  await page.getByRole('button', { name: '连接' }).click()
  await expect(page.getByTestId('terminal-status')).toContainText('已连接')
  await expect.poll(() => loaded.some((u) => u.includes('ghostty-vt'))).toBe(true)
})

// libghostty rewraps lines on a resize and leaves the cursor on a wrong column; a shell with line
// editing hides that by redrawing its prompt. With the redraw off (a shell without line editing)
// the page itself has to put the cursor back, or what is typed next lands on top of the prompt.
test('the cursor stays after what was typed when the window is narrowed and widened', async ({ page }) => {
  const cursor = () =>
    page.evaluate(() => {
      const w = document.querySelector('.wterm')!
      const rows = [...w.querySelectorAll('.term-row')]
      const cur = w.querySelector('.term-cursor')!
      const row = rows.find((r) => r.contains(cur))!
      const cell = cur.getBoundingClientRect().width
      return { line: row.textContent!.trimEnd(), col: Math.round((cur.getBoundingClientRect().left - row.getBoundingClientRect().left) / cell) }
    })
  await page.setViewportSize({ width: 800, height: 900 })
  await connect(page)
  await expect(page.getByTestId('terminal-status')).toContainText('已连接')
  await page.evaluate(() => {
    ;(window as unknown as { __berthMock: { terminal: { redraw: boolean } } }).__berthMock.terminal.redraw = false
  })
  // Narrower than 80 columns from the start: the first prompt must not be reflowed either.
  await expect.poll(cursor).toEqual({ line: 'root@web-web1p:/app#', col: 21 })
  await page.keyboard.type('echo hi')
  await expect.poll(cursor).toEqual({ line: 'root@web-web1p:/app# echo hi', col: 28 })
  // 1440 → 900 px is 143 → 74 columns: without the correction the cursor comes back at column 18.
  for (const width of [1440, 900, 1300, 780]) {
    // Wait for the grid to change before looking: the cursor is right until it does.
    const sent = (await term(page)).resizes.length
    await page.setViewportSize({ width, height: 900 })
    await expect.poll(async () => (await term(page)).resizes.length).toBeGreaterThan(sent)
    expect(await cursor()).toEqual({ line: 'root@web-web1p:/app# echo hi', col: 28 })
  }
  await page.keyboard.type(' there')
  await expect.poll(cursor).toEqual({ line: 'root@web-web1p:/app# echo hi there', col: 34 })
})

// A tracked cell is addressed in the whole buffer, the cursor on the screen: with history above
// the screen the two differ, and lines that rewrap move rows in and out of the history.
test('the cursor stays in place after a resize when the terminal has scrolled', async ({ page }) => {
  const cursor = () =>
    page.evaluate(() => {
      const w = document.querySelector('.wterm')!
      const rows = [...w.querySelectorAll('.term-row')]
      const cur = w.querySelector('.term-cursor')!
      const row = rows.find((r) => r.contains(cur))!
      const cell = cur.getBoundingClientRect().width
      return { line: row.textContent!.trimEnd(), col: Math.round((cur.getBoundingClientRect().left - row.getBoundingClientRect().left) / cell) }
    })
  await page.setViewportSize({ width: 780, height: 900 })
  await connect(page)
  await expect(page.getByTestId('terminal-status')).toContainText('已连接')
  await page.evaluate(() => {
    ;(window as unknown as { __berthMock: { terminal: { redraw: boolean } } }).__berthMock.terminal.redraw = false
  })
  await expect.poll(cursor).toEqual({ line: 'root@web-web1p:/app#', col: 21 })
  // A line longer than the screen is wide (it wraps), then enough output to scroll.
  await page.keyboard.type(`echo ${'x'.repeat(100)}`)
  await page.keyboard.press('Enter')
  for (let i = 0; i < 8; i++) {
    await page.keyboard.type('env')
    await page.keyboard.press('Enter')
  }
  await page.keyboard.type('echo hi')
  await expect.poll(cursor).toEqual({ line: 'root@web-web1p:/app# echo hi', col: 28 })
  for (const width of [1440, 800, 1300]) {
    const sent = (await term(page)).resizes.length
    await page.setViewportSize({ width, height: 900 })
    await expect.poll(async () => (await term(page)).resizes.length).toBeGreaterThan(sent)
    expect(await cursor()).toEqual({ line: 'root@web-web1p:/app# echo hi', col: 28 })
  }
  await page.keyboard.type(' there')
  await expect.poll(cursor).toEqual({ line: 'root@web-web1p:/app# echo hi there', col: 34 })
})
