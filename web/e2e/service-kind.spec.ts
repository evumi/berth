import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'

const ORG = '/o/org_harbor'

function lastBody(page: Page, method: string, suffix: string) {
  return page.evaluate(([m, s]) => {
    const rs = (window as unknown as { __berthMock: { requests: { method: string; path: string; body: any }[] } }).__berthMock.requests
    return rs.filter((r) => r.method === m && r.path.endsWith(s)).at(-1)?.body
  }, [method, suffix] as const)
}

test('new background service hides HTTP-only fields and sends its liveness argv', async ({ page }) => {
  await page.goto(`${ORG}/projects/prj_shop/new?gh=none`)
  await page.getByLabel('仓库地址').fill('https://github.com/harbor/queue-consumer')
  await page.getByRole('button', { name: '下一步' }).click()
  await page.getByRole('button', { name: '下一步' }).click()
  await page.getByRole('button', { name: /高级设置/ }).click()
  await expect(page.getByLabel(zh.wizard.port, { exact: true })).toBeVisible()
  await page.getByRole('radio', { name: new RegExp(zh.serviceKind.kinds.background.name) }).click()
  await expect(page.getByLabel(zh.wizard.port, { exact: true })).toHaveCount(0)
  await expect(page.getByLabel(zh.wizard.healthPath, { exact: true })).toHaveCount(0)
  await expect(page.getByRole('switch', { name: zh.wizard.public })).toHaveCount(0)
  const cmd = page.getByRole('group', { name: zh.serviceKind.healthCommand })
  await cmd.getByRole('button', { name: zh.wizard.commandAddArg }).click()
  await cmd.getByRole('textbox', { name: zh.wizard.commandArg(1) }).fill('/app/check')
  await cmd.getByRole('button', { name: zh.wizard.commandAddArg }).click()
  await cmd.getByRole('textbox', { name: zh.wizard.commandArg(2) }).fill('--queue jobs')
  await page.getByRole('button', { name: '只创建，先不部署' }).click()
  await expect.poll(() => lastBody(page, 'POST', '/projects/prj_shop/services')).toMatchObject({
    kind: 'background', port: 0, public: false, health: { command: ['/app/check', '--queue jobs'] },
  })
})

test('settings switch a service to gRPC with a health service name', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_api/settings?tab=deploy`)
  await expect(page.getByLabel(zh.wizard.healthPath, { exact: true })).toBeVisible()
  await page.getByRole('radio', { name: new RegExp(zh.serviceKind.kinds.grpc.name) }).click()
  await expect(page.getByLabel(zh.wizard.healthPath, { exact: true })).toHaveCount(0)
  const grpcService = page.getByLabel(zh.serviceKind.grpcService, { exact: true })
  await grpcService.fill('shop.v1.Orders')
  await page.getByTestId('settings-save-bar').getByRole('button', { name: zh.common.save, exact: true }).click()
  await expect.poll(() => lastBody(page, 'PATCH', '/services/svc_api')).toMatchObject({
    kind: 'grpc', port: 8080, health: { path: '', grpc_service: 'shop.v1.Orders', command: [] },
  })
})

test('settings: a background service keeps its argv as typed and has no port under networking', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_worker/settings?tab=deploy`)
  await page.getByRole('radio', { name: new RegExp(zh.serviceKind.kinds.background.name) }).click()
  await expect(page.getByText(zh.serviceKind.kindChangeNote)).toBeVisible()
  const cmd = page.getByRole('group', { name: zh.serviceKind.healthCommand })
  await cmd.getByRole('button', { name: zh.wizard.commandAddArg }).click()
  await cmd.getByRole('textbox', { name: zh.wizard.commandArg(1) }).fill('/app/check')
  await cmd.getByRole('button', { name: zh.wizard.commandAddArg }).click()
  await cmd.getByRole('textbox', { name: zh.wizard.commandArg(2) }).fill(' a b ')
  await page.getByTestId('settings-save-bar').getByRole('button', { name: zh.common.save, exact: true }).click()
  await expect.poll(() => lastBody(page, 'PATCH', '/services/svc_worker')).toMatchObject({
    kind: 'background', port: 0, public: false, health: { path: '', grpc_service: '', command: ['/app/check', ' a b '] },
  })
  await page.getByRole('tab', { name: zh.settings.tabs.networking }).click()
  await expect(page.getByText(zh.serviceKind.backgroundNote)).toBeVisible()
  await expect(page.locator('#s-port')).toHaveCount(0)
})
