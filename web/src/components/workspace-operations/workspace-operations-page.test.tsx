import { toast } from '@/lib/toast'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { act, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { mentionFixture } from '@/components/editor/mentions/mention-fixtures'
import { composerDraftKey, migrateLocalDrafts, writeComposerDraft } from '@/lib/composer-drafts'
import { ApiError } from '@/lib/api-client'
import { makeBootstrap } from '@/test/fixtures'
import { MentionShell, pasteText, stubEditorEnvironment } from '@/test/mention-host-harness'
import type { Draft, Loop } from '@/types/flow'

const api = vi.hoisted(() => ({ deleteAllDrafts: vi.fn(), deleteLoop: vi.fn(), deleteDraft: vi.fn(), createAsk: vi.fn(), fetchIssueRecord: vi.fn(), listProjectRecords: vi.fn(), listIssueRecords: vi.fn(), realtimeClientId: () => 'ops-test' }))
vi.mock('@/lib/api', async importOriginal => ({ ...(await importOriginal<typeof import('@/lib/api')>()), ...api }))

import { WorkspaceOperationsPage } from './workspace-operations-page'

const draftsView = (drafts: Draft[], viewer = makeBootstrap().viewer, onReload: () => Promise<void> = vi.fn().mockResolvedValue(undefined), loops: Loop[] = []) => (
  <MemoryRouter>
    <I18nProvider>
      <WorkspaceOperationsPage data={makeBootstrap({ drafts, viewer, loops })} view="drafts" onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={onReload} onResumeDraft={vi.fn()} />
    </I18nProvider>
  </MemoryRouter>
)
const renderDrafts = (drafts: Draft[], viewer = makeBootstrap().viewer) => render(draftsView(drafts, viewer))

it('lists persisted drafts and discards one after confirmation', async () => {
  const user = userEvent.setup()
  const draft = { id: 'draft-1', userId: 'user-1', type: 'issue', title: 'Persisted draft', body: 'Body', metadata: { teamId: 'team-1' }, createdAt: '2026-09-01T00:00:00Z', updatedAt: '2026-09-01T00:00:00Z' } as Draft
  api.deleteDraft.mockResolvedValue(undefined)
  renderDrafts([draft])

  expect(screen.getByText('Persisted draft')).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Discard draft' }))
  expect(screen.getByRole('dialog')).toBeVisible()
  await user.click(screen.getByRole('button', { name: /^Discard$/ }))
  await waitFor(() => expect(api.deleteDraft).toHaveBeenCalledWith(draft.id, undefined, draft.updatedAt))
})

it.each(['unrelated', 'remoteId', 'clientKey'])('discards only the server issue draft and its linked copy (%s)', async link => {
  const user = userEvent.setup()
  const key = 'flow:issue-draft:user-1:workspace:workspace-1:team-1'
  const draft = { id: 'server-' + link, userId: 'user-1', type: 'issue', title: 'Server issue', body: '',
    clientKey: 'client', metadata: { teamId: 'team-1' }, createdAt: '', updatedAt: '2026-09-03' }
  const original = JSON.stringify({ title: 'Local issue', teamId: 'team-1', updatedAt: '2026-09-01',
    ...(link === 'remoteId' ? { remoteId: draft.id } : link === 'clientKey' ? { clientKey: draft.clientKey } : {}) })
  const older = 'flow:issue-draft:user-1:team-1'
  const other = JSON.stringify({ title: 'Another local issue', teamId: 'team-1', updatedAt: '2026-08-01' })
  localStorage.setItem(older, other)
  localStorage.setItem(key, original)
  try {
    renderDrafts([draft])
    const card = screen.getByText('Server issue').closest('article')!
    expect.soft(screen.queryByText('Local issue') !== null).toBe(link === 'unrelated')
    await user.click(within(card).getByRole('button', { name: 'Discard draft' }))
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Discard' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    expect(api.deleteDraft).toHaveBeenLastCalledWith(draft.id, undefined, draft.updatedAt)
    expect(localStorage.getItem(key)).toBe(link === 'unrelated' ? original : null)
    expect(localStorage.getItem(older)).toBe(other)
  } finally { localStorage.removeItem(key); localStorage.removeItem(older) }
})

it.each(['one', 'all'])('discards a newer local issue copy using the server revision at confirmation (%s)', async mode => {
  const user = userEvent.setup()
  const key = 'flow:issue-draft:user-1:workspace:workspace-1:team-1'
  const draft = { id: 'linked-' + mode, userId: 'user-1', type: 'issue', title: 'Server issue', body: '',
    metadata: { teamId: 'team-1' }, createdAt: '', updatedAt: '2026-09-01T00:00:00.123456789Z' }
  localStorage.setItem(key, JSON.stringify({ title: 'Local issue', teamId: 'team-1', remoteId: draft.id, updatedAt: '2026-09-03T00:00:00.000Z' }))
  try {
    const page = renderDrafts([draft])
    expect(screen.getByText('Local issue')).toBeVisible()
    expect(screen.queryByText(draft.title)).toBeNull()
    await user.click(screen.getByRole('button', { name: mode === 'one' ? 'Discard draft' : 'Discard all' }))
    page.rerender(draftsView([{ ...draft, updatedAt: '2026-09-02T00:00:00Z' }]))
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: mode === 'one' ? 'Discard' : 'Discard all' }))
    if (mode === 'one') expect(api.deleteDraft).toHaveBeenLastCalledWith(draft.id, undefined, draft.updatedAt)
    else expect(api.deleteAllDrafts).toHaveBeenLastCalledWith({ [draft.id]: draft.updatedAt })
    expect(localStorage.getItem(key)).toBeNull()
    expect(screen.queryByRole('dialog')).toBeNull()
  } finally { localStorage.removeItem(key) }
})

