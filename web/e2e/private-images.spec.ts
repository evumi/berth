import { expect, test, type Page } from '@playwright/test'
import { en } from '../src/i18n/en'
import { zh } from '../src/i18n/zh'

// Private ghcr.io images: the wizard's early warning, the credentials page's how-to and the
// deployment page's link for a pull the registry refused. GHCR_SHOTS=<dir> also saves screenshots
// (GHCR_LANG=en for English).
const LANG = process.env.GHCR_LANG === 'en' ? 'en' : 'zh'
const T = LANG === 'en' ? en : zh
const SHOTS = process.env.GHCR_SHOTS
const ORG = '/o/org_harbor'
const NEW = `${ORG}/projects/prj_shop/new`

async function open(page: Page, url: string) {
  await page.addInitScript((l) => localStorage.setItem('berth_lang', l), LANG)
  await page.goto(url)
}

async function shot(page: Page, name: string) {
  if (!SHOTS) return
  await page.setViewportSize({ width: 1280, height: 1100 })
  await page.waitForTimeout(500) // dialogs and reveals finish their fade
  await page.screenshot({ path: `${SHOTS}/ghcr-${name}.png` })
}

type MockReq = { method: string; path: string; body: { image?: string } }
const checks = (page: Page) =>
  page.evaluate(() => (window as unknown as { __berthMock: { requests: MockReq[] } }).__berthMock.requests.filter((r) => r.method === 'POST' && /\/registry\/check$/.test(r.path)).map((r) => r.body.image))

async function openImageSource(page: Page, role: string) {
  await open(page, `${NEW}?role=${role}`)
  await page.getByRole('radio', { name: new RegExp(T.wizard.sourceImage) }).click()
  return page.getByLabel(T.wizard.image, { exact: true })
}

test('a private ghcr.io image warns under the image field, once the person stops typing', async ({ page }) => {
  const image = await openImageSource(page, 'owner')
  // Typing key by key sends one check, not one per character.
  await image.pressSequentially('ghcr.io/harbor/private-app:1', { delay: 15 })
  const hint = page.getByTestId('registry-hint')
  await expect(hint).toHaveText(T.registryHelp.privateBody('ghcr.io'))
  expect(await checks(page)).toEqual(['ghcr.io/harbor/private-app:1'])
  await expect(page.getByTestId('registry-hint-link')).toHaveAttribute('href', `${ORG}/settings/registry-credentials`)
  await expect(page.getByRole('link', { name: T.registryHelp.ghcrCreateToken })).toHaveAttribute('href', /github\.com\/settings\/tokens\/new\?scopes=read:packages/)
  await shot(page, 'wizard-private-ghcr')

  // The form is never blocked: the step goes on.
  await page.getByLabel(T.wizard.serviceName).fill('private-app')
  await page.getByRole('button', { name: T.common.next }).click()
  await expect(page.getByText(T.wizard.stepOf(2, 3))).toBeVisible()
})

test('a public image, an official image and an unreachable registry show no warning', async ({ page }) => {
  const image = await openImageSource(page, 'owner')
  await image.fill('ghcr.io/harbor/public-app:1')
  await expect.poll(() => checks(page)).toEqual(['ghcr.io/harbor/public-app:1'])
  await expect(page.getByTestId('registry-hint')).toHaveCount(0)
  await image.fill('registry.example.com/unreachable/app:1')
  await expect.poll(async () => (await checks(page)).length).toBe(2)
  await expect(page.getByTestId('registry-hint')).toHaveCount(0)
  await image.fill('nginx:1.27') // Docker Hub official images are never asked about
  await page.waitForTimeout(900)
  expect(await checks(page)).toHaveLength(2)
})

test('another private host gets the warning without the ghcr.io how-to, and a stale answer is dropped', async ({ page }) => {
  const image = await openImageSource(page, 'owner')
  await image.fill('registry.example.com/team/private-api:2')
  await expect(page.getByTestId('registry-hint')).toHaveText(T.registryHelp.privateBody('registry.example.com'))
  await expect(page.getByRole('link', { name: T.registryHelp.ghcrCreateToken })).toHaveCount(0)
  // The answer is kept while typing but never shown for another registry.
  await image.fill('ghcr.io/harbor/')
  await expect(page.getByTestId('registry-hint')).toHaveCount(0)
})

