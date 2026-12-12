// PW_STATIC=1 pnpm exec playwright test -c playwright.real.config.ts
import { mkdir, writeFile } from 'node:fs/promises'
import { expect, test, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'

const words = zh.staticSite.workbench
const credentials = { email: 'site@example.org', password: 'test-only-pass-458' }
// A Go archive/zip fixture with one dist/index.html.
const zip = Buffer.from(
  'UEsDBBQACAAIAAAAAAAAAAAAAAAAAAAAAAAPAAAAZGlzdC9pbmRleC5odG1sAAwA8/88aDE+WklQPC9oMT4DAFBLBwjshaAlEwAAAAwAAABQSwECFAAUAAgACAAAAAAA7IWgJRMAAAAMAAAADwAAAAAAAAAAAAAAAAAAAAAAZGlzdC9pbmRleC5odG1sUEsFBgAAAAABAAEAPQAAAFAAAAAAAA==',
  'base64',
)

for (const theme of ['light', 'dark'])
  test(`static publish, streaming, snapshots and rules in ${theme}`, async ({ page }, info) => {
    const { errors, org, headers, projectId, projectPath, shot, dialog, button } = await fixture(
      page,
      theme,
      'Documentation',
    )
    await page.goto(projectPath)
    await button(zh.nav.addNew).click()
    await page.getByRole('menuitem', { name: zh.staticSite.wizardCardTitle }).click()
    await page.locator('#static-name').fill('marketing-docs')
    await expect(dialog).toContainText('https://marketing-docs-production.nwind.berth.example.com')
    await page.getByRole('radio', { name: words.gitMode }).click()
    await expect(page.locator('#static-branch')).toBeVisible()
    await shot('create-git')
    await page.getByRole('radio', { name: words.directMode }).click()
    await page.locator('#new-site-ttl').click()
    await page.getByRole('option', { name: zh.protection.ttlOption(24), exact: true }).click()
    await expect(page.locator('#new-site-ttl')).toBeFocused()
    await button(zh.common.cancel).focus()
    await page.keyboard.press('Tab')
    await expect(button(zh.staticSite.createStaticBtn)).toBeFocused()
    await shot('create', true)
    await button(zh.staticSite.createStaticBtn).click()
    await expect(page.getByText(words.preview, { exact: true })).toBeVisible()
    const site = new URL(page.url()).pathname
    await expect(page.locator('nav[aria-label="marketing-docs"]')).toContainText(zh.service.tabs.logs)
    await expect(page.locator('nav[aria-label="marketing-docs"]')).not.toContainText(zh.service.tabs.terminal)
    await shot('empty', true)
    await button('CLI / MCP').click()
    await dialog.getByRole('radio', { name: 'MCP', exact: true }).click()
    await expect(dialog).toContainText('berth_publish_static')
    await dialog.getByRole('radio', { name: words.prompt }).click()
    await expect(dialog).toContainText('marketing-docs-production')
    await shot('prompt')
    await page.keyboard.press('Escape')
    await expect(dialog).toHaveCount(0)
    const root = info.outputPath('dist')
    await mkdir(root + '/assets', { recursive: true })
    await writeFile(root + '/index.html', '<h1>Docs</h1>')
    await writeFile(root + '/assets/styles.css', 'body { color: inherit }'.repeat(64))
    await writeFile(root + '/.berthignore', '*.tmp')
    await writeFile(root + '/ignore.tmp', 'ignored')
    const session = await page.context().newCDPSession(page)
    const data = { items: [], files: [root], dragOperationsMask: 1 }
    const drag = (type: 'dragEnter' | 'dragOver' | 'drop') =>
      session.send('Input.dispatchDragEvent', { type, x: 600, y: 320, data })
    await drag('dragEnter')
    await drag('dragOver')
    await expect(page.getByText(words.review)).toBeVisible()
    await shot('drag')
    await drag('drop')
    await expect(dialog).toContainText(zh.staticSite.deployment.files(2))
    const publish = async (message: string) => {
      await page.locator('#static-message').fill(message)
      const response = page.waitForResponse(
        (r) => r.url().includes('/static-upload') && r.request().method() === 'POST',
      )
      await dialog.getByRole('button', { name: words.publish, exact: true }).click()
      const r = await response
      expect(r.status(), await r.text()).toBe(201)
      return (await r.json()).id as string
    }
    await shot('upload')
    const stream = page.waitForResponse(
      (r) => r.url().includes('/deployments/') && r.url().endsWith('/stream') && r.status() === 200,
    )
    const refreshed = page.waitForResponse(async (response) => {
      const api = new URL(response.url())
      if (!api.pathname.endsWith('/artifacts') || api.searchParams.get('project_id') !== projectId)
        return false
      const result = await response.json().catch(() => null)
      return !!result?.items?.some(
        (s: { name: string; environments: { live_deployment_id?: string }[] }) =>
          s.name === 'marketing-docs' && s.environments.some((env) => env.live_deployment_id),
      )
    })
    const first = await publish('Updated layout')
    await expect(page.getByText('==> Staging', { exact: false }).first()).toBeVisible()
    expect((await stream).url()).toContain(first)
    expect((await refreshed).status()).toBe(200)
    await expect(page.getByLabel(words.filter)).toHaveCount(0)
    for (const heading of [words.files, words.quick, words.access, words.hosting]) {
      await expect(page.getByText(heading, { exact: true })).toHaveCount(0)
    }
    await expect(page.getByText('==> Live', { exact: false }).first()).toBeVisible()
    await expect(page.getByText(zh.deployments.deployOk, { exact: true })).toBeHidden({ timeout: 8000 })
    await shot('live', true)
    await button('CLI / MCP').click()
    await expect(dialog).toContainText(`--base-deployment-id ${first}`)
    await dialog.getByRole('radio', { name: 'MCP', exact: true }).click()
    await expect(dialog).toContainText(`"base_deployment_id": "${first}"`)
    await page.keyboard.press('Escape')
    await expect(dialog).toHaveCount(0)
    await page.getByRole('radio', { name: zh.deployments.timeline, exact: true }).click()
    await expect(page.getByText('Staged on ingress', { exact: false }).first()).toBeVisible()
    await shot('timeline')
    const tab = (name: string) =>
      page.locator('nav[aria-label="marketing-docs"]').getByRole('link', { name, exact: true })
    await tab(zh.service.tabs.files).click()
    await page.getByRole('radio', { name: '文件清单' }).click()
    await expect(page.locator('p[title="assets/styles.css"]')).toBeVisible()
    await shot('files', true)
    const filter = page.getByLabel(words.filter)
    await filter.fill('missing')
    await expect(page.getByText(words.noResults)).toBeVisible()
    await button(words.clear).click()
    await tab(zh.service.tabs.overview).click()
    for (const file of [
      { name: 'report.html', mimeType: 'text/html', buffer: Buffer.from('<h1>Single</h1>') },
      { name: 'dist.zip', mimeType: 'application/zip', buffer: zip },
    ]) {
      await button(words.upload).click()
      await dialog.locator('input[type=file]').first().setInputFiles(file)
      const id = await publish(file.name)
      await expect
        .poll(
          async () =>
            (await (await page.request.get(`/api/v1/orgs/${org}/deployments/${id}`)).json()).deployment
              .status,
        )
        .toBe('live')
      const snap = await (await page.request.get(`/api/v1/orgs/${org}/deployments/${id}/static-files`)).json()
      expect(snap.files.map((f: { path: string }) => f.path)).toEqual(['index.html'])
      await expect(page.getByText('==> Live', { exact: false }).first()).toBeVisible()
    }
    await tab(zh.service.tabs.deployments).click()
    await expect(page.getByText('Updated layout').first()).toBeVisible()
    await shot('deployments')
    await tab(zh.service.tabs.logs).click()
    await expect(page.getByText('==> Live', { exact: false }).first()).toBeVisible()
    await page.getByRole('combobox', { name: zh.deployments.columns.version }).click()
    await page.getByRole('option', { name: new RegExp(first) }).click()
    await expect(page.getByText('Updated layout')).toBeVisible()
    await shot('logs', true)
    await page.getByRole('radio', { name: words.search }).click()
    await page.getByLabel(zh.logSearch.queryLabel).fill('==> Staging')
    await page.getByLabel(zh.logSearch.queryLabel).press('Enter')
    await expect(page.getByText(zh.logSearch.results(3))).toBeVisible()
    await shot('search')
    await page.goto(site + '/deployments/' + first)
    let finish: () => void
    const gate = new Promise<void>((resolve) => {
      finish = resolve
    })
    const request = page.waitForRequest((r) => r.url().endsWith(first + '/static-files'))
    await page.route(
      '**/' + first + '/static-files',
      async (route) => {
        await gate
        await route.fulfill({
          status: 503,
          json: { error: { code: 'unavailable', message: 'Static site storage is temporarily unavailable' } },
        })
      },
      { times: 1 },
    )
    await button(words.files).click()
    await request
    await shot('snapshot-loading')
    finish!()
    await expect(button(zh.common.retry)).toBeVisible()
    await shot('snapshot-error')
    await button(zh.common.retry).click()
    await expect(page.getByText('assets/styles.css', { exact: true })).toBeVisible()
    await shot('snapshot', true)
    const rollback = page.waitForResponse(
      (r) => r.url().endsWith(first + '/rollback') && r.request().method() === 'POST',
    )
    await button(zh.deployments.rollbackShort).click()
    await dialog.getByRole('button', { name: zh.common.confirm, exact: true }).click()
    const rolled = await rollback
    expect(rolled.status(), await rolled.text()).toBe(201)
    const rollbackId = (await rolled.json()).id
    await page.goto(site + '/deployments/' + rollbackId)
    await expect(page.getByText('==> Live', { exact: false }).first()).toBeVisible({ timeout: 12000 })
    await expect(page.getByText('==> Switching', { exact: false }).first()).toBeVisible()
    await expect(page.getByText('==> Build', { exact: false })).toHaveCount(0)
    await shot('rollback')
    await page.goto(site + '/settings?tab=deploy')
    await page.getByRole('switch', { name: words.viewer }).click()
    await page.getByRole('switch', { name: words.listing }).click()
    await button(words.addRedirect).click()
    await page.getByLabel(words.from, { exact: true }).fill('/from')
    await page.getByLabel(words.to, { exact: true }).fill('/from')
    await expect(page.getByText(words.cycle)).toBeVisible()
    await shot('cycle')
    await page.getByLabel(words.to, { exact: true }).fill('/to')
    await button(words.isolation).click()
    await shot('settings', true)
    const patch = page.waitForResponse(
      (r) => r.request().method() === 'PATCH' && r.url().includes('/services/'),
    )
    await page
      .getByTestId('settings-save-bar')
      .getByRole('button', { name: zh.common.save, exact: true })
      .click()
    const saved = await patch
    expect(saved.status(), await saved.text()).toBe(200)
    const config = (await saved.json()).static
    expect(config).toMatchObject({
      directory_listing: true,
      auto_viewer: true,
      redirects: [{ from: '/from', to: '/to' }],
    })
    expect(config.headers[0].headers['Cross-Origin-Opener-Policy']).toBe('same-origin')
    await page.getByTestId('settings-tab-networking').click()
    await expect(page.getByText(words.access, { exact: true })).toBeVisible()
    await expect(page.getByText(zh.settings.saveOk, { exact: true })).toBeHidden({ timeout: 8000 })
    await expect(button(zh.common.retry)).toHaveCount(0)
    await shot('access', true)
    await button(zh.protection.share).click()
    await expect(dialog).toBeVisible()
    await shot('share')
    await page.keyboard.press('Escape')
    await expect(dialog).toHaveCount(0)
    await page.getByTestId('settings-tab-resources').click()
    await expect(page.getByLabel(words.quota)).toBeVisible()
    await shot('hosting', true)
    await page.goto(projectPath)
    await expect(page.getByTestId('canvas-artifacts')).toHaveAttribute('aria-pressed', 'false')
    await page.getByTestId('canvas-artifacts').click()
    await expect(page.getByText('marketing-docs', { exact: true }).first()).toBeVisible()
    await shot('project', true)
    await button(zh.nav.addNew).click()
    await page.getByRole('menuitem', { name: zh.staticSite.wizardCardTitle }).click()
    await page.locator('#static-name').fill('one-step-report')
    await dialog
      .locator('input[type=file]')
      .first()
      .setInputFiles({ name: 'report.html', mimeType: 'text/html', buffer: Buffer.from('<h1>Report</h1>') })
    await button(words.createPublish).click()
    await expect(page.getByText('==> Live', { exact: false }).first()).toBeVisible({ timeout: 12000 })
    await page
      .locator('nav[aria-label="one-step-report"]')
      .getByRole('link', { name: zh.service.tabs.files, exact: true })
      .click()
    await page.getByRole('radio', { name: '文件清单' }).click()
    await expect(page.locator('p[title="index.html"]')).toBeVisible()
    const repo = await page.request.post(`/api/v1/orgs/${org}/projects/${projectId}/services`, {
      headers,
      data: {
        name: 'git-docs',
        kind: 'static',
        source: { type: 'git', repo_url: 'https://example.org/docs.git', branch: 'main' },
      },
    })
    expect(repo.status(), await repo.text()).toBe(201)
    await page.goto(`/o/${org}/services/${(await repo.json()).id}`)
    const gitNav = page.locator('nav[aria-label="git-docs"]')
    await expect(gitNav).toContainText(zh.service.tabs.variables)
    await expect(gitNav).toContainText(zh.service.tabs.logs)
    await expect(button(words.upload)).toBeVisible()
    await shot('git')
    expect(errors).toEqual([])
  })

async function checkTouchTargets(page: Page, area: 'artifact-card' | 'artifact-workbench') {
  const misses = () =>
    page
      .getByTestId(area)
      .locator('button:visible, a:visible, input:visible')
      .evaluateAll((controls) =>
        controls.flatMap((control) => {
          const { width, height, left, right } = control.getBoundingClientRect()
          if (width >= 40 && height >= 40 && left >= 0 && right <= innerWidth) return []
          return [
            { name: control.getAttribute('aria-label') ?? control.textContent, width, height, left, right },
          ]
        }),
      )
  await expect.poll(misses, { message: area + ' at ' + page.viewportSize()?.width }).toEqual([])
}

async function fixture(page: Page, theme: string, projectName: string) {
  const errors: string[] = []
  page.on('pageerror', (e) => errors.push(e.message))
  const { needs_setup } = await (await page.request.get('/api/v1/setup')).json()
  const login = needs_setup
    ? await page.request.post('/api/v1/setup', {
        data: { ...credentials, name: 'Site editor', org_name: 'Northwind', org_slug: 'nwind' },
      })
    : await page.request.post('/api/v1/auth/login', { data: credentials })
  expect(login.ok()).toBeTruthy()
  const org = (await (await page.request.get('/api/v1/me')).json()).orgs[0].org.id
  const headers = {
    'X-Berth-CSRF': (await page.context().cookies()).find((c) => c.name === 'berth_csrf')!.value,
  }
  const project = await page.request.post(`/api/v1/orgs/${org}/projects`, {
    data: { name: projectName + ' ' + theme },
    headers,
  })
  expect(project.status()).toBe(201)
  const projectId = (await project.json()).project.id
  const projectPath = `/o/${org}/projects/${projectId}`
  await page.addInitScript((t) => {
    if (self !== top) return
    localStorage.setItem('berth_theme', t)
    if (!localStorage.getItem('berth_lang')) localStorage.setItem('berth_lang', 'zh')
  }, theme)
  const shot = async (name: string, matrix = false) => {
    await page.evaluate(() => document.fonts.ready)
    for (const width of matrix ? [360, 767, 768, 769, 1024, 1280, 390, 1440] : [390, 1440]) {
      await page.setViewportSize({
        width,
        height: width === 767 ? 500 : width === 1024 ? 600 : width < 768 ? 844 : 960,
      })
      await page.evaluate(() => {
        window.scrollTo({ top: 0, behavior: 'instant' })
        return new Promise(requestAnimationFrame)
      })
      if (name === 'studio') {
        const workbench = page.getByTestId('artifact-workbench')
        await expect(workbench).toBeVisible()
        const tabs = workbench.getByRole('button', { name: '草稿预览', exact: true })
        const narrow = width <= 769
        if (narrow) {
          await expect(tabs).toBeVisible()
          if (width === 390) {
            await checkTouchTargets(page, 'artifact-workbench')
            await workbench.getByRole('button', { name: '文件', exact: true }).click()
            await expect(page.getByTestId('worker-explorer')).toBeVisible()
            await checkTouchTargets(page, 'artifact-workbench')
            await page.screenshot({
              path: `screenshots/static/${theme}-390-studio-files.png`,
              animations: 'disabled',
            })
            await workbench.getByRole('button', { name: '代码', exact: true }).click()
            await expect(page.getByTestId('worker-code-editor')).toBeVisible()
            await page.screenshot({
              path: `screenshots/static/${theme}-390-studio.png`,
              animations: 'disabled',
            })
          }
          await tabs.click()
        }
        const frame = page.locator('iframe[title="草稿预览"]')
        await expect(frame).toBeVisible()
        await expect
          .poll(async () => (await frame.boundingBox())?.height ?? 0, {
            message: 'Studio preview at ' + width,
          })
          .toBeGreaterThan(210)
        await expect(frame.contentFrame().getByText('Release notes')).toBeVisible()
        if (!narrow) {
          await expect(page.getByTestId('worker-explorer')).toBeVisible()
          await expect(page.getByTestId('worker-code-editor')).toBeVisible()
        }
        if (width < 640) await checkTouchTargets(page, 'artifact-workbench')
        await expect
          .poll(() => workbench.evaluate((el) => Math.abs(el.getBoundingClientRect().bottom - innerHeight)), {
            message: 'Studio height at ' + width,
          })
          .toBeLessThan(40)
      }
      if ((name === 'explore' || name === 'org-explore') && width < 640)
        await checkTouchTargets(page, 'artifact-card')
      await expect
        .poll(() => page.evaluate(() => document.documentElement.scrollWidth - innerWidth), {
          message: name + ' at ' + width,
        })
        .toBeLessThanOrEqual(0)
      if (width === 390 || width === 1440) {
        await page.screenshot({
          path: `screenshots/static/${theme}-${width}-${name}${name === 'studio' && width === 390 ? '-preview' : ''}.png`,
          fullPage: (await page.getByRole('dialog').count()) === 0,
          animations: 'disabled',
        })
      }
    }
  }
  const dialog = page.getByRole('dialog')
  const button = (name: string) => page.getByRole('button', { name, exact: true })
  if (theme === 'dark') await page.emulateMedia({ reducedMotion: 'reduce' })
  return { errors, org, headers, projectId, projectPath, shot, dialog, button }
}

for (const theme of ['light', 'dark'])
  test(`Artifact Studio, compare and remix in ${theme}`, async ({ page }) => {
    const { errors, org, headers, projectId, projectPath, shot, dialog, button } = await fixture(
      page,
      theme,
      'Studio',
    )
    const api = '/api/v1/orgs/' + org
    const res = await page.request.post(api + '/projects/' + projectId + '/services', {
      headers,
      data: {
        kind: 'static',
        name: 'project-brief',
        public: true,
        port: 0,
        source: { type: 'static' },
        static: {
          artifact_kind: 'site',
          title: 'Project brief',
          description: 'Release notes and diagrams',
          tags: ['release', 'team'],
          clean_urls: true,
        },
      },
    })
    expect(res.status(), await res.text()).toBe(201)
    const site = (await res.json()).id
    const url = '/o/' + org + '/services/' + site
    const uploaded = await page.request.post(
      api + '/services/' + site + '/static-upload?source=web&filename=index.html&base_deployment_id=',
      { headers, data: Buffer.from('<h1>Brief</h1>') },
    )
    expect(uploaded.status(), await uploaded.text()).toBe(201)
    const base = (await uploaded.json()).id
    await expect
      .poll(
        async () => (await (await page.request.get(api + '/deployments/' + base)).json()).deployment.status,
      )
      .toBe('live')
    await page.goto(url + '/files')
    const editor = page.getByTestId('worker-code-editor')
    const edit = async (source: string) => {
      await editor.click()
      await page.keyboard.press('ControlOrMeta+a')
      await page.keyboard.insertText(source)
    }
    await expect(editor).toContainText('<h1>Brief</h1>')
    const separator = page.getByRole('separator', { name: '调整预览宽度' })
    await separator.focus()
    const oldWidth = Number(await separator.getAttribute('aria-valuenow'))
    await page.keyboard.press('ArrowLeft')
    await expect(separator).toHaveAttribute('aria-valuenow', String(oldWidth + 10))
    const frame = page.frameLocator('iframe[title="草稿预览"]')
    await expect(frame.getByText('Brief')).toBeVisible()
    await expect(page.locator('iframe[title="草稿预览"]')).toHaveAttribute('sandbox', 'allow-scripts')
    let connections = 0
    await page.route('**/blocked-studio-probe', (route) => {
      connections++
      return route.abort()
    })
    const draft = `<!doctype html>
<html lang="en">
  <head>
    <title>Project brief</title>
    <link rel="stylesheet" href="assets/site.css">
  </head>
  <body>
    <h1>Release notes</h1>
    <p>Preview v2</p>
    <script>
      document.body.dataset.origin = self.origin
      fetch('/blocked-studio-probe').catch(() => {})
      try { parent.document.title }
      catch { document.body.dataset.isolated = 'yes' }
      try { document.cookie }
      catch { document.body.dataset.private = 'yes' }
    </script>
  </body>
</html>`
    await edit(draft)
    await expect(frame.locator('body')).toHaveAttribute('data-origin', 'null')
    await expect(frame.locator('body')).toHaveAttribute('data-isolated', 'yes')
    await expect(frame.locator('body')).toHaveAttribute('data-private', 'yes')
    await edit(`<!doctype html>
<html lang="en">
  <head>
    <meta charset="utf-8">
    <title>Project brief</title>
    <link rel="stylesheet" href="assets/site.css">
  </head>

  <body>
    <header>Northwind / Design</header>
    <main>
      <small>DECEMBER 12, 2026</small>
      <h1>Release notes</h1>
      <p>What changed in the new dashboard.</p>
      <article>
        <h2>Shared views</h2>
        <p>Save your filters and send a view to your team.</p>
      </article>
      <article>
        <h2>Faster exports</h2>
        <p>Download a filtered table in a single click.</p>
      </article>
    </main>
  </body>
</html>`)
    await button('新建文件').click()
    await page.locator('#artifact-path').fill('assets/site.css')
    await dialog.getByRole('button', { name: '新建文件' }).click()
    await edit(`body{font:15px/1.55 system-ui;padding:40px;margin:0}
      header{font-weight:600;margin-bottom:48px}
      small{font-size:11px;letter-spacing:.08em}
      h1{font-size:34px;letter-spacing:-.04em;line-height:1.1;margin:.35em 0}
      h2{font-size:18px;letter-spacing:-.02em;margin:0}
      p,small{color:dimgray}
      p{margin:.4em 0 0}
      article{border-top:1px solid gainsboro;padding-top:20px;margin-top:24px}`)
    await button('格式化').click()
    await expect(editor).toContainText('padding: 40px')
    await expect(frame.locator('body')).toHaveCSS('padding', '40px')
    await page.getByRole('button', { name: /index.html/ }).click()
    await expect(editor).toContainText('Project brief')
    await page.getByRole('radio', { name: '手机' }).click()
    await expect(frame.locator('html')).toHaveJSProperty('clientWidth', 375)
    const previewReady = page.waitForResponse((r) => r.url().endsWith('/_berth/artifact-preview'))
    await button('刷新预览').click()
    await previewReady
    await expect(frame.getByText('Release notes')).toBeVisible()
    await shot('studio', true)
    expect(connections).toBe(0)
    await expect(frame.locator('body')).toHaveCSS('padding', '40px')
    await editor.focus()
    await page.keyboard.press('ControlOrMeta+s')
    await page.locator('#artifact-message').fill('Publish a revised brief')
    const saved = page.waitForResponse(
      (r) => r.url().endsWith('/static-files') && r.request().method() === 'PATCH',
    )
    await dialog.getByRole('button', { name: '发布变更' }).click()
    const patch = await saved
    expect(patch.status(), await patch.text()).toBe(201)
    const published = await patch.json()
    expect(patch.request().postDataJSON()).toMatchObject({
      source: 'web',
      base_deployment_id: base,
      upsert: [{ path: 'index.html' }, { path: 'assets/site.css' }],
    })
    await expect(page.getByText('==> Patch', { exact: false }).first()).toBeVisible()
    await expect(page.getByText('==> Live', { exact: false }).first()).toBeVisible({ timeout: 12000 })
    await button('对比版本').click()
    await expect(page.getByTestId('artifact-diff')).toHaveAttribute('data-layout', 'split')
    await page.getByRole('radio', { name: '统一' }).click()
    await expect(page.getByTestId('artifact-diff')).toHaveAttribute('data-layout', 'unified')
    await page.getByRole('radio', { name: '并排' }).click()
    await shot('diff', true)
    await dialog.getByRole('button', { name: /assets\/site.css/ }).click()
    await expect(page.getByTestId('artifact-diff')).toBeVisible()
    await page.keyboard.press('Escape')
    await page.goto(url + '/deployments')
    await expect(button('对比版本')).toBeVisible()
    await page.goto(projectPath)
    await page.getByRole('link', { name: '静态产物' }).click()
    await expect(page.getByTestId('artifact-card')).toContainText('Project brief')
    await shot('explore', true)
    await page.getByRole('searchbox').fill('nothing here')
    await expect(page.getByTestId('artifact-card')).toHaveCount(0)
    await page.getByRole('searchbox').fill('release')
    await button('创建副本').click()
    await page.locator('#fork-name').fill('brief-remix')
    await dialog.getByRole('button', { name: '创建副本' }).click()
    await expect(page.getByText('==> Live', { exact: false }).first()).toBeVisible({ timeout: 12000 })
    await expect(page.getByText(zh.trigger.fork!, { exact: true }).first()).toBeVisible()
    const sibling = await page.request.post(api + '/projects/' + projectId + '/services', {
      headers,
      data: {
        kind: 'http',
        name: 'brief-api',
        public: false,
        port: 3000,
        source: { type: 'image', image: 'nginx:alpine' },
      },
    })
    expect(sibling.status(), await sibling.text()).toBe(201)
    await page.goto(url + '/settings')
    await page.locator('#artifact-title').fill('Team brief')
    await page.locator('#artifact-tags').fill('Team, TEAM, ux')
    await button('添加代理').click()
    await expect(page.getByRole('combobox', { name: '目标服务' })).toContainText('brief-api')
    await page.getByRole('switch', { name: '移除前缀' }).click()
    const saving = page.waitForResponse(
      (r) => r.url().endsWith('/services/' + site) && r.request().method() === 'PATCH',
    )
    await page
      .getByTestId('settings-save-bar')
      .getByRole('button', { name: zh.common.save, exact: true })
      .click()
    const settings = await saving
    expect(settings.status(), await settings.text()).toBe(200)
    expect((await settings.json()).static).toMatchObject({
      title: 'Team brief',
      tags: ['team', 'ux'],
      proxy_routes: [{ service_id: (await sibling.json()).id, prefix: '/api/', strip_prefix: true }],
    })
    await shot('artifact-settings', true)
    // The fixture panel has no Docker-backed sandbox. Keep project, service,
    // role and deployment reads real and stub only the sandbox transport.
    const sandbox = 'sbx_artifact'
    await page.route(
      (url) => url.pathname.startsWith(api + '/') && url.pathname.includes('/sandboxes/' + sandbox),
      async (route) => {
        const path = new URL(route.request().url()).pathname
        if (path.endsWith('/publish-static')) return route.fulfill({ status: 201, json: published })
        if (path.endsWith('/' + sandbox))
          return route.fulfill({
            json: {
              id: sandbox,
              org_id: org,
              project_id: projectId,
              name: 'studio-workspace',
              image: 'node',
              network_mode: 'isolated',
              runtime_mode: 'runsc',
              status: 'running',
              cpu_milli: 1000,
              memory_mb: 1024,
              disk_mb: 512,
              env: [],
              idle_timeout_seconds: 300,
              created_at: new Date().toISOString(),
              expires_at: new Date(Date.now() + 300000).toISOString(),
            },
          })
        return route.fulfill({ json: { items: [], entries: [], mounts: [] } })
      },
    )
    await page.goto('/o/' + org + '/sandboxes/' + sandbox)
    await button('发布为静态产物').click()
    await page.locator('#publish-path').fill('/home/user/dist')
    await page.locator('#publish-site').click()
    await page.getByRole('option', { name: 'project-brief', exact: true }).click()
    await shot('sandbox-publish', true)
    const request = page.waitForRequest((r) =>
      r.url().endsWith('/projects/' + projectId + '/sandboxes/' + sandbox + '/publish-static'),
    )
    await dialog.getByRole('button', { name: words.publish, exact: true }).click()
    expect((await request).postDataJSON()).toMatchObject({
      project_id: projectId,
      path: '/home/user/dist',
      service_id: site,
    })
    await expect(dialog.getByRole('link', { name: '部署进度与日志' })).toHaveAttribute(
      'href',
      url + '/deployments/' + published.deployment_id,
    )
    await expect(dialog.getByRole('link').first()).toHaveAttribute('href', new URL(published.url).href)
    if (theme === 'light') {
      await page.setViewportSize({ width: 360, height: 844 })
      for (const [lang, title, preview, publish] of [
        ['en', 'Studio', 'Draft preview', 'Publish changes'],
        ['ja', 'スタジオ', '下書きプレビュー', '変更を公開'],
        ['es', 'Estudio', 'Vista del borrador', 'Publicar cambios'],
      ] as const) {
        await page.evaluate((code) => localStorage.setItem('berth_lang', code), lang)
        await page.goto(url + '/files')
        await expect(page.getByRole('radio', { name: title, exact: true })).toHaveAttribute(
          'aria-checked',
          'true',
        )
        await expect(button(publish)).toBeDisabled()
        await button(preview).click()
        await expect(page.frameLocator(`iframe[title="${preview}"]`).getByText('Release notes')).toBeVisible()
        await checkTouchTargets(page, 'artifact-workbench')
        expect(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth)).toBe(0)
      }
    }
    expect(errors).toEqual([])
  })