it.each(['one', 'all'])('reloads the current text when discarding a stale draft (%s)', async mode => {
  const user = userEvent.setup()
  const { viewer, workspace, issues } = makeBootstrap()
  const draft = { id: 'stale-' + mode, type: 'comment', userId: viewer.id, resourceId: issues[0].id,
    title: '', body: 'Original', createdAt: '', updatedAt: '2026-09-01T00:00:00.123456789Z' } as const
  const current = { ...draft, updatedAt: '2026-09-01T00:00:01Z', body: 'Saved in another tab' }
  const remove = mode === 'one' ? api.deleteDraft : api.deleteAllDrafts
  remove.mockRejectedValueOnce(new ApiError('version conflict', 409))
  if (mode === 'all') writeComposerDraft(draft, workspace.id)
  const page = render(draftsView([draft], viewer, async () => { page.rerender(draftsView([current])) }))
  try {
    await user.click(screen.getByRole('button', { name: mode === 'one' ? 'Discard draft' : 'Discard all' }))
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: mode === 'one' ? 'Discard' : 'Discard all' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    expect(screen.getByText(current.body)).toBeVisible()
    if (mode === 'all') expect(remove).toHaveBeenLastCalledWith({ [draft.id]: draft.updatedAt })
    else expect(remove).toHaveBeenLastCalledWith(draft.id, undefined, draft.updatedAt)
  } finally { localStorage.removeItem(composerDraftKey('comment', draft.resourceId, viewer.id, workspace.id)) }
})

it('shows the newer local draft within the same millisecond', () => {
  const { viewer, workspace, issues } = makeBootstrap()
  const draft = { id: 'precise', userId: viewer.id, resourceId: issues[0].id, type: 'comment', title: '', body: 'Server', createdAt: '', updatedAt: '2026-09-01T00:00:00.123456781Z' } as const
  writeComposerDraft({ ...draft, body: 'Local', updatedAt: '2026-09-01T00:00:00.123456782Z' }, workspace.id)
  try {
    const page = renderDrafts([draft])
    expect(screen.getByRole('document')).toHaveTextContent('Local')
    page.rerender(draftsView([{ ...draft, updatedAt: '2026-09-01T00:00:00.123456783Z' }]))
    expect(screen.getByRole('document')).toHaveTextContent('Server')
  } finally { localStorage.removeItem(composerDraftKey('comment', draft.resourceId, viewer.id, workspace.id)) }
})

it('discards only the revisions shown when confirmation opened', async () => {
  const user = userEvent.setup()
  const draft = { id: 'listed', userId: 'user-1', type: 'issue', title: 'Shown', body: '', createdAt: '', updatedAt: '2026-09-01T00:00:00Z' }
  const page = renderDrafts([draft, { ...draft, id: 'empty', title: '' }])
  await user.click(screen.getByRole('button', { name: 'Discard all' }))
  page.rerender(draftsView([{ ...draft, updatedAt: '2026-09-02T00:00:00Z' }, { ...draft, id: 'added' }]))
  await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Discard all' }))
  expect(api.deleteAllDrafts).toHaveBeenLastCalledWith({ listed: draft.updatedAt })
})

it('clears discarded comments before a loop conflict', async () => {
  const user = userEvent.setup()
  const { viewer, workspace, issues } = makeBootstrap()
  const draft = { id: 'batch-comment', type: 'comment', userId: viewer.id, resourceId: issues[0].id,
    title: '', body: 'Mirrored comment', createdAt: '', updatedAt: '2026-09-01T00:00:00Z' } as const
  const loop: Loop = {
    id: 'batch-loop', name: 'Weekly wrap', status: 'draft', level: 'workspace', triggerType: 'schedule',
    instructions: 'Summarize', connectorIds: [], teamAccess: 'allPublic', allowChangesOutsideTrigger: false,
    allowExternalSync: false, enabled: false, creator: viewer, createdAt: '', updatedAt: draft.updatedAt,
  }
  const key = composerDraftKey('comment', draft.resourceId, viewer.id, workspace.id)
  writeComposerDraft(draft, workspace.id)
  let atLoopDelete: string | null | undefined
  api.deleteLoop.mockImplementationOnce(async () => {
    atLoopDelete = localStorage.getItem(key)
    throw new ApiError('version conflict', 409)
  })
  try {
    const page = render(draftsView([draft], viewer, async () => { page.rerender(draftsView([], viewer, undefined, [loop])) }, [loop]))
    expect(screen.getByText(draft.body)).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Discard all' }))
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Discard all' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    expect(api.deleteAllDrafts).toHaveBeenLastCalledWith({ [draft.id]: draft.updatedAt })
    expect(atLoopDelete).toBeNull()
    expect(screen.queryByText(draft.body)).toBeNull()
    expect(screen.getByText(loop.name)).toBeVisible()
  } finally { localStorage.removeItem(key) }
})

