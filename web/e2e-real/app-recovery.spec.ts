import { test, expect, type Page } from '@playwright/test'
import type { Me, Org, OrgQuota, UpdateStatus } from '../src/lib/types'

// Use playwright.real.config.ts after a normal (not VITE_MOCK) production build.
// The real Go devserver serves hashed chunks and the panel's CSP. API fixtures live in the
// test process so their state survives document reloads, as it does during a real upgrade.
const ORG = '/o/org_recovery'
const SETTINGS = `${ORG}/settings`
const SETTINGS_CHUNK = /\/assets\/o\._org\.settings\.index-[^/?]+\.js(?:\?.*)?$/
const ASSET_ERROR = 'Page resources could not be loaded. Reload the page to try again.'
const AT = '2026-10-27T00:00:00Z'

const org: Org = {
  id: 'org_recovery', slug: 'recovery', name: 'Recovery test', created_at: AT,
  max_services: 0, max_memory_mb: 0, max_cpu_milli: 0, max_previews: 0, max_public_ports: 0,
  max_sandboxes: 0, max_sandbox_cpu_milli: 0, max_sandbox_memory_mb: 0,
  terminal_for_members: false,
}
const me: Me = {
  user: { id: 'usr_recovery', name: 'Recovery admin', email: 'recovery@example.com', created_at: AT },
  orgs: [{ org, role: 'owner' }], platform_admin: true,
  base_domain: 'preview.example.com', public_ip: '203.0.113.10',
}
const limits = {
  max_services: 50, max_previews: 10, max_public_ports: 5,
  max_sandboxes: 10, max_sandbox_cpu_milli: 8000, max_sandbox_memory_mb: 8192,
  max_cpu_milli: 1800, max_memory_mb: 3600,
}
const quota: OrgQuota = {
  cpu_accounting: 'requests', limits, defaults: limits,
  usage: { services: 0, previews: 0, cpu_request_milli: 0, cpu_milli: 0, memory_mb: 0 },
  capacity: {
    at: AT, hardware: { cpu_milli: 2000, memory_mb: 4000 },
    reserved: { cpu_milli: 200, memory_mb: 400 },
    allocatable: { cpu_milli: 1800, memory_mb: 3600 },
    eligible_nodes: 1, unknown_nodes: 0, reserve_percent: 10,
  },
}

function updateStatus(): UpdateStatus {
  return {
    current: 'v0.0.7', latest: 'v0.0.8', dev: false, available: true, publishing: false,
    signed: true, notes: '', checked_at: AT, restart: 'systemd', nodes: [],
    upgrade: { state: 'idle' }, last_result: null,
    settings: {
      release_base_url: 'https://releases.evumi.dev/berth', auto_upgrade: false, window_start: '03:00', window_end: '05:00',
      prerelease: false,
    },
  }
}

async function fixture(page: Page) {
  const state = { updates: updateStatus(), orgFails: false, updateRequests: 0, orgRequests: 0 }
  const documents: string[] = []
  page.on('request', (request) => {
    if (request.isNavigationRequest() && request.frame() === page.mainFrame()) documents.push(request.url())
  })
  await page.addInitScript(() => {
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth_lang', 'en')
  })
  await page.route('**/api/v1/**', async (route) => {
    const path = new URL(route.request().url()).pathname.replace('/api/v1', '')
    let body: unknown
    switch (path) {
      case '/me': body = me; break
      case '/orgs/org_recovery':
        state.orgRequests++
        if (state.orgFails) {
          await route.fulfill({ status: 500, json: { error: { code: 'internal', message: 'Temporary API failure' } } })
          return
        }
        body = org
        break
      case '/orgs/org_recovery/quota': body = quota; break
      case '/orgs/org_recovery/projects':
      case '/nodes': body = { items: [], next: '' }; break
      case '/github/app': body = { configured: false, can_create: false, source: '' }; break
      case '/updates':
        state.updateRequests++
        body = state.updates
        break
      case '/updates/github-installations': body = { configured: false, org_id: org.id, items: [] }; break
      default:
        await route.fulfill({ status: 404, json: { error: { code: 'not_found', message: `No fixture for ${path}` } } })
        return
    }
    await route.fulfill({ json: body })
  })
  return { state, documents }
}

async function missingChunk(page: Page, shouldFail: () => boolean) {
  const requests: string[] = []
  await page.route(SETTINGS_CHUNK, async (route) => {
    requests.push(route.request().url())
    if (shouldFail()) {
      await route.fulfill({ status: 404, contentType: 'text/plain', headers: { 'Cache-Control': 'no-store' }, body: 'Not found' })
    } else {
      await route.continue()
    }
  })
  return requests
}