for (const theme of ['light', 'dark'])
  test(`Artifact discovery, quota and Edge analytics in ${theme}`, async ({ page }) => {
    const { errors, org, headers, projectId, projectPath, shot, dialog, button } = await fixture(
      page,
      theme,
      'Insights',
    )
    const api = '/api/v1/orgs/' + org
    const prefix = '/o/' + org
    const create = async (data: Record<string, unknown>) => {
      const response = await page.request.post(api + '/projects/' + projectId + '/services', {
        headers,
        data,
      })
      expect(response.status(), await response.text()).toBe(201)
      return (await response.json()).id as string
    }
    const http = await create({
      kind: 'http',
      name: 'stats-api',
      source: { type: 'image', image: 'nginx:alpine' },
      public: false,
      port: 3000,
    })
    const base = { kind: 'static', source: { type: 'static' }, public: true, port: 0 }
    const linked = await create({
      ...base,
      name: 'stats-dashboard',
      static: {
        title: 'Metrics',
        artifact_kind: 'data',
        tags: ['release'],
        proxy_routes: [{ prefix: '/stats/', service_id: http }],
      },
    })
    const standalone = await create({
      ...base,
      name: 'studio-notes',
      static: { title: 'Northwind guide', artifact_kind: 'doc', tags: ['docs', 'team'] },
    })
    const uploaded = await page.request.post(api + '/services/' + standalone + '/static-files', {
      headers,
      data: { files: [{ path: 'index.html', content: '<h1>Guide</h1>' }] },
    })
    expect(uploaded.status(), await uploaded.text()).toBe(201)
    const deployment = (await uploaded.json()).id
    await expect
      .poll(
        async () =>
          (await (await page.request.get(api + '/deployments/' + deployment)).json()).deployment.status,
      )
      .toBe('live')
    const byProject = await page.request.get(api + '/artifacts?range=7d&project_id=' + projectId)
    expect(byProject.status(), await byProject.text()).toBe(200)
    const report = await byProject.json()
    expect(report.items.map((r: { id: string }) => r.id).sort()).toEqual([linked, standalone].sort())
    const row = report.items.find((r: { id: string }) => r.id === standalone)
    expect(row.traffic.sparkline).toHaveLength(7)
    expect(row.environments.some((e: { kind: string }) => e.kind === 'production')).toBe(true)

    await page.goto(projectPath)
    const toggle = page.getByTestId('canvas-artifacts')
    const node = (id: string) => page.locator(`[data-canvas-node="${id}"]`)
    await expect(toggle).toHaveAttribute('aria-pressed', 'false')
    await expect(node(standalone)).toHaveCount(0)
    await expect(node('domain:' + standalone)).toHaveCount(0)
    await expect(node(linked)).toBeVisible()
    await expect(node(http)).toBeVisible()
    await shot('canvas-folded', true)
    await toggle.focus()
    await page.keyboard.press('Enter')
    await expect(node(standalone)).toBeVisible()
    await expect(toggle).toHaveAttribute('aria-pressed', 'true')
    await shot('canvas-expanded', true)
    await toggle.click()
    await expect(node(standalone)).toHaveCount(0)
    await expect(node(linked)).toBeVisible()

    await page.goto(prefix)
    await page.getByRole('link', { name: '静态产物', exact: true }).click()
    await expect(page).toHaveURL(prefix + '/artifacts')
    const project = page.getByRole('combobox', { name: '项目', exact: true })
    await project.click()
    await page.getByRole('option', { name: 'Insights ' + theme, exact: true }).click()
    const cards = page.getByTestId('artifact-card')
    await expect(cards).toHaveCount(2)
    const card = cards.filter({ hasText: 'Northwind guide' }).filter({ hasText: 'Insights ' + theme })
    const trend = card.getByRole('img', { name: /每日请求数/ })
    await expect(trend).toBeVisible()
    await expect(trend).toHaveAttribute(
      'aria-label',
      new RegExp(row.traffic.sparkline.map((n: number) => n.toLocaleString('zh-CN')).join(' · ')),
    )
    await expect(card).toContainText('访客人次')
    await expect(card.getByRole('link', { name: '工作台' })).toHaveAttribute(
      'href',
      prefix + '/services/' + standalone + '/files',
    )
    if (!report.evumi_available) await expect(card).not.toContainText('Evumi')
    await shot('org-explore', true)
    await page.getByRole('searchbox').fill('team')
    await expect(cards).toHaveCount(1)
    await page.getByRole('searchbox').fill('absent')
    await expect(cards).toHaveCount(0)
    await shot('org-explore-empty')
    await button('清除筛选').click()
    await expect(card).toBeVisible()
    await card.getByRole('link', { name: 'Northwind guide', exact: true }).click()
    const url = prefix + '/services/' + standalone
    await expect(page).toHaveURL(url)
    await expect(cards).toHaveCount(0)
    const traffic = page.getByTestId('artifact-traffic')
    await expect(traffic.getByRole('img')).toBeVisible()
    await shot('traffic-overview', true)
    const edge = page.waitForResponse(
      (r) => r.url().includes('/' + standalone + '/edge-traffic?') && r.url().includes('range=7d'),
    )
    await traffic.getByRole('link', { name: /Edge/ }).click()
    expect((await edge).status()).toBe(200)
    await expect(page.getByRole('tab', { name: 'Edge', exact: true })).toHaveAttribute(
      'aria-selected',
      'true',
    )
    if (!report.evumi_available) await expect(page.getByRole('tab', { name: 'Evumi' })).toHaveCount(0)
    await shot('traffic-edge', true)
    await page.goto(url + '/settings')
    await expect(page.getByText(/Edge 自动统计/)).toBeVisible()
    if (!report.evumi_available) await expect(page.locator('#static-auto-evumi')).toHaveCount(0)
    await page.goto(prefix + '/settings')
    await expect(page.getByTestId('quota-usage')).toContainText('静态站点')
    await expect(page.locator('#q-max_static_sites')).toHaveValue('0')
    const quota = await (await page.request.get(api + '/quota')).json()
    expect(quota.limits.max_static_sites).toBe(100)
    expect(quota.usage.static_sites).toBeGreaterThanOrEqual(2)
    await expect(page.getByRole('meter', { name: zh.quota.staticSites, exact: true })).toHaveAttribute(
      'aria-valuemax',
      '100',
    )
    await shot('quota-static', true)
    for (const n of [135, 0]) {
      await page.locator('#q-max_static_sites').fill(String(n))
      const changes = page.waitForResponse((r) => r.request().method() === 'PATCH' && r.url().endsWith(api))
      await page
        .locator('form')
        .filter({ has: page.locator('#q-max_static_sites') })
        .getByRole('button', { name: zh.common.save, exact: true })
        .click()
      const saved = await changes
      expect(saved.status(), await saved.text()).toBe(200)
      expect(saved.request().postDataJSON().max_static_sites).toBe(n)
      await expect(page.getByRole('meter', { name: zh.quota.staticSites, exact: true })).toHaveAttribute(
        'aria-valuemax',
        String(n || 100),
      )
    }

    // This panel has no OAuth provider. Only emulate its readiness flag; the
    // list, traffic, permissions, PATCH and subsequent service reads stay real.
    await page.route(
      (u) => u.pathname === api + '/artifacts',
      async (route) => {
        const response = await route.fetch()
        await route.fulfill({ response, json: { ...(await response.json()), evumi_available: true } })
      },
    )
    await page.goto(projectPath)
    await button(zh.nav.addNew).click()
    await page.getByRole('menuitem', { name: zh.staticSite.wizardCardTitle }).click()
    await expect(dialog.getByText(/Edge 自动统计/)).toBeVisible()
    await expect(dialog.locator('#static-auto-evumi')).toHaveAttribute('data-value', 'default')
    await shot('evumi-create', true)
    await page.keyboard.press('Escape')
    await page.goto(url + '/settings')
    const select = page.locator('#static-auto-evumi')
    await expect(select).toHaveAttribute('data-value', 'default')
    await shot('evumi-settings', true)
    for (const [choice, value] of [
      ['不自动接入', false],
      ['始终尝试接入', true],
      ['默认（长期有效或剩余超过 24 小时）', null],
    ] as const) {
      await select.click()
      await page.getByRole('option', { name: choice, exact: true }).click()
      const wait = page.waitForResponse(
        (r) => r.request().method() === 'PATCH' && r.url().endsWith('/services/' + standalone),
      )
      await page
        .getByTestId('settings-save-bar')
        .getByRole('button', { name: zh.common.save, exact: true })
        .click()
      const response = await wait
      expect(response.status(), await response.text()).toBe(200)
      expect(response.request().postDataJSON().static.auto_evumi).toBe(value)
      expect((await response.json()).static.auto_evumi ?? null).toBe(value)
    }
    await page.getByRole('link', { name: '连接 Evumi', exact: true }).click()
    await expect(page).toHaveURL(url + '/analytics?tab=evumi')
    const evumi = page.getByRole('tab', { name: 'Evumi', exact: true })
    await expect(evumi).toHaveAttribute('aria-selected', 'true')
    await expect(page.getByText(zh.settings.saveOk, { exact: true }).first()).toBeHidden({ timeout: 8000 })
    await shot('traffic-evumi', true)
    await evumi.focus()
    await page.keyboard.press('ArrowLeft')
    await expect(page.getByRole('tab', { name: 'Edge', exact: true })).toHaveAttribute(
      'aria-selected',
      'true',
    )
    if (theme === 'light') {
      await page.setViewportSize({ width: 360, height: 844 })
      for (const [lang, auto, label] of [
        ['en', 'Automatic Evumi setup', 'Edge · Last 7 days'],
        ['ja', 'Evumi への自動接続', 'Edge · 直近 7 日間'],
        ['es', 'Conexión automática a Evumi', 'Edge · Últimos 7 días'],
      ] as const) {
        await page.evaluate((code) => localStorage.setItem('berth_lang', code), lang)
        await page.goto(url + '/settings')
        await expect(page.getByRole('combobox', { name: auto, exact: true })).toBeVisible()
        await expect
          .poll(() => page.evaluate(() => document.documentElement.scrollWidth - innerWidth))
          .toBe(0)
        await page.goto(prefix + '/artifacts')
        await expect(card.getByRole('link', { name: label, exact: true })).toBeVisible()
        await checkTouchTargets(page, 'artifact-card')
        await expect
          .poll(() => page.evaluate(() => document.documentElement.scrollWidth - innerWidth))
          .toBe(0)
      }
    }
    expect(errors).toEqual([])
  })
