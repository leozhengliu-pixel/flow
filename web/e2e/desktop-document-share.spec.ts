import { expect, type Page } from '@playwright/test'
import { acceptanceCrop, acceptanceProfiles, acceptanceShot, expectAcceptanceAppearance, setAcceptanceAppearance, workspaceBootstrap, workspaceHeaders } from './acceptance-fixture'
import { test } from './workspace-fixture'
import type { DocumentPermission, FlowDocument } from '../src/types/flow'
import type { SyncWireRecord } from '../src/lib/sync-wire'

type Access = { documentId: string; level: 'workspace' | 'team' | 'restricted'; role?: string; viewerRole: string; canManage: boolean; teamIds: string[]; path: string; permissions: Array<Partial<DocumentPermission>> }

const maya = { id: 'maya-1', name: 'Maya Chen', displayName: 'Maya Chen', email: 'maya@example.test', active: true }
const gail = { id: 'gail-1', name: 'Gail Guest', displayName: 'Gail Guest', email: 'gail@example.test', active: true }

/** A small in-memory sharing policy for control and error-state checks. */
async function serveAccess(page: Page, doc: FlowDocument, state: Access, mode: { fail?: boolean; delay?: Promise<void>; writes: unknown[] }, member = maya) {
  const directoryRecords = [member, gail].map(user => ({ key: { kind: 'users', id: user.id }, version: '1', data: user }))
  const memberRecords = directoryRecords.map(({ key, version, data: user }) => ({
    key: { ...key, kind: 'members' }, version,
    data: { user, role: user === gail ? 'guest' : 'member', status: 'active', joinedAt: '' },
  }))
  for (const [path, param, value, records] of [
    ['/api/sync/records', 'kind', 'users', directoryRecords],
    ['/api/resource-windows/members', 'collection', 'members', memberRecords],
  ] as const) {
    await page.route(url => url.pathname === path && url.searchParams.get(param) === value, async route => {
      const response = await route.fetch()
      if (!response.ok()) return route.fulfill({ response })
      const data = await response.json() as { hasMore: boolean; items: SyncWireRecord[] }
      if (!data.hasMore) data.items.push(...records)
      await route.fulfill({ response, json: data })
    })
  }
  await page.route(`**/api/documents/${doc.id}/access`, async route => {
    if (mode.delay) await mode.delay
    if (mode.fail) return route.fulfill({ status: 503, json: { error: 'unavailable' } })
    if (route.request().method() === 'PATCH') {
      const body = route.request().postDataJSON() as { level?: Access['level']; role?: string; grants?: Array<{ subjectId: string; subjectType: string; role: string }> }
      mode.writes.push(body)
      if (body.level) { state.level = body.level; state.role = body.level === 'restricted' ? undefined : body.role ?? state.role ?? 'editor' }
      for (const grant of body.grants ?? []) {
        const existing = state.permissions.find(item => item.subjectId === grant.subjectId)
        if (existing) existing.role = grant.role as never
        else state.permissions.push({ id: `grant-${grant.subjectId}`, documentId: doc.id, subjectType: grant.subjectType as never, subjectId: grant.subjectId, role: grant.role as never })
      }
    }
    await route.fulfill({ json: state })
  })
  await page.route(new RegExp(`/api/documents/${doc.id}/permissions/[^/]+$`), async route => {
    mode.writes.push({ remove: route.request().url().split('/').pop() })
    state.permissions = state.permissions.filter(item => item.id !== route.request().url().split('/').pop())
    await route.fulfill({ status: 204 })
  })
}