it('stops discarding loop drafts after sign-out during discard all', async () => {
  const user = userEvent.setup()
  const { viewer } = makeBootstrap()
  const loop = { id: 'loop', name: 'Weekly wrap', status: 'draft', creator: viewer, updatedAt: '2026-09-01T00:00:00Z' } as Loop
  api.deleteLoop.mockClear()
  api.deleteAllDrafts.mockClear().mockImplementationOnce(async () => { clearSessionCaches(viewer.id) })
  render(draftsView([], viewer, undefined, [loop]))
  await user.click(screen.getByRole('button', { name: 'Discard all' }))
  await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Discard all' }))
  expect(api.deleteAllDrafts).toHaveBeenCalledOnce()
  expect(api.deleteLoop).not.toHaveBeenCalled()
})

it.each(['one', 'all'])('discards only captured loops still in draft (%s)', async mode => {
  const user = userEvent.setup()
  api.deleteLoop.mockClear()
  const { viewer } = makeBootstrap()
  const loop: Loop = {
    id: 'still-draft', name: 'Weekly wrap', status: 'draft', level: 'workspace', triggerType: 'schedule',
    instructions: 'Summarize', connectorIds: [], teamAccess: 'allPublic', allowChangesOutsideTrigger: false,
    allowExternalSync: false, enabled: false, creator: viewer, createdAt: '', updatedAt: '2026-09-01T00:00:00Z',
  }
  const other = { ...loop, id: 'published' }
  const page = render(draftsView([], viewer, undefined, [loop, other]))
  if (mode === 'one') await user.click(screen.getAllByRole('button', { name: 'Discard draft' })[0])
  else await user.click(screen.getByRole('button', { name: 'Discard all' }))
  page.rerender(draftsView([], viewer, undefined, [loop, { ...other, status: 'published' }, { ...loop, id: 'new' }]))
  await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: mode === 'one' ? 'Discard' : 'Discard all' }))
  expect(api.deleteLoop.mock.calls).toEqual([[loop.id, mode === 'all' ? 'workspace' : undefined, 'draft']])
})

it('omits the sent draft by ID after reload but still lists the next comment', async () => {
  const { announceSessionChange } = await import('@/lib/local-store-db')
  const { composerDraftAutosave, resetDraftAutosaves } = await import('@/lib/draft-autosave')
  const { viewer, workspace, projects } = makeBootstrap()
  const sent: Draft = {
    id: 'posted', userId: viewer.id, type: 'comment', resourceId: projects[0].id, body: 'Posted comment', title: '',
    metadata: { resourceType: 'project' }, createdAt: '2026-09-01T00:00:00Z', updatedAt: '2026-09-01T00:00:00Z',
  }
  try {
    announceSessionChange(viewer.id)
    api.deleteDraft.mockRejectedValueOnce(new Error('lost')).mockRejectedValueOnce(new Error('lost'))
      .mockRejectedValueOnce(new Error('lost')).mockRejectedValueOnce(new Error('lost'))
    vi.useFakeTimers()
    const cleanup = composerDraftAutosave('comment', 'project', projects[0].id, workspace.id, sent).detach().discard(sent.body)
    await vi.advanceTimersByTimeAsync(7_000)
    expect(await cleanup).toBe(false)
    resetDraftAutosaves()
    vi.useRealTimers()
    renderDrafts([sent, { ...sent, id: 'next', body: 'Next comment' }])
    expect(screen.queryByText(sent.body)).toBeNull()
    expect(screen.getByText('Next comment')).toBeVisible()
  } finally { vi.useRealTimers(); announceSessionChange(); sessionStorage.clear() }
})

it('lists an extra issue draft alongside the team draft', () => {
  const prefix = 'flow:issue-draft:user-1:workspace:workspace-1:'
  localStorage.setItem(prefix + 'team-1', JSON.stringify({ title: 'Earlier', teamId: 'team-1' }))
  localStorage.setItem(prefix + 'extra:one', JSON.stringify({ title: 'Later', teamId: 'team-1' }))
  renderDrafts([])
  expect(screen.getByText('Earlier')).toBeVisible()
  expect(screen.getByText('Later')).toBeVisible()
  localStorage.removeItem(prefix + 'team-1')
  localStorage.removeItem(prefix + 'extra:one')
})

it('lists an answer-only draft without showing answers', () => {
  const key = 'flow:issue-draft:user-1:workspace:workspace-1:team-1'
  localStorage.setItem(key, JSON.stringify({ teamId: 'team-1', templateId: 'form', formValues: { steps: 'Private reply' } }))
  try {
    renderDrafts([])
    expect(screen.queryByRole('button', { name: 'Edit draft' })).toBeInTheDocument()
    expect(screen.queryByText('Private reply')).toBeNull()
  } finally { localStorage.removeItem(key) }
})

it('discovers an unsynced issue draft from local storage', () => {
  localStorage.setItem('flow:issue-draft:user-1:team-1', JSON.stringify({ title: 'Offline draft', teamId: 'team-1', description: { markdown: 'Saved locally' }, updatedAt: '2026-09-01T00:00:00Z' }))
  renderDrafts([])
  expect(screen.getByText('Offline draft')).toBeVisible()
  localStorage.removeItem('flow:issue-draft:user-1:workspace:workspace-1:team-1')
})

