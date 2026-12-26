import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { mentionFixture } from '@/components/editor/mentions/mention-fixtures'
import { composerDraftKey, writeComposerDraft } from '@/lib/composer-drafts'
import { makeBootstrap } from '@/test/fixtures'
import { MentionShell, pasteText, stubEditorEnvironment } from '@/test/mention-host-harness'
import type { Draft } from '@/types/flow'

const api = vi.hoisted(() => ({ deleteAllDrafts: vi.fn(), deleteDraft: vi.fn(), createAsk: vi.fn(), fetchIssueRecord: vi.fn(), listProjectRecords: vi.fn(), listIssueRecords: vi.fn(), realtimeClientId: () => 'ops-test' }))
vi.mock('@/lib/api', async importOriginal => ({ ...(await importOriginal<typeof import('@/lib/api')>()), ...api }))

import { WorkspaceOperationsPage } from './workspace-operations-page'

const renderDrafts = (drafts: Draft[], viewer = makeBootstrap().viewer) => render(
  <MemoryRouter>
    <I18nProvider>
      <WorkspaceOperationsPage data={makeBootstrap({ drafts, viewer })} view="drafts" onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={vi.fn().mockResolvedValue(undefined)} onResumeDraft={vi.fn()} />
    </I18nProvider>
  </MemoryRouter>,
)

it('lists persisted drafts and discards one after confirmation', async () => {
  const user = userEvent.setup()
  const draft = { id: 'draft-1', userId: 'user-1', type: 'issue', title: 'Persisted draft', body: 'Body', metadata: { teamId: 'team-1' }, createdAt: '2026-09-01T00:00:00Z', updatedAt: '2026-09-01T00:00:00Z' } as Draft
  api.deleteDraft.mockResolvedValue(undefined)
  renderDrafts([draft])

  expect(screen.getByText('Persisted draft')).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Discard draft' }))
  expect(screen.getByRole('dialog')).toBeVisible()
  await user.click(screen.getByRole('button', { name: /^Discard$/ }))
  await waitFor(() => expect(api.deleteDraft).toHaveBeenCalledWith(draft.id))
})

it('discovers an unsynced issue draft from local storage', () => {
  localStorage.setItem('flow:issue-draft:user-1:team-1', JSON.stringify({ title: 'Offline draft', teamId: 'team-1', description: { markdown: 'Saved locally' }, updatedAt: '2026-09-01T00:00:00Z' }))
  renderDrafts([])
  expect(screen.getByText('Offline draft')).toBeVisible()
  localStorage.removeItem('flow:issue-draft:user-1:team-1')
})

it('discovers parent-scoped composer drafts from local storage', () => {
  const bootstrap = makeBootstrap()
  const project = bootstrap.projects[0]
  writeComposerDraft({ userId: bootstrap.viewer.id, type: 'project_update', resourceId: project.id, body: 'Unsynced project update', updatedAt: '2026-09-01T00:00:00Z' })
  render(<MemoryRouter><I18nProvider><WorkspaceOperationsPage data={{ ...bootstrap, drafts: [] }} view="drafts" onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={vi.fn().mockResolvedValue(undefined)} onResumeDraft={vi.fn()} /></I18nProvider></MemoryRouter>)
  expect(screen.getByText('Unsynced project update')).toBeVisible()
  localStorage.removeItem(composerDraftKey('project_update', project.id, bootstrap.viewer.id))
})

it('lists loop drafts with scope metadata and resumes the editor', async () => {
  const user = userEvent.setup()
  const draft = { id: 'draft-loop-1', userId: 'user-1', type: 'loop', title: 'Automation draft', body: 'Review issues', metadata: { level: 'workspace' }, createdAt: '2026-09-01T00:00:00Z', updatedAt: '2026-09-01T00:00:00Z' } as Draft
  const onNavigate = vi.fn()
  render(<MemoryRouter><I18nProvider><WorkspaceOperationsPage data={makeBootstrap({ drafts: [draft] })} view="drafts" onNavigate={onNavigate} onOpenSidebar={vi.fn()} onReload={vi.fn().mockResolvedValue(undefined)} onResumeDraft={vi.fn()} /></I18nProvider></MemoryRouter>)
  expect(screen.getByText('Loops')).toBeVisible()
  expect(screen.getByText('Workspace')).toBeVisible()
  await user.click(screen.getByRole('link', { name: 'Edit draft' }))
  expect(onNavigate).toHaveBeenCalledWith('/workspace/loops/new?draftId=draft-loop-1')
})