for (const profile of acceptanceProfiles) test.describe(`document share ${profile.name}`, () => {
  test.use({ viewport: profile.viewport, colorScheme: profile.colorScheme, hasTouch: profile.phone, isMobile: profile.phone })
  const zh = profile.locale === 'zh-CN'
  const label = (en: string, cn: string) => zh ? cn : en

  async function seed(request: Parameters<Parameters<typeof test>[2]>[0]['request'], workspaceKey: string) {
    const bootstrap = await workspaceBootstrap(request, workspaceKey)
    const created = await request.post('/api/documents', { headers: workspaceHeaders(workspaceKey), data: { title: 'Share check', content: 'Body text.', teamIds: [bootstrap.teams[0].id] } })
    const doc = await created.json() as FlowDocument
    const state: Access = {
      documentId: doc.id, level: 'team', role: 'editor', viewerRole: 'owner', canManage: true, teamIds: [bootstrap.teams[0].id], path: `/${workspaceKey}/document/${doc.slugId}`,
      permissions: [{ id: 'grant-owner', documentId: doc.id, subjectType: 'user', subjectId: bootstrap.viewer.id, role: 'owner' }],
    }
    return { bootstrap, doc, state }
  }

  test('opens the access popover from the Share button and shows who can open the document', async ({ page, request, workspaceKey }) => {
    const { bootstrap, doc, state } = await seed(request, workspaceKey)
    const mode = { writes: [] as unknown[] }
    await serveAccess(page, doc, state, mode)
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await page.goto(`/${workspaceKey}/document/${doc.slugId}`)
    await expectAcceptanceAppearance(page, profile)

    const share = page.getByRole('button', { name: label('Share', '分享'), exact: true })
    await expect(share).toBeVisible()
    const shareBox = (await share.boundingBox())!
    const neighbour = (await page.locator('.document-header-actions .document-icon-button').first().boundingBox())!
    expect(shareBox.height).toBe(profile.phone ? neighbour.height : 28)
    // Desktop shows the glyph and the word; a phone shows the glyph alone, in the same circle as its neighbours.
    if (profile.phone) expect(shareBox.width).toBe(neighbour.width)
    else { expect(shareBox.width).toBeGreaterThan(60); await expect(share).toContainText(label('Share', '分享')) }
    const header = (await page.locator('.document-header').boundingBox())!
    expect(shareBox.y).toBeGreaterThanOrEqual(header.y)
    expect(shareBox.y + shareBox.height).toBeLessThanOrEqual(header.y + header.height)
    await expect(share.locator('svg.lucide-building-2')).toHaveCount(1)

    await share.click()
    const dialog = page.getByRole('dialog', { name: label('Share', '分享') })
    await expect(dialog).toBeVisible()
    await expect(dialog.getByRole('combobox', { name: label('Add people', '添加成员') })).toBeFocused()
    await expect(dialog.getByRole('combobox', { name: label('Add people', '添加成员') })).toHaveAttribute('placeholder', label('Add people…', '添加成员…'))
    await expect(dialog.getByText(label('People with access', '有权访问的成员'), { exact: true })).toBeVisible()
    await expect(dialog.getByRole('list', { name: label('People with access', '有权访问的成员') })).toContainText(bootstrap.viewer.displayName || bootstrap.viewer.name)
    await expect(dialog.getByRole('list', { name: label('People with access', '有权访问的成员') })).toContainText(label('Owner', '所有者'))
    await expect(dialog.getByText(label('General access', '常规访问权限'), { exact: true })).toBeVisible()
    await expect(dialog.getByText(new RegExp(`${bootstrap.teams[0].name}`)).first()).toBeVisible()
    await expect(dialog.getByRole('button', { name: label('Copy link', '复制链接') })).toBeVisible()

    // The popover hangs under the button, right-aligned with it on a desktop and inset from the edges on a phone.
    const popover = page.locator('.document-share-popover')
    await popover.evaluate(element => Promise.all(element.getAnimations({ subtree: true }).map(animation => animation.finished)))
    const box = (await popover.boundingBox())!
    expect(Math.round(box.y - (shareBox.y + shareBox.height))).toBeLessThanOrEqual(5)
    if (profile.phone) {
      // The hairline border is 1px at a 1x screen and .5px at 2x, so the panel is 15 or 16px from the left edge.
      expect(box.x).toBeGreaterThanOrEqual(14)
      expect(box.x + box.width).toBeLessThanOrEqual(profile.viewport.width - 14)
    } else {
      expect(Math.abs(box.x + box.width - (shareBox.x + shareBox.width))).toBeLessThanOrEqual(1)
      const border = parseFloat(await popover.evaluate(element => getComputedStyle(element).borderTopWidth))
      expect(box.width).toBe(400 + 2 * border)
    }
    await expect(popover).toHaveCSS('border-radius', '12px')
    await acceptanceShot(page, 'document-share', profile.name)
  })

  test('changes general access, invites a person with a role, changes and removes them', async ({ page, request, workspaceKey, context }) => {
    const { doc, state } = await seed(request, workspaceKey)
    const mode = { writes: [] as unknown[] }
    const name = zh ? '李华' : 'Maya Chen Alexandra Montgomery'
    const member = { ...maya, name, displayName: name }
    await serveAccess(page, doc, state, mode, member)
    await context.grantPermissions(['clipboard-read', 'clipboard-write'])
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await page.goto(`/${workspaceKey}/document/${doc.slugId}`)
    await page.getByRole('button', { name: label('Share', '分享'), exact: true }).click()
    const dialog = page.getByRole('dialog', { name: label('Share', '分享') })
    const accessSelect = dialog.getByRole('combobox', { name: /Everyone in|中的所有人/ }).first()
    await expect(accessSelect).toContainText(label('Edit', '编辑'))
    await accessSelect.click()
    await expect(page.getByRole('option')).toHaveText([label('Edit', '编辑'), label('Comment', '评论'), label('View', '查看')])
    await page.getByRole('option', { name: label('View', '查看'), exact: true }).click()
    await expect.poll(() => mode.writes).toContainEqual({ level: 'team', role: 'viewer' })
    await expect(accessSelect).toContainText(label('View', '查看'))

    // Type-ahead: addable people, people who cannot be added and the empty state.
    const input = dialog.getByRole('combobox', { name: label('Add people', '添加成员') })
    await input.fill('ga')
    const results = dialog.getByRole('listbox', { name: label('People', '成员') })
    await expect(results.getByRole('option', { name: /Gail Guest/ })).toHaveAttribute('aria-disabled', 'true')
    if (profile.name === 'desktop-en-US-light') await acceptanceCrop(dialog, 'document-share-guest-disabled')
    await input.fill('zzqq')
    await expect(dialog.getByText(label('No matching people', '没有匹配的成员'))).toBeVisible()
    await input.fill(zh ? '李' : 'may')
    await results.getByRole('option', { name: new RegExp(name) }).click()
    await expect(dialog.getByRole('button', { name: label(`Remove ${name}`, `移除 ${name}`) })).toBeVisible()
    if (profile.name === 'desktop-en-US-light' || profile.name === 'phone-375-zh-CN-dark') await acceptanceCrop(dialog, `document-share-selected-${profile.name}`)
    await dialog.getByRole('combobox', { name: label('Role for added people', '新增成员的角色') }).click()
    await page.getByRole('option', { name: label('Comment', '评论') }).click()
    await dialog.getByRole('button', { name: label('Share', '分享'), exact: true }).click()
    await expect.poll(() => mode.writes).toContainEqual({ grants: [{ subjectType: 'user', subjectId: maya.id, role: 'commenter' }] })
    const people = dialog.getByRole('list', { name: label('People with access', '有权访问的成员') })
    await expect(people).toContainText(name)

    const role = dialog.getByRole('combobox', { name: label(`Role of ${name}`, `${name}的角色`) })
    await role.click()
    await page.getByRole('option', { name: label('View', '查看') }).click()
    await expect.poll(() => mode.writes).toContainEqual({ grants: [{ subjectType: 'user', subjectId: maya.id, role: 'viewer' }] })
    await role.click()
    await page.getByRole('option', { name: label('Remove', '移除') }).click()
    await expect.poll(() => mode.writes).toContainEqual({ remove: 'grant-maya-1' })
    await expect(people).not.toContainText(name)

    // Copy link puts the document's absolute link on the clipboard.
    await dialog.getByRole('button', { name: label('Copy link', '复制链接') }).click()
    await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toContain(`/document/${doc.slugId}`)
  })

  test('shows the lock for a restricted document, and a loading then an error state with Retry', async ({ page, request, workspaceKey }) => {
    const { doc, state } = await seed(request, workspaceKey)
    state.level = 'restricted'
    state.role = undefined
    state.teamIds = []
    let release!: () => void
    const mode: { fail?: boolean; delay?: Promise<void>; writes: unknown[] } = { writes: [], delay: new Promise<void>(resolve => { release = resolve }) }
    await serveAccess(page, doc, state, mode)
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await page.goto(`/${workspaceKey}/document/${doc.slugId}`)
    const share = page.getByRole('button', { name: label('Share', '分享'), exact: true })
    await expect(share).toBeVisible()
    // Loading: the field waits and the list says so.
    await share.click()
    const dialog = page.getByRole('dialog', { name: label('Share', '分享') })
    await expect(dialog.getByText(label('Loading people…', '正在加载成员…'))).toBeVisible()
    await expect(dialog.getByRole('combobox', { name: label('Add people', '添加成员') })).toBeDisabled()
    await acceptanceShot(page, 'document-share-loading', profile.name)
    release()
    await expect(share.locator('svg.lucide-lock')).toHaveCount(1)
    await expect(dialog.getByText(label('General access', '常规访问权限'), { exact: true })).toHaveCount(0)
    await expect(dialog.getByRole('button', { name: new RegExp(label('Private', '私有')) })).toBeVisible()
    await acceptanceShot(page, 'document-share-restricted', profile.name)

    // Error: the popover keeps its frame, says it could not load and offers Retry.
    mode.fail = true
    await page.keyboard.press('Escape')
    await page.reload()
    await page.getByRole('button', { name: label('Share', '分享'), exact: true }).click()
    await expect(page.getByRole('dialog', { name: label('Share', '分享') }).getByText(label('Couldn’t load', '无法加载'))).toBeVisible()
    await acceptanceShot(page, 'document-share-error', profile.name)
    mode.fail = false
    // A membership or permission event can re-read the state first; Retry is then already gone.
    await page.getByRole('button', { name: label('Retry', '重试') }).click({ timeout: 3000 }).catch(() => undefined)
    await expect(page.getByRole('dialog', { name: label('Share', '分享') }).getByRole('list', { name: label('People with access', '有权访问的成员') })).toBeVisible()
  })

  test('hides the Share button while the server has no share state', async ({ page, request, workspaceKey }) => {
    const { doc } = await seed(request, workspaceKey)
    await page.route(`**/api/documents/${doc.id}/access`, route => route.fulfill({ status: 404, json: { error: 'not found' } }))
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await page.goto(`/${workspaceKey}/document/${doc.slugId}`)
    await expect(page.locator('.document-meta-trigger')).toBeVisible()
    await expect(page.getByRole('button', { name: label('Share', '分享'), exact: true })).toHaveCount(0)
  })
})