test.describe('production app recovery', () => {
  test('a missing lazy chunk reloads the document once and preserves path, query and fragment', async ({ page }) => {
    const { documents } = await fixture(page)
    let first = true
    const chunks = await missingChunk(page, () => {
      const fail = first
      first = false
      return fail
    })
    const target = `${SETTINGS}?returnTo=%2Fo%2Forg_recovery%3Ftab%3Dservices#quota`
    await page.goto(target)
    await expect(page.getByRole('textbox', { name: 'Team name', exact: true })).toHaveValue(org.name)
    await expect.poll(() => documents.length).toBe(2)
    expect(chunks).toHaveLength(2)
    expect(new URL(page.url()).pathname + new URL(page.url()).search + new URL(page.url()).hash).toBe(target)
    expect(documents[0]).toBe(documents[1])
    await expect(page.getByText(ASSET_ERROR, { exact: true })).toHaveCount(0)
  })

  test('persistent missing chunks stop after one automatic reload and offer a full manual reload', async ({ page }) => {
    const { documents } = await fixture(page)
    let fail = true
    const chunks = await missingChunk(page, () => fail)
    await page.goto(`${SETTINGS}?source=upgrade#quota`)
    await expect(page.getByText(ASSET_ERROR, { exact: true })).toBeVisible()
    await expect.poll(() => documents.length).toBe(2)
    // Leave enough time for a second error boundary effect or pending import rejection.
    await page.waitForTimeout(1_200)
    expect(documents).toHaveLength(2)
    expect(chunks).toHaveLength(2)
    fail = false
    await page.getByRole('button', { name: /^(Try again|Reload)$/ }).click()
    await expect(page.getByRole('textbox', { name: 'Team name', exact: true })).toHaveValue(org.name)
    expect(documents).toHaveLength(3)
    expect(new URL(page.url()).search + new URL(page.url()).hash).toBe('?source=upgrade#quota')
  })

  test('a failed hover preload keeps the current form; navigating then recovers', async ({ page }) => {
    const { documents } = await fixture(page)
    await page.goto(`${ORG}/updates`)
    await expect(page.getByTestId('updates')).toBeVisible()
    await page.locator('#upd-token').fill('unsaved-test-value')
    let fail = true
    const chunks = await missingChunk(page, () => fail)
    const settings = page.getByRole('link', { name: 'Settings', exact: true })
    await settings.hover()
    await expect.poll(() => chunks.length).toBe(1)
    await page.waitForTimeout(400)
    expect(documents).toHaveLength(1)
    await expect(page.locator('#upd-token')).toHaveValue('unsaved-test-value')
    fail = false
    await settings.click()
    await expect(page.getByRole('textbox', { name: 'Team name', exact: true })).toHaveValue(org.name)
    await expect.poll(() => documents.length).toBe(2)
    expect(new URL(page.url()).pathname.replace(/\/$/, '')).toBe(SETTINGS)
  })

  test('blocked session storage leaves a manual reload without an automatic loop', async ({ page }) => {
    const { documents } = await fixture(page)
    await page.addInitScript(() => {
      Object.defineProperty(window, 'sessionStorage', { get() { throw new DOMException('Storage blocked', 'SecurityError') } })
    })
    let fail = true
    await missingChunk(page, () => fail)
    await page.goto(SETTINGS)
    await expect(page.getByText(ASSET_ERROR, { exact: true })).toBeVisible()
    expect(documents).toHaveLength(1)
    fail = false
    await page.getByRole('button', { name: 'Try again', exact: true }).click()
    await expect(page.getByRole('textbox', { name: 'Team name', exact: true })).toHaveValue(org.name)
    expect(documents).toHaveLength(2)
  })

  test('a regular API error stays in the route boundary and retry does not reload the document', async ({ page }) => {
    const { state, documents } = await fixture(page)
    state.orgFails = true
    await page.goto(SETTINGS)
    await expect(page.getByRole('alert')).toBeVisible()
    await expect(page.getByText(ASSET_ERROR, { exact: true })).toHaveCount(0)
    expect(documents).toHaveLength(1)
    expect(state.orgRequests).toBeGreaterThan(0)
    state.orgFails = false
    await page.getByRole('alert').getByRole('button', { name: 'Try again', exact: true }).click()
    await expect(page.getByRole('textbox', { name: 'Team name', exact: true })).toHaveValue(org.name)
    expect(documents).toHaveLength(1)
  })

  test('a changed running version reloads after restart, then keeps polling without a reload loop', async ({ page }) => {
    const { state, documents } = await fixture(page)
    state.updates.upgrade = { state: 'restarting', target: 'v0.0.8', started_at: AT }
    const target = `${ORG}/updates?source=panel#progress`
    await page.goto(target)
    await expect(page.getByTestId('updates')).toBeVisible()
    await expect(page.getByText('v0.0.7', { exact: true })).toBeVisible()
    expect(documents).toHaveLength(1)
    // A transient download failure earlier in this tab must not block a subsequent upgrade.
    await page.evaluate(() => {
      sessionStorage.setItem('berth_app_reload', document.querySelector<HTMLScriptElement>('script[type="module"][src]')!.src)
    })
    state.updates = {
      ...state.updates, current: 'v0.0.8', available: false,
      upgrade: { state: 'agents', target: 'v0.0.8', started_at: AT, agents: { total: 1, done: 0, failed: 0 } },
    }
    await expect.poll(() => documents.length, { timeout: 10_000 }).toBe(2)
    await expect(page.getByTestId('updates')).toBeVisible()
    await expect(page.getByText('v0.0.7', { exact: true })).toHaveCount(0)
    await expect(page.getByText('v0.0.8', { exact: true }).first()).toBeVisible()
    const requestsAfterReload = state.updateRequests
    // Two fresh polls prove that the successful upgrade did not disable normal status updates.
    await expect.poll(() => state.updateRequests, { timeout: 10_000 }).toBeGreaterThanOrEqual(requestsAfterReload + 2)
    expect(documents).toHaveLength(2)
    expect(new URL(page.url()).pathname + new URL(page.url()).search + new URL(page.url()).hash).toBe(target)
  })
})