it('groups parent-scoped update and comment drafts and links them to their parent', async () => {
  const user = userEvent.setup()
  const bootstrap = makeBootstrap()
  const project = bootstrap.projects[0]
  const drafts: Draft[] = [
    { id: 'draft-project-update', userId: bootstrap.viewer.id, type: 'project_update', resourceId: project.id, title: 'Project update', body: 'On track', createdAt: '2026-09-01T00:00:00Z', updatedAt: '2026-09-01T00:00:00Z' },
    { id: 'draft-project-comment', userId: bootstrap.viewer.id, type: 'comment', resourceId: project.id, title: '', body: 'Comment', metadata: { resourceType: 'project' }, createdAt: '2026-09-01T00:00:00Z', updatedAt: '2026-09-01T00:00:00Z' },
  ]
  if (bootstrap.initiatives[0]) drafts.push({ id: 'draft-initiative-update', userId: bootstrap.viewer.id, type: 'initiative_update', resourceId: bootstrap.initiatives[0].id, title: 'Initiative update', body: 'Progress', createdAt: '2026-09-01T00:00:00Z', updatedAt: '2026-09-01T00:00:00Z' })
  const onNavigate = vi.fn()
  render(<MemoryRouter><I18nProvider><WorkspaceOperationsPage data={{ ...bootstrap, drafts }} view="drafts" onNavigate={onNavigate} onOpenSidebar={vi.fn()} onReload={vi.fn().mockResolvedValue(undefined)} onResumeDraft={vi.fn()} /></I18nProvider></MemoryRouter>)
  expect(screen.getByText('Project updates')).toBeVisible()
  if (bootstrap.initiatives[0]) expect(screen.getByText('Initiative updates')).toBeVisible()
  expect(screen.getByText('Commenting on a project')).toBeVisible()
  await user.click(screen.getAllByRole('link', { name: 'Edit draft' })[0])
  expect(onNavigate).toHaveBeenCalledWith(`/workspace/project/${project.slugId}/activity`)
})

beforeEach(() => {
  api.listIssueRecords.mockResolvedValue({ items: [], hasMore: false, total: 0 })
  stubEditorEnvironment()
})
afterEach(() => { vi.unstubAllGlobals() })

it('creates an ask whose description keeps mentions as markdown links', async () => {
  const user = userEvent.setup()
  const onReload = vi.fn().mockResolvedValue(undefined)
  api.createAsk.mockResolvedValue({})
  const data = mentionFixture({ asks: [], integrationConnections: [], issueTemplates: [] })
  render(
    <MentionShell data={data}>
      <WorkspaceOperationsPage data={data} view="asks" onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={onReload} onResumeDraft={vi.fn()} />
    </MentionShell>,
  )
  await user.click(screen.getByRole('button', { name: 'Create ask' }))
  const dialog = await screen.findByRole('dialog', { name: 'Create ask' })
  await user.type(within(dialog).getByPlaceholderText('What do you need?'), 'Need a plan')
  const box = within(dialog).getByRole('textbox', { name: 'Description' })
  await user.click(box)
  await user.keyboard('Details in @Launch')
  // The dialog is modal: the page outside it is inert, so the option is picked with the keyboard.
  await screen.findByRole('option', { name: /Launch plan/ })
  await user.keyboard('{Enter}')
  pasteText(box, `${window.location.origin}/workspace/project/project-one/overview`)
  await waitFor(() => expect(box.querySelector('a[data-agent-entity="project"]')).toHaveTextContent('Project one'))
  await user.click(within(dialog).getByRole('button', { name: 'Create' }))
  await waitFor(() => expect(api.createAsk).toHaveBeenCalledTimes(1))
  const body = api.createAsk.mock.calls[0][0].body as string
  expect(body).toContain('[Launch plan](/workspace/document/plan-abc)')
  expect(body).toContain('[Project one](/workspace/project/project-one/overview)')
})

it('keeps unowned and other authors’ device issue drafts out of Drafts and preserves unowned text', async () => {
  const { ClientStorage } = await import('@/lib/client-storage')
  const legacy = 'flow:create-issue-draft:team-1'
  const other = 'flow:issue-draft:another:team-1'
  localStorage.setItem(legacy, JSON.stringify({ teamId: 'team-1', title: 'Earlier draft' }))
  localStorage.setItem(other, JSON.stringify({ teamId: 'team-1', title: 'Other draft' }))
  renderDrafts([])
  expect(screen.queryByText('Earlier draft')).toBeNull()
  expect(screen.queryByText('Other draft')).toBeNull()
  ClientStorage.clearAllNonAuthData()
  expect(localStorage.getItem(legacy)).toContain('Earlier draft')
  localStorage.clear()
})