it('shows separate comment drafts on one issue and discards only the chosen one', async () => {
  const user = userEvent.setup()
  const { viewer, workspace, issues } = makeBootstrap()
  const comment = { type: 'comment', userId: viewer.id, resourceId: issues[0].id, title: '', createdAt: '', updatedAt: '2026-09-01T00:00:00Z' } as const
  const next = { ...comment, id: 'new', body: 'New words' }
  const key = composerDraftKey('comment', comment.resourceId, viewer.id, workspace.id)
  writeComposerDraft(next, workspace.id)
  try {
    renderDrafts([{ ...comment, id: 'earlier', body: 'Previous words' }, next])
    expect(screen.getByText(next.body)).toBeVisible()
    const earlier = screen.getByText('Previous words').closest('article')!
    expect(within(earlier).getByRole('link', { name: 'Edit draft' })).toHaveAttribute('href', expect.stringContaining('?draftId=earlier'))
    expect(within(screen.getByText(next.body).closest('article')!).getByRole('link', { name: 'Edit draft' })).toHaveAttribute('href', expect.stringContaining('?draftId=new'))
    await user.click(within(earlier).getByRole('button', { name: 'Discard draft' }))
    await user.click(screen.getByRole('button', { name: /^Discard$/ }))
    await waitFor(() => expect(api.deleteDraft).toHaveBeenCalledWith('earlier', undefined, comment.updatedAt))
    expect(localStorage.getItem(key)).toContain(next.body)
  } finally { localStorage.removeItem(key) }
})

it('discovers parent-scoped composer drafts from local storage', () => {
  const bootstrap = makeBootstrap()
  const project = bootstrap.projects[0]
  writeComposerDraft({ userId: bootstrap.viewer.id, type: 'project_update', resourceId: project.id, body: 'Unsynced project update', updatedAt: '2026-09-01T00:00:00Z' }, bootstrap.workspace.id)
  render(<MemoryRouter><I18nProvider><WorkspaceOperationsPage data={{ ...bootstrap, drafts: [] }} view="drafts" onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={vi.fn().mockResolvedValue(undefined)} onResumeDraft={vi.fn()} /></I18nProvider></MemoryRouter>)
  expect(screen.getByText('Unsynced project update')).toBeVisible()
  localStorage.removeItem(composerDraftKey('project_update', project.id, bootstrap.viewer.id, bootstrap.workspace.id))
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
  expect(onNavigate).toHaveBeenCalledWith(`/workspace/project/${project.slugId}/activity?draftId=draft-project-comment`)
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
    if (key === target || key === composerDraftKey('comment', 'issue-1', viewer.id, '')) throw new DOMException('Full', 'QuotaExceededError')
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
    expect.soft(readComposerDraft('comment', 'issue-1', 'workspace-1')?.body).toBe('Saved comment')
    page.unmount()
    storage.mockRestore()
    const { ClientStorage } = await import('@/lib/client-storage')
    ClientStorage.clearAllNonAuthData(viewer.id)
    acceptAuthSession({ user: other, memberships: [], expiresAt: '2099-01-01T00:00:00Z' })
    const next = renderDrafts([], other)
    expect(screen.queryByText('Saved issue')).toBeNull()
    expect(screen.queryByText('Saved comment')).toBeNull()
    expect(readComposerDraft('comment', 'issue-1', 'workspace-1')).toBeUndefined()
    next.unmount()
    acceptAuthSession({ user: viewer, memberships: [], expiresAt: '2099-01-01T00:00:00Z' })
    expect(localStorage.getItem(target)).toContain('Saved issue')
    expect(localStorage.getItem(composerDraftKey('comment', 'issue-1', viewer.id, ''))).toContain('Saved comment')
    expect(localStorage.getItem(issue)).toBeNull()
    expect(localStorage.getItem(comment)).toBeNull()
  } finally { storage.mockRestore(); announceSessionChange(); localStorage.clear() }
})

