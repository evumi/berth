import { test, expect } from '@playwright/test'

const org = '/o/org_harbor'
const project = `${org}/projects/prj_shop`
const routes = [
  ['projects', org], ['nodes', `${org}/nodes`], ['updates', `${org}/updates`],
  ['members', `${org}/members`], ['audit', `${org}/audit`],
  ['team-general', `${org}/settings`], ['team-notifications', `${org}/settings/notifications`],
  ['team-backups', `${org}/settings/backups`], ['team-platform', `${org}/settings/platform`],
  ['project', project], ['new-service', `${project}/new?gh=none`],
  ['database', `${project}/database`], ['templates', `${project}/templates`], ['compose', `${project}/compose`],
  ['config', `${project}/config`], ['cron', `${project}/cron?cron=on`], ['kv', `${project}/kv`],
  ['queues', `${project}/queues`], ['storage', `${project}/storage`], ['functions', `${project}/functions?worker=ready`],
  ...['', 'previews', 'config', 'capabilities', 'advanced', 'https', 'api-tokens'].map(name => [`project-settings-${name || 'general'}`, `${project}/settings${name ? `/${name}` : ''}`]),
] as const

for (const theme of ['light', 'dark']) for (const width of [390, 1440]) {
  test(`${theme}-${width} all team and project pages`, async ({ page }, testInfo) => {
    test.setTimeout(240_000)
    await page.setViewportSize({ width, height: 900 })
    await page.addInitScript(theme => { localStorage.setItem('berth_theme', theme); localStorage.setItem('berth_lang', 'zh') }, theme)
    const results: { page: string; path: string; overflow: boolean; errors: string[] }[] = []
    let errors: string[] = []
    page.on('pageerror', error => errors.push(error.message))
    for (const [name, path] of routes) {
      errors = []
      await page.goto(path)
      await expect(page.getByRole('main')).toBeVisible()
      await page.evaluate(() => document.fonts.ready)
      await page.waitForTimeout(600)
      results.push({ page: name, path: page.url(), overflow: await page.evaluate(() => document.documentElement.scrollWidth > innerWidth), errors: [...errors] })
      await page.screenshot({ path: testInfo.outputPath(`${name}.png`), fullPage: true, animations: 'disabled' })
    }
    await testInfo.attach('route-review', { body: JSON.stringify(results, null, 2), contentType: 'application/json' })
    expect(results.filter(result => result.overflow || result.errors.length)).toEqual([])
  })
}
