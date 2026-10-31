import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'
import { en } from '../src/i18n/en'

const project = '/o/org_harbor/projects/prj_shop/settings/https?mock=in&https=failed'
const platform = '/o/org_harbor/settings/platform?mock=in&https=failed&section=certificates'

async function retryStatus(page: Page, org: string, project: string, id: string) {
  return page.evaluate(async ({ org, project, id }) => {
    const path = '/src/lib/api.ts'
    const { api } = await import(/* @vite-ignore */ path)
    try { await api.retryProjectCertificate(org, project, id); return 200 } catch (e) { return (e as { status: number }).status }
  }, { org, project, id })
}

for (const [scope, lang, width] of [['project', 'zh', 1440], ['project', 'en', 390], ['platform', 'en', 1440], ['platform', 'zh', 390]] as const) {
  test(`certificate retry ${scope} ${lang} ${width}: failed-only, scoped and live status`, async ({ page }, testInfo) => {
    const t = lang === 'zh' ? zh : en
    const isProject = scope === 'project'
    const id = `crt-retry-${isProject ? 'prj_shop' : 'platform'}`
    const errorOnce = isProject && lang === 'en'
    await page.setViewportSize({ width, height: 950 })
    await page.addInitScript(lang => localStorage.setItem('berth_lang', lang), lang)
    await page.goto((isProject ? project + '&admin=0' : platform) + (errorOnce ? '&httpsretry=error-once' : ''))
    const control = page.getByTestId('certificate-retry')
    const select = control.getByRole('combobox', { name: t.projectHTTPS.retryFailed, exact: true })
    const retry = control.getByRole('button', { name: t.projectHTTPS.retry, exact: true })
    await expect(select).toHaveAttribute('data-value', id)
    await select.click()
    await expect(page.getByRole('listbox').getByRole('option')).toHaveCount(1)
    await page.keyboard.press('Escape')
    await expect(control).toContainText('DNS provider rejected the previous request.')
    if (width > 1000) {
      const a = await select.boundingBox(), b = await retry.boundingBox()
      expect(Math.abs((a!.y + a!.height / 2) - (b!.y + b!.height / 2))).toBeLessThanOrEqual(2)
    }
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    await control.screenshot({ path: testInfo.outputPath('retry-control.png') })
    // Neither another project nor the other provider scope is reachable through this scope.
    expect(await retryStatus(page, isProject ? 'org_harbor' : '', isProject ? 'prj_shop' : '', isProject ? 'crt-retry-platform' : 'crt-retry-prj_shop')).toBe(404)
    if (isProject) expect(await retryStatus(page, 'org_harbor', 'prj_shop', 'crt-retry-prj_blog')).toBe(404)
    await retry.click()
    if (errorOnce) {
      await expect(control).toContainText(t.errors.unavailable)
      await expect(select).toHaveAttribute('data-value', id)
      await retry.click()
    }
    await expect(select).toHaveCount(0)
    await expect(control.getByRole('status')).toContainText(t.certStatus.issued, { timeout: 18000 })
    if (!isProject) {
      const row = page.getByTestId(`certificate-record-${id}`)
      await expect(row.getByRole('status')).toHaveText(t.certStatus.issued)
      await expect(page.getByTestId('certificate-records').getByRole('button', { name: t.projectHTTPS.retry, exact: true })).toHaveCount(0)
    }
    const writes = await page.evaluate(() => (window as unknown as { __berthMock: { requests: { method: string; path: string }[] } }).__berthMock.requests.filter(r => r.method === 'POST'))
    // The project settings page retries through the org-level endpoint directly (the DNS provider
    // and certificate list are organization-scoped); only the deprecated per-project alias, used
    // above for the cross-project/cross-scope isolation checks, still lives under /projects/{id}.
    const path = `${isProject ? '/orgs/org_harbor' : '/platform'}/https/certificates/${id}/retry`
    expect(writes.filter(r => r.path === path)).toHaveLength(errorOnce ? 2 : 1)
    expect(writes.some(r => r.path.endsWith('/https/certificates'))).toBe(false)
  })
}

for (const role of ['member', 'viewer']) {
  test(`certificate retry ${role}: no controls and explicit requests denied`, async ({ page }) => {
    await page.goto(project + `&admin=0&role=${role}`)
    await expect(page.getByTestId('certificate-retry')).toHaveCount(0)
    expect(await retryStatus(page, 'org_harbor', 'prj_shop', 'crt-retry-prj_shop')).toBe(403)
    expect(await retryStatus(page, '', '', 'crt-retry-platform')).toBe(403)
    await page.goto(platform)
    await expect(page.getByTestId('certificate-retry')).toHaveCount(0)
  })
}