it('keeps earlier drafts readable only by their owner and retries after quota failure', async () => {
  const { acceptAuthSession } = await import('@/lib/api-startup')
  const { readComposerDraft } = await import('@/lib/composer-drafts')
  const { announceSessionChange } = await import('@/lib/local-store-db')
  const { viewer } = makeBootstrap()
  const other = { ...viewer, id: 'later' }
  const issue = 'flow:create-issue-draft:team-1'
  const comment = 'flow:composer-draft:comment:issue-1'
  const target = `flow:issue-draft:${viewer.id}:team-1`
  const old = { updatedAt: '2026-09-01T00:00:00Z' }
  localStorage.clear()
  localStorage.setItem(issue, JSON.stringify({ ...old, teamId: 'team-1', title: 'Saved issue' }))
  localStorage.setItem(comment, JSON.stringify({ ...old, type: 'comment', resourceId: 'issue-1', body: 'Saved comment' }))
  const set = Storage.prototype.setItem
  const storage = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (this: Storage, key, value) {
    if (key === target || key === composerDraftKey('comment', 'issue-1', viewer.id)) throw new DOMException('Full', 'QuotaExceededError')
    set.call(this, key, value)
  })
  try {
    acceptAuthSession({ user: viewer, memberships: [], expiresAt: '2099-01-01T00:00:00Z' })
    expect(localStorage.getItem('flow:legacy-draft-owner')).toBe(viewer.id)
    expect(localStorage.getItem(target)).toBeNull()
    expect(localStorage.getItem(issue)).toContain('Saved issue')
    expect(localStorage.getItem(comment)).toContain('Saved comment')
    const page = renderDrafts([])
    expect.soft(screen.queryByText('Saved issue')).toBeVisible()
    expect.soft(screen.queryByText('Saved comment')).toBeVisible()
    expect.soft(readComposerDraft('comment', 'issue-1')?.body).toBe('Saved comment')
    page.unmount()
    storage.mockRestore()
    const { ClientStorage } = await import('@/lib/client-storage')
    ClientStorage.clearAllNonAuthData(viewer.id)
    acceptAuthSession({ user: other, memberships: [], expiresAt: '2099-01-01T00:00:00Z' })
    const next = renderDrafts([], other)
    expect(screen.queryByText('Saved issue')).toBeNull()
    expect(screen.queryByText('Saved comment')).toBeNull()
    expect(readComposerDraft('comment', 'issue-1')).toBeUndefined()
    next.unmount()
    acceptAuthSession({ user: viewer, memberships: [], expiresAt: '2099-01-01T00:00:00Z' })
    expect(localStorage.getItem(target)).toContain('Saved issue')
    expect(localStorage.getItem(composerDraftKey('comment', 'issue-1', viewer.id))).toContain('Saved comment')
    expect(localStorage.getItem(issue)).toBeNull()
    expect(localStorage.getItem(comment)).toBeNull()
  } finally { storage.mockRestore(); announceSessionChange(); localStorage.clear() }
})

it('does not bring back an earlier draft that was cleared while storage was full', async () => {
  const { acceptAuthSession } = await import('@/lib/api-startup')
  const { clearComposerDraft, clearEarlierDraft, readComposerDraft } = await import('@/lib/composer-drafts')
  const { announceSessionChange } = await import('@/lib/local-store-db')
  const { viewer } = makeBootstrap()
  const comment = 'flow:composer-draft:comment:issue-1'
  localStorage.clear()
  localStorage.setItem(comment, JSON.stringify({ updatedAt: '2026-09-01T00:00:00Z', type: 'comment', resourceId: 'issue-1', body: 'Saved comment' }))
  const set = Storage.prototype.setItem
  const storage = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (this: Storage, key, value) {
    if (key === composerDraftKey('comment', 'issue-1', viewer.id)) throw new DOMException('Full', 'QuotaExceededError')
    set.call(this, key, value)
  })
  try {
    acceptAuthSession({ user: viewer, memberships: [], expiresAt: '2099-01-01T00:00:00Z' })
    expect(readComposerDraft('comment', 'issue-1')?.body).toBe('Saved comment')
    clearEarlierDraft('later', comment)
    expect(localStorage.getItem(comment)).toContain('Saved comment')
    clearComposerDraft('comment', 'issue-1')
    expect(readComposerDraft('comment', 'issue-1')).toBeUndefined()
    expect(localStorage.getItem(comment)).toBeNull()
  } finally { storage.mockRestore(); announceSessionChange(); localStorage.clear() }
})

