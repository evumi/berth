import { expect, test, type Page } from '@playwright/test'

// Two-factor sign-in against the mock backend (src/mock/two-factor.ts): setup in Account →
// Security, the second step of sign-in, and the platform admin's reset. Also takes the
// screenshots the design review compares with the sibling account pages.

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => { localStorage.setItem('berth_lang', 'en'); localStorage.setItem('berth_theme', 'light') })
})

const security = '/o/org_harbor/account?tab=security&mock=in&stepup=fresh'
const card = (page: Page) => page.getByTestId('security-two-factor')
// Dialogs and the login step fade in; shoot once they have settled.
const shot = async (page: Page, name: string, fullPage = false) => {
  await page.waitForTimeout(600)
  await page.screenshot({ path: `screenshots/${name}.png`, fullPage })
}

test('turn on: QR and key, wrong code, recovery codes shown once, then the card shows it is on', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 1100 })
  await page.goto(security)
  await expect(card(page)).toBeVisible()
  await expect(card(page).getByText('After your password, ask for a 6-digit code')).toBeVisible()
  await shot(page, 'two-factor-settings-off', true)

  await card(page).getByRole('button', { name: 'Turn on' }).click()
  const dialog = page.getByRole('dialog', { name: 'Set up an authenticator app' })
  await expect(dialog.getByRole('img', { name: 'QR code for the authenticator app' })).toBeVisible()
  await expect(dialog.getByTestId('totp-secret')).toHaveText(/^([A-Z2-7]{4} ){7}[A-Z2-7]{4}$/)
  await shot(page, 'two-factor-enable')

  const code = dialog.getByLabel('6-digit code')
  await expect(dialog.getByRole('button', { name: 'Verify and turn on' })).toBeDisabled()
  await code.fill('000000')
  await dialog.getByRole('button', { name: 'Verify and turn on' }).click()
  await expect(dialog.getByText('That code is not right')).toBeVisible()
  await code.fill('123 456')
  await expect(code).toHaveValue('123456')
  await dialog.getByRole('button', { name: 'Verify and turn on' }).click()

  const codes = page.getByRole('dialog', { name: 'Save your recovery codes' })
  await expect(codes.getByRole('listitem')).toHaveCount(10)
  await expect(codes.getByRole('listitem').first()).toHaveText(/^[0-9a-z]{6}-[0-9a-z]{6}$/)
  // Not dismissible until the codes are acknowledged.
  await page.keyboard.press('Escape')
  await expect(codes).toBeVisible()
  await expect(codes.getByRole('button', { name: 'Done' })).toBeDisabled()
  await shot(page, 'two-factor-recovery-codes')
  const download = page.waitForEvent('download')
  await codes.getByRole('button', { name: 'Download' }).click()
  expect((await download).suggestedFilename()).toBe('berth-recovery-codes.txt')
  await codes.getByLabel('I saved these codes somewhere safe').check()
  await codes.getByRole('button', { name: 'Done' }).click()

  await expect(card(page).getByText(/^On since/)).toBeVisible()
  await expect(card(page).getByTestId('recovery-row')).toContainText('10 left')
  await expect(card(page).getByRole('button', { name: 'Turn off' })).toBeVisible()
})

test('manage: low recovery codes warn, regenerate shows new codes, turn off needs a code', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 1100 })
  await page.goto(`${security}&twofactor=on&recovery=low`)
  await expect(card(page).getByTestId('recovery-row')).toContainText('2 left')
  await expect(card(page).getByText('Only 2 recovery codes left')).toBeVisible()
  await shot(page, 'two-factor-settings-on', true)

  await card(page).getByRole('button', { name: 'Regenerate' }).click()
  const regen = page.getByRole('dialog', { name: 'Generate new recovery codes?' })
  await regen.getByLabel('6-digit code').fill('111111')
  await regen.getByRole('button', { name: 'Regenerate' }).click()
  await expect(page.getByRole('dialog', { name: 'Save your recovery codes' }).getByRole('listitem')).toHaveCount(10)
  await page.getByLabel('I saved these codes somewhere safe').check()
  await page.getByRole('button', { name: 'Done' }).click()
  await expect(card(page).getByTestId('recovery-row')).toContainText('10 left')

  await card(page).getByRole('button', { name: 'Turn off' }).click()
  const off = page.getByRole('dialog', { name: 'Turn off two-factor authentication?' })
  await off.getByLabel('6-digit code').fill('000000')
  await off.getByRole('button', { name: 'Turn off' }).click()
  await expect(off.getByText('That code is wrong or has expired')).toBeVisible()
  await off.getByRole('button', { name: 'Use a recovery code' }).click()
  await expect(off.getByLabel('Recovery code')).toBeVisible()
  await off.getByRole('button', { name: 'Use an app code' }).click()
  await off.getByLabel('6-digit code').fill('222222')
  await off.getByRole('button', { name: 'Turn off' }).click()
  await expect(card(page).getByRole('button', { name: 'Turn on' })).toBeVisible()
})

test('a stale session is asked to confirm before setup starts', async ({ page }) => {
  await page.goto('/o/org_harbor/account?tab=security&mock=in')
  await card(page).getByRole('button', { name: 'Turn on' }).click()
  const confirm = page.getByRole('dialog', { name: 'Confirm it’s you' })
  await confirm.getByLabel('Password').fill('berth1234')
  await confirm.getByRole('button', { name: 'Confirm' }).click()
  await expect(page.getByRole('dialog', { name: 'Set up an authenticator app' }).getByRole('img', { name: 'QR code for the authenticator app' })).toBeVisible()
})

