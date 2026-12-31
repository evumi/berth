import { test, expect } from '@playwright/test'
import { en } from '../src/i18n/en'
import { zh } from '../src/i18n/zh'

// Control plane over the mesh: each node shows the path its live control stream uses, the
// address the panel saw and the last switch failure; the panel endpoints card says where the
// control plane's mesh address is.
for (const lang of ['en', 'zh'] as const) {
  test(`${lang}: node page shows the control path`, async ({ page }) => {
    const t = lang === 'zh' ? zh : en
    await page.addInitScript((l) => localStorage.setItem('berth_lang', l), lang)
    await page.goto('/o/org_harbor/nodes')
    // The address block renders twice (compact facts and the address column).
    const mesh = page.getByTestId('node-control-node_tokyo2').first()
    await expect(mesh).toContainText(t.nodes.control.mesh)
    await expect(mesh).toContainText('100.64.0.2:40112')
    const pub = page.getByTestId('node-control-node_home').first()
    await expect(pub).toContainText(t.nodes.control.public)
    await expect(pub).toContainText('203.0.113.77:60214')
    const warn = pub.getByLabel(new RegExp(`^${t.nodes.control.switchError}`))
    await expect(warn).toHaveAttribute('aria-label', /timed out/)
    // An offline node has no live stream, so no control row.
    await expect(page.getByTestId('node-control-node_sg1')).toHaveCount(0)
    // The panel's own mesh address lives on the panel tab.
    await page.getByRole('link', { name: t.nodes.tabs.panel, exact: true }).click()
    const card = page.getByTestId('mesh-control')
    await expect(card).toContainText(t.nodes.panel.meshTitle)
    await expect(card).toContainText('100.64.0.1:7001')
  })
}
