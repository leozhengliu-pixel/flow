import { expect } from '@playwright/test'
import { test } from './workspace-fixture'

test.use({ viewport: { width: 375, height: 667 }, deviceScaleFactor: 3, launchOptions: { args: ['--force-device-scale-factor=3'] } })

test('expanded work retains tool targets and shows failed attachments on a phone', async ({ page, workspaceKey }) => {
  const now = new Date().toISOString()
  const parts = ['TST-1', 'TST-2'].map((identifier, index) => ({
    id: `tool-${index}`, type: 'toolCall', status: 'completed',
    toolCall: { id: `call-${index}`, name: 'get_issue', title: 'Read issue', arguments: { id: identifier }, result: { identifier }, status: 'completed' },
  }))
  const session = { id: 'tool-details', slugId: 'tool-details', title: 'Tool details', userId: 'usr_local', location: 'page', favorite: false, issueIds: [], skillIds: [], createdAt: now, updatedAt: now, messages: [
    { id: 'prompt', role: 'user', content: 'Read the two issues', createdAt: now },
    { id: 'answer', role: 'assistant', content: 'The issues are ready, but the attachment failed.', createdAt: now, durationMs: 1000, parts: [
      ...parts,
      { id: 'tool-attachment', type: 'toolCall', status: 'error', toolCall: {
        id: 'call-attachment', name: 'attach_session_file_to_document', title: 'Add attachment',
        arguments: { file: 'plan.txt', document: 'Draft plan' }, status: 'error', error: 'Document not found',
      } },
    ] },
  ] }
  await page.route('**/api/agent/sessions/tool-details', route => route.fulfill({ json: session }))
  await page.route('**/api/issue-records/bootstrap*', async route => {
    const response = await route.fetch(), data = await response.json()
    await route.fulfill({ response, json: { ...data, agentSessions: [session] } })
  })
  await page.goto(`/${workspaceKey}/agent/tool-details`)
  await page.locator('details summary').first().click()
  for (const identifier of ['TST-1', 'TST-2']) {
    const target = page.locator('[class*=toolCallRow] > span').filter({ hasText: identifier })
    await expect(target).toBeVisible()
    expect((await target.boundingBox())!.width).toBeGreaterThan(0)
  }
  await expect(page.locator('[data-tool-failed]')).toContainText(/Couldn't add attachment|未能添加附件/)
})