it('does not bring back an earlier draft that was cleared while storage was full', async () => {
  const { acceptAuthSession } = await import('@/lib/api-startup')
  const { clearComposerDraft, readComposerDraft } = await import('@/lib/composer-drafts')
  const { announceSessionChange } = await import('@/lib/local-store-db')
  const { viewer } = makeBootstrap()
  const comment = 'flow:composer-draft:comment:issue-1'
  localStorage.clear()
  localStorage.setItem(comment, JSON.stringify({ updatedAt: '2026-09-01T00:00:00Z', type: 'comment', resourceId: 'issue-1', body: 'Saved comment' }))
  const set = Storage.prototype.setItem
  const storage = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (this: Storage, key, value) {
    if (key === composerDraftKey('comment', 'issue-1', viewer.id, '')) throw new DOMException('Full', 'QuotaExceededError')
    set.call(this, key, value)
  })
  try {
    acceptAuthSession({ user: viewer, memberships: [], expiresAt: '2099-01-01T00:00:00Z' })
    expect(readComposerDraft('comment', 'issue-1', 'workspace-1')?.body).toBe('Saved comment')
    clearComposerDraft('comment', 'issue-1', 'later', 'workspace-1')
    expect(localStorage.getItem(comment)).toContain('Saved comment')
    clearComposerDraft('comment', 'issue-1', viewer.id, 'workspace-1')
    expect(readComposerDraft('comment', 'issue-1', 'workspace-1')).toBeUndefined()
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
  writeComposerDraft({ userId: viewer.id, type: 'initiative_update', resourceId: 'early', body: 'First revision', updatedAt: '2026-08-01T00:00:00Z' }, '')
  localStorage.setItem(comment, JSON.stringify({ ...old, type: 'comment', resourceId: 'issue-1', body: 'Device comment' }))
  localStorage.setItem(conflict, JSON.stringify({ ...old, type: 'project_update', resourceId: 'p', body: 'Older text' }))
  writeComposerDraft({ userId: viewer.id, type: 'project_update', resourceId: 'p', body: 'Newer text', updatedAt: '2026-10-01T00:00:00Z' }, '')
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
    const original = location.href
    history.replaceState(null, '', '/workspace/drafts')
    try { expect(readComposerDraft('comment', 'issue-1', 'workspace-1')?.body).toBe('Device comment') }
    finally { history.replaceState(null, '', original) }
    expect(readComposerDraft('initiative_update', 'early', '')?.body).toBe('Last revision')
    expect(Object.values(localStorage).some(value => value.includes('First revision'))).toBe(true)
    expect(readComposerDraft('project_update', 'p', '')?.body).toBe('Newer text')
    expect(localStorage.getItem(conflict)).toContain('Older text')
    expect(localStorage.getItem(issue)).toBeNull()
    expect(localStorage.getItem(comment)).toBeNull()
    page.unmount()
    await logoutAccount()
    expect(localStorage.getItem('flow:issue-draft:user-1:workspace:workspace-1:team-1')).toContain('Device issue')
    expect(localStorage.getItem(composerDraftKey('comment', 'issue-1', viewer.id, 'workspace-1'))).toContain('Device comment')
    await fetchAuthSession()
    history.replaceState(null, '', '/workspace/drafts')
    try { expect(readComposerDraft('comment', 'issue-1', 'workspace-1')).toBeUndefined() }
    finally { history.replaceState(null, '', original) }
    expect(readComposerDraft('project_update', 'p', '')).toBeUndefined()
    expect(readComposerDraft('initiative_update', 'early', '')).toBeUndefined()
    expect(Object.values(localStorage).some(value => value.includes('First revision'))).toBe(true)
    expect(localStorage.getItem('flow:issue-draft:later:team-1')).toBeNull()
    expect(localStorage.getItem(conflict)).toContain('Older text')
  } finally { vi.unstubAllGlobals(); localStorage.clear() }
})

it('lists local comments and updates only in the workspace that saved them', async () => {
  const { announceSessionChange } = await import('@/lib/local-store-db')
  const { composerDraftAutosave, resetDraftAutosaves } = await import('@/lib/draft-autosave')
  const { readComposerDraft } = await import('@/lib/composer-drafts')
  const { viewer, projects } = makeBootstrap()
  const original = location.href
  localStorage.clear()
  try {
    announceSessionChange(viewer.id)
    history.replaceState(null, '', '/other/issues')
    const save = composerDraftAutosave('comment', 'issue', 'issue_1', 'workspace-2')
    writeComposerDraft({ userId: viewer.id, type: 'project_update', resourceId: projects[0].id, body: 'Other update', updatedAt: '2026-09-01' }, 'workspace-2')
    history.replaceState(null, '', '/workspace/drafts')
    save.hooks.saved!({ id: 'remote', userId: viewer.id, updatedAt: '2026-09-01' } as Draft, { type: 'comment', resourceId: 'issue_1', body: 'Other comment' })
    const page = renderDrafts([])
    expect.soft(screen.queryByText('Other update')).toBeNull()
    expect.soft(screen.queryByText('Other comment')).toBeNull()
    expect.soft(readComposerDraft('comment', 'issue_1', 'workspace-1')).toBeUndefined()
    page.unmount()
    writeComposerDraft({ userId: viewer.id, type: 'comment', resourceId: 'issue_1', body: 'Here', updatedAt: '2026-09-02' }, 'workspace-1')
    renderDrafts([])
    expect(screen.getByText('Here')).toBeVisible()
    history.replaceState(null, '', '/other/issues')
    expect(readComposerDraft('comment', 'issue_1', 'workspace-2')?.body).toBe('Other comment')
  } finally {
    resetDraftAutosaves()
    announceSessionChange()
    history.replaceState(null, '', original)
    localStorage.clear()
  }
})