test('sign-in: the password only starts it, the code finishes it, a recovery code works too', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 900 })
  await page.goto('/login?mock=loggedout&twofactor=on&emailcode=off&passkeys=off&ssomode=none')
  await expect(page.getByRole('heading', { name: 'Sign in to Berth' })).toBeVisible()
  await shot(page, 'login-first-step-for-comparison')
  await page.getByLabel('Email').fill('lin@harbor.dev')
  await page.getByLabel('Password').fill('berth1234')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page.getByRole('heading', { name: 'Two-step verification' })).toBeVisible()
  await expect(page).toHaveURL(/\/login/)
  await shot(page, 'two-factor-login')

  const code = page.getByLabel('6-digit code')
  await code.fill('000000')
  await page.getByRole('button', { name: 'Verify' }).click()
  await expect(page.getByRole('alert')).toContainText('wrong or has expired')
  await page.getByRole('button', { name: 'Use a recovery code' }).click()
  await expect(page.getByLabel('Recovery code')).toBeVisible()
  await shot(page, 'two-factor-login-recovery')
  await page.getByRole('button', { name: 'Use an app code' }).click()
  await page.getByLabel('6-digit code').fill('123456')
  await page.getByRole('button', { name: 'Verify' }).click()
  await expect(page).toHaveURL(/\/console|\/o\//)
})

test('sign-in: back to the password step, and an expired challenge starts over', async ({ page }) => {
  await page.goto('/login?mock=loggedout&twofactor=on&emailcode=off&passkeys=off&ssomode=none')
  await page.getByLabel('Email').fill('lin@harbor.dev')
  await page.getByLabel('Password').fill('berth1234')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await page.getByRole('button', { name: 'Back to sign in' }).click()
  await expect(page.getByRole('heading', { name: 'Sign in to Berth' })).toBeVisible()
  await expect(page.getByLabel('Password')).toHaveValue('')

  await page.getByLabel('Password').fill('berth1234')
  await page.getByRole('button', { name: 'Sign in' }).click()
  for (let i = 0; i < 5; i++) {
    await page.getByLabel('6-digit code').fill('000000')
    await page.getByRole('button', { name: 'Verify' }).click()
    if (i < 4) await expect(page.getByRole('alert')).toContainText('wrong or has expired')
    await page.getByLabel('6-digit code').fill('')
  }
  await page.getByLabel('6-digit code').fill('123456')
  await page.getByRole('button', { name: 'Verify' }).click()
  await expect(page.getByText('This sign-in expired. Sign in again.')).toBeVisible()
  await expect(page.getByRole('heading', { name: 'Sign in to Berth' })).toBeVisible()
})

test('platform admins reset another user’s two-factor', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 900 })
  await page.goto('/o/org_harbor/settings/system?section=users&mock=in&stepup=fresh')
  const row = page.getByRole('listitem').filter({ hasText: 'chen@harbor.dev' })
  await expect(row.getByText('Two-factor', { exact: true })).toBeVisible()
  await expect(page.getByRole('listitem').filter({ hasText: 'wu@harbor.dev' }).getByRole('button', { name: 'Reset two-factor' })).toHaveCount(0)
  await shot(page, 'two-factor-admin-users')
  await row.getByRole('button', { name: 'Reset two-factor' }).click()
  const dialog = page.getByRole('alertdialog').or(page.getByRole('dialog'))
  await dialog.getByRole('button', { name: 'Reset two-factor' }).click()
  await expect(row.getByText('Two-factor', { exact: true })).toHaveCount(0)
})

test('phone width and dark theme: no horizontal scroll, dialogs fit', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_theme', 'dark'))
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto(`${security}&twofactor=on`)
  await expect(card(page).getByTestId('recovery-row')).toBeVisible()
  await shot(page, 'two-factor-settings-on-mobile-dark')
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true)
  await card(page).getByRole('button', { name: 'Turn off' }).click()
  await expect(page.getByRole('dialog', { name: 'Turn off two-factor authentication?' })).toBeVisible()
  await shot(page, 'two-factor-disable-mobile-dark')
  await page.keyboard.press('Escape')
  await page.goto('/login?mock=loggedout&twofactor=on&emailcode=off&passkeys=off&ssomode=none')
  await page.getByLabel('Email').fill('lin@harbor.dev')
  await page.getByLabel('Password').fill('berth1234')
  await page.getByRole('button', { name: 'Sign in' }).click()
  await expect(page.getByRole('heading', { name: 'Two-step verification' })).toBeVisible()
  await shot(page, 'two-factor-login-mobile-dark')
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true)
})

test('Chinese copy', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.setViewportSize({ width: 1280, height: 900 })
  await page.goto(`${security}&twofactor=on`)
  await expect(card(page).getByText('两步验证')).toBeVisible()
  await shot(page, 'two-factor-settings-on-zh')
  await card(page).getByRole('button', { name: '关闭' }).click()
  await expect(page.getByRole('dialog', { name: '关闭两步验证？' })).toBeVisible()
  await shot(page, 'two-factor-disable-zh')
})