it('moves earlier issue and composer drafts once for the first verified viewer after a 401', async () => {
  const { fetchAuthSession, logoutAccount } = await import('@/lib/api')
  const { announceSessionChange } = await import('@/lib/local-store-db')
  const { acceptAuthSession } = await import('@/lib/api-startup')
  const { readComposerDraft } = await import('@/lib/composer-drafts')
  const { viewer } = makeBootstrap()
  const other = { ...viewer, id: 'later' }
  const issue = 'flow:create-issue-draft:team-1'
  const comment = 'flow:composer-draft:comment:issue-1'
  const conflict = 'flow:composer-draft:project_update:p'
  const old = { updatedAt: '2026-09-01T00:00:00Z' }
  localStorage.clear()
  localStorage.setItem(issue, JSON.stringify({ ...old, title: 'Device issue', teamId: 'team-1' }))
  localStorage.setItem('flow:composer-draft:initiative_update:early', JSON.stringify({ ...old, type: 'initiative_update', resourceId: 'early', body: 'Last revision' }))
  writeComposerDraft({ userId: viewer.id, type: 'initiative_update', resourceId: 'early', body: 'First revision', updatedAt: '2026-08-01T00:00:00Z' })
  localStorage.setItem(comment, JSON.stringify({ ...old, type: 'comment', resourceId: 'issue-1', body: 'Device comment' }))
  localStorage.setItem(conflict, JSON.stringify({ ...old, type: 'project_update', resourceId: 'p', body: 'Older text' }))
  writeComposerDraft({ userId: viewer.id, type: 'project_update', resourceId: 'p', body: 'Newer text', updatedAt: '2026-10-01T00:00:00Z' })
  vi.stubGlobal('fetch', vi.fn().mockResolvedValueOnce(new Response(null, { status: 401 }))
    .mockResolvedValueOnce(Response.json({ user: viewer })).mockResolvedValueOnce(new Response(null, { status: 204 }))
    .mockResolvedValueOnce(Response.json({ user: other })))
  try {
    announceSessionChange(other.id)
    acceptAuthSession({ user: other, memberships: [], expiresAt: '2000-01-01T00:00:00Z' })
    await expect(fetchAuthSession()).rejects.toMatchObject({ status: 401 })
    expect(localStorage.getItem('flow:legacy-draft-owner')).toBeNull()
    expect(localStorage.getItem(issue)).toContain('Device issue')
    expect(localStorage.getItem(comment)).toContain('Device comment')
    expect(Object.keys(localStorage).some(key => key.startsWith('flow:issue-draft:'))).toBe(false)
    await fetchAuthSession()
    const page = renderDrafts([])
    expect(screen.getByText('Device issue')).toBeVisible()
    expect(screen.getByText('Device comment')).toBeVisible()
    expect(readComposerDraft('comment', 'issue-1')?.body).toBe('Device comment')
    expect(readComposerDraft('initiative_update', 'early')?.body).toBe('Last revision')
    expect(Object.values(localStorage).some(value => value.includes('First revision'))).toBe(true)
    expect(readComposerDraft('project_update', 'p')?.body).toBe('Newer text')
    expect(localStorage.getItem(conflict)).toContain('Older text')
    expect(localStorage.getItem(issue)).toBeNull()
    expect(localStorage.getItem(comment)).toBeNull()
    page.unmount()
    await logoutAccount()
    expect(localStorage.getItem('flow:issue-draft:user-1:team-1')).toContain('Device issue')
    expect(localStorage.getItem(composerDraftKey('comment', 'issue-1', viewer.id))).toContain('Device comment')
    await fetchAuthSession()
    expect(readComposerDraft('comment', 'issue-1')).toBeUndefined()
    expect(readComposerDraft('project_update', 'p')).toBeUndefined()
    expect(readComposerDraft('initiative_update', 'early')).toBeUndefined()
    expect(Object.values(localStorage).some(value => value.includes('First revision'))).toBe(true)
    expect(localStorage.getItem('flow:issue-draft:later:team-1')).toBeNull()
    expect(localStorage.getItem(conflict)).toContain('Older text')
  } finally { vi.unstubAllGlobals(); localStorage.clear() }
})