it('shows older author drafts only for a known parent and retains unresolved text', async () => {
  const { ClientStorage } = await import('@/lib/client-storage')
  const original = location.href
  localStorage.clear()
  try {
    history.replaceState(null, '', '/workspace/drafts')
    for (const resourceId of ['project-1', 'unknown']) {
      localStorage.setItem('flow:composer-draft:owner:user-1:project_update:' + resourceId, JSON.stringify({
        userId: 'user-1', type: 'project_update', resourceId, body: 'Earlier ' + resourceId, updatedAt: '2026-09-01',
      }))
    }
    const old = 'flow:composer-draft:owner:user-1:comment:issue_1'
    localStorage.setItem(old, JSON.stringify({ userId: 'user-1', type: 'comment', resourceId: 'issue_1', id: 'draft_1', body: 'Prior comment' }))
    const page = renderDrafts([])
    expect(screen.getByText('Earlier project-1')).toBeVisible()
    expect.soft(screen.queryByText('Earlier unknown')).toBeNull()
    expect.soft(screen.queryByText('Prior comment')).toBeNull()
    ClientStorage.clearAllNonAuthData()
    expect(Object.values(localStorage).join()).toContain('Earlier unknown')
    expect(localStorage.getItem(old)).toContain('Prior comment')
    page.unmount()
    renderDrafts([{ id: 'draft_1', userId: 'user-1', type: 'comment', resourceId: 'issue_1', title: '', body: 'Server copy', createdAt: '', updatedAt: '' }])
    expect(screen.getByText('Prior comment')).toBeVisible()
    expect(screen.queryByText('Server copy')).toBeNull()
  } finally { history.replaceState(null, '', original); localStorage.clear() }
})

it('recovers a URL-keyed draft by its saved record after a rename and keeps unresolved text through logout', async () => {
  const { ClientStorage } = await import('@/lib/client-storage')
  const old = 'flow:composer-draft:owner:user-1:workspace:old-key:comment:issue_12'
  const draft = { id: 'draft_12', type: 'comment', userId: 'user-1', resourceId: 'issue_12', updatedAt: '2026-09-01', body: 'Old words' }
  localStorage.clear()
  try {
    localStorage.setItem(old, JSON.stringify(draft))
    const page = renderDrafts([])
    expect(screen.queryByText('Old words')).toBeNull()
    page.unmount()
    ClientStorage.clearAllNonAuthData()
    expect.soft(localStorage.getItem(old)).toContain('Old words')
    renderDrafts([{ ...draft, title: '', createdAt: draft.updatedAt, body: 'Server copy' }])
    expect(screen.queryByText('Old words')).toBeVisible()
    expect(localStorage.getItem(old)).toBeNull()
  } finally { localStorage.clear() }
})

it('retains earlier backups when another older copy is handed over to the same workspace', () => {
  const target = composerDraftKey('project_update', 'project-1', 'user-1', 'workspace-1')
  const draft = { userId: 'user-1', type: 'project_update', resourceId: 'project-1' } as const
  localStorage.clear()
  try {
    localStorage.setItem('flow:legacy-draft-backup:' + target, JSON.stringify({ ...draft, body: 'First backup' }))
    writeComposerDraft({ ...draft, body: 'Earlier revision', updatedAt: '2026-08-01' }, 'workspace-1')
    writeComposerDraft({ ...draft, body: 'Latest revision', updatedAt: '2026-09-01' }, '')
    renderDrafts([])
    expect(screen.getByText('Latest revision')).toBeVisible()
    expect(Object.values(localStorage).join()).toContain('Earlier revision')
    expect(Object.values(localStorage).join()).toContain('First backup')
  } finally { localStorage.clear() }
})

it.each(['issue', 'comment'])('discards both copies of an earlier local draft for %s', async kind => {
  const user = userEvent.setup()
  const prefix = kind === 'issue' ? 'flow:issue-draft:user-1:' : 'flow:composer-draft:owner:user-1:'
  const suffix = kind === 'issue' ? 'team-1' : 'comment:issue-1'
  const scope = kind === 'issue' ? 'workspace:' : 'workspace-id:'
  const value = (title: string, updatedAt: string) => JSON.stringify({ userId: 'user-1', teamId: 'team-1', type: kind, resourceId: 'issue-1', title, body: 'Text', updatedAt })
  localStorage.clear()
  try {
    localStorage.setItem(prefix + suffix, value('Older copy', '2026-08-01'))
    localStorage.setItem(prefix + scope + 'workspace-1:' + suffix, value('Recent copy', '2026-09-01'))
    const page = renderDrafts([])
    expect(screen.getByText('Recent copy')).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Discard draft' }))
    await user.click(screen.getByRole('button', { name: /^Discard$/ }))
    await waitFor(() => expect(screen.queryByText('Recent copy')).toBeNull())
    page.unmount()
    renderDrafts([])
    expect(screen.queryByText('Older copy')).toBeNull()
    expect(localStorage.getItem(prefix + suffix)).toBeNull()
  } finally { localStorage.clear() }
})

it('lists earlier local drafts when storage has no room for another copy', () => {
  localStorage.clear()
  localStorage.setItem('flow:issue-draft:user-1:team-1', JSON.stringify({ title: 'Offline issue', teamId: 'team-1' }))
  localStorage.setItem('flow:composer-draft:owner:user-1:comment:issue-1', JSON.stringify({ userId: 'user-1', type: 'comment', resourceId: 'issue-1', body: 'Offline comment' }))
  const storage = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new DOMException('Full', 'QuotaExceededError') })
  try {
    renderDrafts([])
    expect.soft(screen.queryByText('Offline issue')).toBeVisible()
    expect.soft(screen.queryByText('Offline comment')).toBeVisible()
    expect(Object.values(localStorage).join()).toContain('Offline issue')
    expect(Object.values(localStorage).join()).toContain('Offline comment')
  } finally { storage.mockRestore(); localStorage.clear() }
})