test('a member is told to ask an owner', async ({ page }) => {
  const image = await openImageSource(page, 'member')
  await image.fill('ghcr.io/harbor/private-app:1')
  await expect(page.getByTestId('registry-hint')).toBeVisible()
  await expect(page.getByText(T.registryHelp.ownerOnly)).toBeVisible()
  await expect(page.getByTestId('registry-hint-link')).toHaveCount(0)
})

test('an owner with a credential for the registry picks it instead of seeing a warning', async ({ page }) => {
  await open(page, `${ORG}/settings/registry-credentials?role=owner`)
  await page.getByRole('button', { name: T.remoteBuild.add }).first().click()
  // Typing ghcr.io shows the how-to with GitHub's token page.
  await page.getByLabel(T.remoteBuild.server, { exact: true }).fill('ghcr.io')
  const howTo = page.getByRole('dialog').getByText(T.registryHelp.ghcrHowTo)
  await expect(howTo).toBeVisible()
  await expect(page.getByRole('dialog').getByRole('link', { name: T.registryHelp.ghcrCreateToken })).toHaveAttribute('href', 'https://github.com/settings/tokens/new?scopes=read:packages&description=Berth')
  await page.getByLabel(T.remoteBuild.name, { exact: true }).fill('GitHub packages')
  await page.getByLabel(T.remoteBuild.username, { exact: true }).fill('octocat')
  await page.getByLabel(T.remoteBuild.password, { exact: true }).fill('ghp_exampletoken1234')
  await shot(page, 'credentials-ghcr')
  await page.getByRole('button', { name: T.common.save }).click()
  await expect(page.getByTestId('registry-credential')).toHaveCount(1)
  // Another server shows the plain hint again.
  await page.getByRole('button', { name: T.remoteBuild.add }).first().click()
  await page.getByLabel(T.remoteBuild.server, { exact: true }).fill('registry.example.com')
  await expect(page.getByRole('dialog').getByText(T.registryHelp.ghcrHowTo)).toHaveCount(0)
  await page.getByRole('button', { name: T.common.cancel }).click()

  // In-app navigation keeps the mock backend (a reload would forget the credential).
  await page.evaluate((url) => { window.history.pushState({}, '', url); window.dispatchEvent(new PopStateEvent('popstate')) }, NEW)
  await page.getByRole('radio', { name: new RegExp(T.wizard.sourceImage) }).click()
  await page.getByLabel(T.wizard.image, { exact: true }).fill('ghcr.io/harbor/private-app:1')
  const picker = page.getByLabel(T.registryHelp.credentialLabel)
  await expect(picker).toHaveAttribute('data-value', /^rcr_/)
  await expect(page.getByTestId('registry-hint')).toHaveCount(0)
  await shot(page, 'wizard-credential-picked')
  await page.getByLabel(T.wizard.serviceName).fill('private-app')
  for (let i = 0; i < 2; i++) await page.getByRole('button', { name: T.common.next }).click()
  await page.getByRole('button', { name: T.wizard.createOnly }).click()
  await expect.poll(async () => page.evaluate(() => (window as unknown as { __berthMock: { requests: { method: string; path: string; body: any }[] } }).__berthMock.requests
    .find((r) => r.method === 'POST' && /\/projects\/[^/]+\/services$/.test(r.path))?.body.source)).toMatchObject({ type: 'image', image: 'ghcr.io/harbor/private-app:1', registry_credential_id: expect.stringMatching(/^rcr_/) })
})

test('a pull the registry refused links to the registry credentials', async ({ page }) => {
  await open(page, `${ORG}/services/svc_blog/deployments?role=owner`)
  await page.locator('a[href*="/deployments/dep_"]').last().click() // the oldest, a failed pull
  await expect(page.getByRole('alert').getByText(/the registry ghcr\.io refused access/)).toBeVisible()
  const help = page.getByTestId('registry-pull-help')
  await expect(help.getByRole('link', { name: T.registryHelp.pullFailedAction })).toHaveAttribute('href', `${ORG}/settings/registry-credentials`)
  await shot(page, 'deployment-error')
})

test('a member sees the same error without a link they cannot use', async ({ page }) => {
  await open(page, `${ORG}/services/svc_blog/deployments?role=member`)
  await page.locator('a[href*="/deployments/dep_"]').last().click()
  await expect(page.getByRole('alert').getByText(/the registry ghcr\.io refused access/)).toBeVisible()
  const help = page.getByTestId('registry-pull-help')
  await expect(help).toHaveText(T.registryHelp.pullFailedOwner)
  await expect(help.getByRole('link')).toHaveCount(0)
})