it('removes later unowned issues and comments at sign-out and leaves them out of Drafts', async () => {
  const { logoutAccount } = await import('@/lib/api')
  const { acceptAuthSession } = await import('@/lib/api-startup')
  const { readComposerDraft } = await import('@/lib/composer-drafts')
  const { announceSessionChange } = await import('@/lib/local-store-db')
  const { viewer } = makeBootstrap()
  const session = { user: viewer, memberships: [], expiresAt: '2099-01-01T00:00:00Z' }
  const issue = 'flow:create-issue-draft:team-1'
  const comment = 'flow:composer-draft:comment:issue-1'
  localStorage.clear()
  vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(null, { status: 204 })))
  try {
    acceptAuthSession(session)
    acceptAuthSession({ ...session, user: { ...viewer, id: 'later' } })
    localStorage.setItem(issue, JSON.stringify({ teamId: 'team-1', title: 'Later issue' }))
    localStorage.setItem(comment, JSON.stringify({ type: 'comment', resourceId: 'issue-1', body: 'Later comment' }))
    await logoutAccount()
    expect.soft(localStorage.getItem(issue)).toBeNull()
    expect.soft(localStorage.getItem(comment)).toBeNull()
    acceptAuthSession(session)
    renderDrafts([])
    expect.soft(screen.queryByText('Later issue')).toBeNull()
    expect.soft(screen.queryByText('Later comment')).toBeNull()
    expect(readComposerDraft('comment', 'issue-1')).toBeUndefined()
  } finally { announceSessionChange(); localStorage.clear() }
})

it('reads, discards and retries only unchanged originals after a copy fails', async () => {
  const { acceptAuthSession } = await import('@/lib/api-startup')
  const { readComposerDraft } = await import('@/lib/composer-drafts')
  const { announceSessionChange } = await import('@/lib/local-store-db')
  const { viewer } = makeBootstrap()
  const session = { user: viewer, memberships: [], expiresAt: '2099-01-01T00:00:00Z' }
  const issue = 'flow:create-issue-draft:team-1'
  const update = 'flow:composer-draft:project_update:p'
  const comment = 'flow:composer-draft:comment:issue-1'
  const revision = { updatedAt: '2026-09-01T00:00:00Z' }
  const write = (text: string) => {
    localStorage.setItem(issue, JSON.stringify({ ...revision, teamId: 'team-1', title: text }))
    localStorage.setItem(update, JSON.stringify({ ...revision, type: 'project_update', resourceId: 'p', body: text }))
  }
  localStorage.clear()
  write('Original')
  const { keepUncopiedDrafts } = await import('@/test/uncopied-drafts')
  try {
    keepUncopiedDrafts(viewer.id)
    announceSessionChange(viewer.id)
    expect(readComposerDraft('project_update', 'p')?.body).toBe('Original')
    const page = renderDrafts([])
    expect(screen.getByText('Original', { selector: 'strong' })).toBeVisible()
    write('Revised')
    localStorage.setItem(comment, JSON.stringify({ type: 'comment', resourceId: 'issue-1', body: 'Later comment' }))
    expect.soft(readComposerDraft('project_update', 'p')).toBeUndefined()
    expect.soft(readComposerDraft('comment', 'issue-1')).toBeUndefined()
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: 'Discard all' }))
    await user.click(screen.getByRole('button', { name: /^Discard all$/ }))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    expect.soft(localStorage.getItem(issue)).toContain('Revised')
    expect.soft(localStorage.getItem(update)).toContain('Revised')
    page.unmount()
    acceptAuthSession(session)
    renderDrafts([])
    expect.soft(screen.queryAllByText('Revised')).toHaveLength(0)
    expect.soft(screen.queryByText('Later comment')).toBeNull()
    expect.soft(readComposerDraft('project_update', 'p')).toBeUndefined()
    expect(readComposerDraft('comment', 'issue-1')).toBeUndefined()
  } finally { announceSessionChange(); localStorage.clear() }
})

it('leaves originals unassigned when storage cannot record the uncopied drafts', async () => {
  const { acceptAuthSession } = await import('@/lib/api-startup')
  const { announceSessionChange } = await import('@/lib/local-store-db')
  const session = { user: makeBootstrap().viewer, memberships: [], expiresAt: '2099-01-01T00:00:00Z' }
  localStorage.clear()
  localStorage.setItem('flow:create-issue-draft:team-1', JSON.stringify({ teamId: 'team-1', title: 'Unassigned' }))
  const set = Storage.prototype.setItem
  const storage = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (this: Storage, key, value) {
    if (key !== 'flow:legacy-draft-owner') throw new DOMException('Full', 'QuotaExceededError')
    set.call(this, key, value)
  })
  try {
    acceptAuthSession(session)
    const page = renderDrafts([])
    expect.soft(screen.queryByText('Unassigned')).toBeNull()
    page.unmount()
    storage.mockRestore()
    acceptAuthSession(session)
    renderDrafts([])
    expect(screen.queryByText('Unassigned')).toBeNull()
  } finally { storage.mockRestore(); announceSessionChange(); localStorage.clear() }
})