it.each(['issue', 'linked issue', 'comment', 'edited issue'])('discards only the displayed copy when another tab migrates the draft during confirmation (%s)', async kind => {
  const user = userEvent.setup()
  const comment = kind === 'comment'
  const source = comment ? composerDraftKey('comment', 'issue-1', 'user-1', '') : 'flow:issue-draft:user-1:team-1'
  const target = comment ? composerDraftKey('comment', 'issue-1', 'user-1', 'workspace-1') : 'flow:issue-draft:user-1:workspace:workspace-1:team-1'
  const draft = { userId: 'user-1', teamId: 'team-1', title: 'Original', body: 'Text', resourceId: 'issue-1',
    type: comment ? 'comment' : 'issue', remoteId: kind === 'linked issue' ? 'saved' : undefined }
  localStorage.clear()
  localStorage.setItem(source, JSON.stringify(draft))
  const full = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new DOMException('Full', 'QuotaExceededError') })
  try {
    renderDrafts([])
    await user.click(screen.getByRole('button', { name: 'Discard draft' }))
    expect(localStorage.getItem(target)).toBeNull()
    full.mockRestore()
    if (kind === 'edited issue') localStorage.setItem(source, JSON.stringify({ ...draft, title: 'Revised' }))
    migrateLocalDrafts('user-1', new Map([[source, target]]))
    expect(localStorage.getItem(source)).toBeNull()
    expect(localStorage.getItem(target)).toContain('migrated')
    await user.click(screen.getByRole('button', { name: /^Discard$/ }))
    if (kind === 'edited issue') expect(localStorage.getItem(target)).toContain('Revised')
    else expect(localStorage.getItem(target)).toBeNull()
  } finally { full.mockRestore(); localStorage.clear() }
})

it('keeps a newer local issue when discarding from a stale card', async () => {
  const user = userEvent.setup()
  const key = 'flow:issue-draft:user-1:workspace:workspace-1:team-1'
  const revision = (title: string) => JSON.stringify({ teamId: 'team-1', title, updatedAt: '2026-09-01' })
  localStorage.clear()
  try {
    localStorage.setItem(key, revision('First version'))
    renderDrafts([])
    expect(screen.getByText('First version')).toBeVisible()
    localStorage.setItem(key, revision('Later revision'))
    await user.click(screen.getByRole('button', { name: 'Discard draft' }))
    await user.click(screen.getByRole('button', { name: /^Discard$/ }))
    expect(localStorage.getItem(key)).toBe(revision('Later revision'))
    expect(screen.getByText('Later revision')).toBeVisible()
  } finally { localStorage.clear() }
})

it.each(['issue', 'comment', 'migrated issue'])('keeps a newer %s saved during discard confirmation', async kind => {
  const user = userEvent.setup()
  const key = kind === 'comment' ? composerDraftKey('comment', 'issue-1', 'user-1', 'workspace-1') : 'flow:issue-draft:user-1:workspace:workspace-1:team-1'
  const revision = (body: string) => JSON.stringify(kind === 'comment'
    ? { userId: 'user-1', type: 'comment', resourceId: 'issue-1', body }
    : { teamId: 'team-1', title: body })
  localStorage.clear()
  try {
    localStorage.setItem(kind === 'migrated issue' ? 'flow:issue-draft:user-1:team-1' : key, revision('First version'))
    renderDrafts([])
    await user.click(screen.getByRole('button', { name: 'Discard draft' }))
    expect(localStorage.getItem(key)).toContain('First version')
    localStorage.setItem(key, revision('Later revision'))
    await user.click(screen.getByRole('button', { name: /^Discard$/ }))
    expect(localStorage.getItem(key)).toBe(revision('Later revision'))
  } finally { localStorage.clear() }
})

it('keeps a revision saved by an older tab during discard confirmation', async () => {
  const user = userEvent.setup()
  const key = 'flow:issue-draft:user-1:team-1'
  localStorage.clear()
  try {
    localStorage.setItem(key, JSON.stringify({ teamId: 'team-1', title: 'First version' }))
    const page = renderDrafts([])
    await user.click(screen.getByRole('button', { name: 'Discard draft' }))
    localStorage.setItem(key, JSON.stringify({ teamId: 'team-1', title: 'Later revision' }))
    await user.click(screen.getByRole('button', { name: /^Discard$/ }))
    expect(localStorage.getItem('flow:issue-draft:user-1:workspace:workspace-1:team-1')).toBeNull()
    page.unmount()
    renderDrafts([])
    expect(screen.getByText('Later revision')).toBeVisible()
  } finally { localStorage.clear() }
})

it('discards uncopied drafts but keeps an unresolved numbered comment', async () => {
  const { readComposerDraft } = await import('@/lib/composer-drafts')
  const { announceSessionChange } = await import('@/lib/local-store-db')
  const user = userEvent.setup()
  const numbered = 'flow:composer-draft:comment:issue_1'
  const issue = 'flow:create-issue-draft:team-1'
  const comment = 'flow:composer-draft:comment:issue-1'
  localStorage.clear()
  try {
    announceSessionChange('user-1')
    localStorage.setItem(issue, JSON.stringify({ teamId: 'team-1', title: 'Original issue' }))
    localStorage.setItem(comment, JSON.stringify({ type: 'comment', resourceId: 'issue-1', body: 'Original comment' }))
    localStorage.setItem(numbered, JSON.stringify({ type: 'comment', resourceId: 'issue_1', body: 'Unresolved comment' }))
    const { keepUncopiedDrafts } = await import('@/test/uncopied-drafts')
    keepUncopiedDrafts('user-1')
    renderDrafts([])
    expect(screen.getByText('Original issue')).toBeVisible()
    expect(screen.getByText('Original comment')).toBeVisible()
    expect(screen.queryByText('Unresolved comment')).toBeNull()
    expect(readComposerDraft('comment', 'issue_1', 'workspace-1')).toBeUndefined()
    await user.click(screen.getByRole('button', { name: 'Discard all' }))
    await user.click(screen.getByRole('button', { name: /^Discard all$/ }))
    await waitFor(() => expect(localStorage.getItem(issue)).toBeNull())
    expect(localStorage.getItem(comment)).toBeNull()
    expect(localStorage.getItem(numbered)).toContain('Unresolved comment')
  } finally { announceSessionChange(); localStorage.clear() }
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
    expect(readComposerDraft('comment', 'issue-1', 'workspace-1')).toBeUndefined()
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
    expect(readComposerDraft('project_update', 'p', 'workspace-1')?.body).toBe('Original')
    const page = renderDrafts([])
    expect(screen.getByText('Original', { selector: 'strong' })).toBeVisible()
    write('Revised')
    localStorage.setItem(comment, JSON.stringify({ type: 'comment', resourceId: 'issue-1', body: 'Later comment' }))
    expect.soft(readComposerDraft('project_update', 'p', 'workspace-1')).toBeUndefined()
    expect.soft(readComposerDraft('comment', 'issue-1', 'workspace-1')).toBeUndefined()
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
    expect.soft(readComposerDraft('project_update', 'p', 'workspace-1')).toBeUndefined()
    expect(readComposerDraft('comment', 'issue-1', 'workspace-1')).toBeUndefined()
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

it('keeps loop discard in the original workspace when the page changes', async () => {
  const user = userEvent.setup()
  const { viewer } = makeBootstrap()
  const loop = { id: 'still-draft', name: 'Weekly wrap', status: 'draft', creator: viewer, updatedAt: '2026-09-01T00:00:00Z' } as Loop
  const real = await vi.importActual<typeof import('@/lib/api')>('@/lib/api')
  api.deleteAllDrafts.mockImplementationOnce(real.deleteAllDrafts)
  api.deleteLoop.mockImplementationOnce(real.deleteLoop)
  const original = location.href
  const keys: (string | null)[] = []
  const fetch = vi.spyOn(globalThis, 'fetch').mockImplementation(async (_url, init) => {
    if (init?.method !== 'DELETE') return Response.json([])
    keys.push(new Headers(init.headers).get('X-Workspace-Key'))
    history.replaceState(null, '', '/other/drafts')
    clearSessionCaches(viewer.id, 'workspace')
    return new Response(null, { status: 204 })
  })
  try {
    history.replaceState(null, '', '/workspace/drafts')
    render(draftsView([], viewer, undefined, [loop]))
    await user.click(screen.getByRole('button', { name: 'Discard all' }))
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Discard all' }))
    expect(keys).toEqual(['workspace', 'workspace'])
  } finally { fetch.mockRestore(); history.replaceState(null, '', original) }
})

it('retires an unchanged discarded copy when the session ends before the receipt', async () => {
  const user = userEvent.setup()
  const { viewer, workspace, issues } = makeBootstrap()
  const draft = { id: 'batch-comment', type: 'comment', userId: viewer.id, resourceId: issues[0].id,
    title: '', body: 'Mirrored comment', createdAt: '', updatedAt: '2026-09-01T00:00:00Z' } as const
  const key = composerDraftKey('comment', draft.resourceId, viewer.id, workspace.id)
  writeComposerDraft(draft, workspace.id)
  let finish!: () => void
  api.deleteAllDrafts.mockImplementationOnce(() => new Promise<void>(resolve => { finish = resolve }))
  try {
    const page = renderDrafts([draft])
    await user.click(screen.getByRole('button', { name: 'Discard all' }))
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Discard all' }))
    expect(api.deleteAllDrafts).toHaveBeenLastCalledWith({ [draft.id]: draft.updatedAt })
    page.unmount()
    clearSessionCaches(viewer.id)
    await act(async () => finish())
    renderDrafts([])
    expect(screen.queryByText(draft.body)).toBeNull()
  } finally { localStorage.removeItem(key) }
})

it('keeps a late loop discard error off the next page', async () => {
  const user = userEvent.setup()
  const { viewer } = makeBootstrap()
  const loop = { id: 'loop', name: 'Weekly wrap', status: 'draft', creator: viewer, updatedAt: '2026-09-01T00:00:00Z' } as Loop
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  try {
    api.deleteLoop.mockClear().mockImplementationOnce(async () => {
      clearSessionCaches(viewer.id)
      throw new Error('Discard refused')
    })
    render(draftsView([], viewer, undefined, [loop]))
    await user.click(screen.getByRole('button', { name: 'Discard all' }))
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Discard all' }))
    expect(api.deleteLoop).toHaveBeenCalledOnce()
    expect(error).not.toHaveBeenCalled()
  } finally { error.mockRestore() }
})
