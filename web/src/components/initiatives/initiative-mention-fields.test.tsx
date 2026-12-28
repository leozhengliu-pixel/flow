import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { Editor } from '@tiptap/core'
import { editorViewport } from '@/test/editor-viewport'
import { beginSessionFlush } from '@/lib/session-cache-registry'
import { announceSessionChange } from '@/lib/local-store-db'
import { clearComposerDraft, writeComposerDraft } from '@/lib/composer-drafts'
import { ClientStorage } from '@/lib/client-storage'
import { DRAFT_AUTOSAVE_DELAY, resetDraftAutosaves } from '@/lib/draft-autosave'
import userEvent from '@testing-library/user-event'
import type { ComponentProps } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mentionFixture, mentionUrls } from '@/components/editor/mentions/mention-fixtures'
import { MentionShell, pasteText, stubEditorEnvironment } from '@/test/mention-host-harness'
import type { Initiative } from '@/types/flow'

const api = vi.hoisted(() => ({
  fetchIssueRecord: vi.fn(), listProjectRecords: vi.fn(), listIssueRecords: vi.fn(),
  createDraft: vi.fn(), updateDraft: vi.fn(), deleteDraft: vi.fn(),
  realtimeClientId: () => 'initiative-field-test',
}))
vi.mock('@/lib/api', async importOriginal => ({ ...(await importOriginal<object>()), ...api }))

import { resetAgentRecordCache } from '@/components/agent/agent-entity-fetch'
import { EditableArea, InitiativeActivity, InlineCommentEditor, InlineUpdateEditor } from './initiative-detail-page'
import { UpdatesFloatingPanel } from './updates-floating-panel'

const data = mentionFixture()
const initiative = data.initiatives[0] as Initiative
const viewer = data.users[0]
const activityProps = (overrides: object) => ({ initiative, initiativeUpdates: [], viewer, users: data.users, display: { updates: true, comments: true, activity: true }, onCreateUpdate: vi.fn(), onComment: vi.fn(), onUpdateInitiativeUpdate: vi.fn(), onDeleteUpdate: vi.fn(), ...overrides }) as unknown as ComponentProps<typeof InitiativeActivity>
const documentLink = '[Launch plan](/workspace/document/plan-abc)'
const projectLink = '[Project one](/workspace/project/project-one/overview)'

beforeEach(() => {
  for (const mock of [api.fetchIssueRecord, api.listProjectRecords, api.listIssueRecords, api.createDraft, api.updateDraft, api.deleteDraft]) mock.mockReset()
  api.listIssueRecords.mockResolvedValue({ items: [], hasMore: false, total: 0 })
  api.createDraft.mockResolvedValue({ id: 'draft-1', updatedAt: '2026-10-01T00:00:00Z' })
  api.updateDraft.mockResolvedValue({ id: 'draft-1', updatedAt: '2026-10-01T00:00:00Z' })
  api.deleteDraft.mockResolvedValue(undefined)
  resetDraftAutosaves()
  localStorage.clear()
  resetAgentRecordCache()
  stubEditorEnvironment()
})
afterEach(() => { vi.unstubAllGlobals() })

/** Types "See @Launch", picks the document, pastes a project URL and waits for both chips. */
async function mention(user: ReturnType<typeof userEvent.setup>, name: string) {
  const box = await screen.findByRole('textbox', { name })
  await user.click(box)
  await user.keyboard('See @Launch')
  await user.click(await screen.findByRole('option', { name: /Launch plan/ }))
  pasteText(box, `${window.location.origin}${mentionUrls.project}`)
  await waitFor(() => expect(document.querySelector('a[data-agent-entity="project"]')).toHaveTextContent('Project one'))
  expect(document.querySelector('a[data-agent-entity="document"]')).toHaveTextContent('Launch plan')
}

describe('initiative activity composer', () => {
  const update = (id: string, body: string, updatedAt: string) => ({
    id, body, updatedAt, type: 'initiative_update', resourceId: initiative.id, title: initiative.name,
    metadata: { resourceType: 'initiative', health: 'onTrack' },
  })
  const first = update('first', 'Shown', '2026-09-01')
  const next = update('next', 'Elsewhere', '2026-10-01')
  const activity = (drafts: typeof first[], onCreateUpdate = vi.fn()) =>
    <MentionShell data={data}><InitiativeActivity {...activityProps({ data, drafts, onCreateUpdate })}/></MentionShell>

  it.for(['comment', 'initiative_update'] as const)('clears the saved %s on pagehide and reopens empty', (type, { onTestFinished }) => {
    announceSessionChange(viewer.id)
    onTestFinished(() => { announceSessionChange() })
    writeComposerDraft({ ...first, type, userId: viewer.id }, data.workspace.id)
    const field = () => screen.getByLabelText(type === 'comment' ? 'Initiative comment' : 'Initiative update') as HTMLElement & { editor: Editor }
    const page = render(activity([{ ...first, type }]))
    expect(field()).toHaveTextContent(first.body)
    act(() => { field().editor.commands.clearContent() })
    expect(screen.getByRole('button', { name: type === 'comment' ? 'Comment' : 'Post update' })).toBeDisabled()
    expect(api.deleteDraft).not.toHaveBeenCalled()
    window.dispatchEvent(new PageTransitionEvent('pagehide'))
    expect(api.deleteDraft).toHaveBeenCalledExactlyOnceWith(first.id, expect.any(String), first.updatedAt, true)
    page.unmount()
    resetDraftAutosaves()
    render(activity([]))
    if (type === 'comment') fireEvent.click(screen.getByRole('tab', { name: 'Comment' }))
    expect(field()).toHaveTextContent(/^$/)
  })

  it.for(['comment', 'initiative_update'] as const)('clears a device-only %s before the first save', (type, { onTestFinished }) => {
    announceSessionChange(viewer.id)
    onTestFinished(() => { announceSessionChange() })
    writeComposerDraft({ ...first, id: undefined, type, userId: viewer.id }, data.workspace.id)
    const field = () => screen.getByLabelText(type === 'comment' ? 'Initiative comment' : 'Initiative update') as HTMLElement & { editor: Editor }
    const page = render(activity([]))
    expect(field()).toHaveTextContent(first.body)
    act(() => { field().editor.commands.clearContent() })
    window.dispatchEvent(new PageTransitionEvent('pagehide'))
    page.unmount()
    resetDraftAutosaves()
    render(activity([]))
    if (type === 'comment') fireEvent.click(screen.getByRole('tab', { name: 'Comment' }))
    expect(api.createDraft).not.toHaveBeenCalled()
    expect(api.updateDraft).not.toHaveBeenCalled()
    expect(api.deleteDraft).not.toHaveBeenCalled()
    expect(field()).toHaveTextContent(/^$/)
  })

  it.for(['comment', 'initiative_update'])('clears the %s after its first save answers', async (type, { onTestFinished }) => {
    vi.useFakeTimers()
    onTestFinished(() => { vi.useRealTimers() })
    let finish!: () => void
    api.createDraft.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ ...first, type }) }))
    render(activity([]))
    if (type === 'comment') fireEvent.click(screen.getByRole('tab', { name: 'Comment' }))
    const field = screen.getByLabelText(type === 'comment' ? 'Initiative comment' : 'Initiative update') as HTMLElement & { editor: Editor }
    act(() => { field.editor.commands.setContent('<p>First</p>') })
    await act(() => vi.advanceTimersByTimeAsync(DRAFT_AUTOSAVE_DELAY))
    expect(api.createDraft).toHaveBeenCalledOnce()
    act(() => { field.editor.commands.clearContent() })
    await act(() => vi.advanceTimersByTimeAsync(DRAFT_AUTOSAVE_DELAY))
    expect(api.deleteDraft).not.toHaveBeenCalled()
    await act(async () => { finish() })
    expect(api.deleteDraft).toHaveBeenCalledExactlyOnceWith(first.id, expect.any(String), first.updatedAt)
  })

  it('keeps the composer intact while editing a published update', async () => {
    const props = activityProps({ drafts: [first], initiativeUpdates: [{ id: 'published', body: 'Old', health: 'onTrack', createdAt: '2026-10-01', user: viewer }] })
    render(<MentionShell data={data}><InitiativeActivity {...props}/></MentionShell>)
    await userEvent.click(screen.getByRole('button', { name: 'Update actions' }))
    await userEvent.click(await screen.findByRole('menuitem', { name: 'Edit update' }))
    expect(screen.getByLabelText('Edit initiative update')).toHaveTextContent('Old')
    expect(screen.getByLabelText('Initiative update')).toHaveTextContent('Shown')
  })

  it.each(['comment', 'initiative_update'])('selects the newer %s within one millisecond', type => {
    const newer = { ...next, type, updatedAt: '2026-10-01T12:00:00.123456789Z' }
    const older = { ...first, type, updatedAt: '2026-10-01T12:00:00.123456788Z' }
    render(activity([newer, older]))
    const field = screen.getByLabelText(type === 'comment' ? 'Initiative comment' : 'Initiative update')
    expect(field).toHaveTextContent(newer.body)
  })

  it('opens the linked draft before a newer initiative update', async ({ onTestFinished }) => {
    const original = location.href
    onTestFinished(() => history.replaceState(null, '', original))
    history.replaceState(null, '', '?draftId=first')
    render(activity([next, first]))
    expect(screen.getByLabelText('Initiative update')).toHaveTextContent('Shown')
  })

  it.for(['comment', 'initiative_update'])('returns to the linked %s when another draft is newer', async (type, { onTestFinished }) => {
    const original = location.href
    onTestFinished(() => history.replaceState(null, '', original))
    history.replaceState(null, '', '?draftId=first')
    const [current, other] = type === 'comment' ? ['Comment', 'Update'] : ['Update', 'Comment']
    const sibling = { ...next, type }
    const page = render(activity([sibling, { ...first, type }]))
    fireEvent.click(screen.getByRole('tab', { name: other }))
    expect(screen.getByLabelText('Initiative ' + other.toLowerCase())).toHaveTextContent(/^$/)
    page.rerender(activity([sibling, { ...first, type, updatedAt: '2026-09-02', body: 'Revised' }]))
    fireEvent.click(screen.getByRole('tab', { name: current }))
    const field = screen.getByLabelText('Initiative ' + current.toLowerCase())
    expect(field).toHaveTextContent('Revised')
    await userEvent.click(field)
    await userEvent.keyboard('!')
    page.unmount()
    expect(api.updateDraft).toHaveBeenCalledExactlyOnceWith(first.id, expect.objectContaining({ body: expect.stringContaining('!') }), expect.any(String))
  })

  it.each(['comment', 'initiative_update'] as const)('opens the server card after leaving a local %s mirror', type => {
    const original = location.href
    announceSessionChange(viewer.id)
    try {
      const draft = { ...first, type }
      const field = () => screen.getByLabelText(type === 'comment' ? 'Initiative comment' : 'Initiative update')
      writeComposerDraft({ ...draft, userId: viewer.id, body: 'Mirror', updatedAt: '2026-08-01' }, data.workspace.id)
      const page = render(activity([]))
      expect(field()).toHaveTextContent('Mirror')
      page.unmount()
      history.replaceState(null, '', '?draftId=' + draft.id)
      render(activity([draft]))
      expect(field()).toHaveTextContent(draft.body)
      expect(api.updateDraft).not.toHaveBeenCalled()
    } finally { history.replaceState(null, '', original); announceSessionChange() }
  })

  it('edits the newer card after typing and undoing in the local update', async ({ onTestFinished }) => {
    const original = location.href
    announceSessionChange(viewer.id)
    onTestFinished(() => { history.replaceState(null, '', original); announceSessionChange() })
    const user = userEvent.setup()
    writeComposerDraft({ ...first, type: 'initiative_update', userId: viewer.id, body: 'Mirror', updatedAt: '2026-08-01' }, data.workspace.id)
    const field = () => screen.getByLabelText('Initiative update')
    const page = render(activity([]))
    await user.click(field())
    await user.keyboard('!')
    expect(field()).toHaveTextContent('!')
    await user.keyboard('{Backspace}')
    expect(field()).toHaveTextContent('Mirror')
    page.unmount()
    expect(api.updateDraft).not.toHaveBeenCalled()
    history.replaceState(null, '', '?draftId=' + first.id)
    const reopened = render(activity([first]))
    expect(field()).toHaveTextContent(first.body)
    await user.click(field())
    await user.keyboard('!')
    reopened.unmount()
    expect(api.updateDraft).toHaveBeenCalledExactlyOnceWith(first.id, expect.objectContaining({ body: expect.stringMatching(/^(Shown!|!Shown)$/) }), expect.any(String))
  })

  it.each(['saved', undefined])('opens the linked local comment alongside an update (server ID %s)', async (id) => {
    const original = location.href
    announceSessionChange(viewer.id)
    try {
      const local = { userId: viewer.id, type: 'comment', resourceId: initiative.id, id, body: 'Local note', updatedAt: '2026-10-02' } as const
      writeComposerDraft(local, data.workspace.id)
      history.replaceState(null, '', '?draftId=' + encodeURIComponent(id ?? 'local:comment:' + initiative.id))
      render(activity([next]))
      expect(screen.getByLabelText('Initiative comment')).toHaveTextContent(local.body)
    } finally { history.replaceState(null, '', original); announceSessionChange() }
  })

  it('does not look up or save drafts again while showing an untouched update', async () => {
    announceSessionChange(viewer.id)
    const view = render(activity([first]))
    const keys = vi.spyOn(ClientStorage, 'getKeys')
    try {
      view.rerender(activity([first, next]))
      expect.soft(keys).not.toHaveBeenCalled()
      expect.soft(screen.getByLabelText('Initiative update')).toHaveTextContent('Shown')
      view.unmount()
      expect(api.updateDraft).not.toHaveBeenCalled()
      expect(api.createDraft).not.toHaveBeenCalled()
    } finally { keys.mockRestore(); announceSessionChange() }
  })

  it('posts the focused text even when another tab changes the draft', async () => {
    const post = vi.fn().mockResolvedValue({})
    const view = render(activity([{ ...first, id: 'focused' }], post))
    const field = screen.getByLabelText('Initiative update')
    await userEvent.click(field)
    view.rerender(activity([{ ...next, id: 'focused' }], post))
    expect(field).toHaveTextContent('Shown')
    await userEvent.click(screen.getByRole('button', { name: 'Post update' }))
    expect(post).toHaveBeenCalledWith(initiative.id, expect.objectContaining({ body: 'Shown' }))
  })

  it('binds the newest update on switching back and only saves local edits to its ID', async () => {
    const user = userEvent.setup()
    const view = render(activity([first]))
    await user.click(screen.getByRole('tab', { name: 'Comment' }))
    view.rerender(activity([first, next]))
    await user.click(screen.getByRole('tab', { name: 'Update' }))
    const field = screen.getByLabelText('Initiative update')
    expect(field).toHaveTextContent('Elsewhere')
    await user.click(field)
    await user.keyboard('!')
    view.unmount()
    expect(api.updateDraft).toHaveBeenCalledExactlyOnceWith('next', expect.objectContaining({ body: expect.stringContaining('!') }), expect.any(String))
  })

  it('follows drafts changed elsewhere on tab switch until edited here', async () => {
    const user = userEvent.setup()
    const activity = (body?: string) => {
      const draft = { type: 'comment', resourceId: initiative.id, metadata: { resourceType: 'initiative' } }
      const drafts = body ? [{ ...draft, id: 'older', body: 'Older', updatedAt: '2026-09-01' }, { ...draft, id: 'elsewhere', body, updatedAt: '2026-10-01' }] : []
      return <MentionShell data={data}><InitiativeActivity {...activityProps({ drafts })}/></MentionShell>
    }
    const view = render(activity('Earlier'))
    const tab = (name: string) => user.click(screen.getByRole('tab', { name }))
    const comment = () => screen.getByRole('textbox', { name: 'Initiative comment' })
    expect(comment()).toHaveTextContent('Earlier')
    await tab('Update')
    view.rerender(activity())
    await tab('Comment')
    expect(comment()).not.toHaveTextContent('Earlier')
    await tab('Update')
    view.rerender(activity('Later'))
    await tab('Comment')
    expect(comment()).toHaveTextContent('Later')
    await user.click(comment())
    await user.keyboard('Mine')
    await tab('Update')
    view.rerender(activity('Newest'))
    await tab('Comment')
    expect(comment()).toHaveTextContent('Mine')
  })

  it('reads a local update written and discarded between tab switches', async () => {
    const user = userEvent.setup()
    announceSessionChange(viewer.id)
    try {
      render(<MentionShell data={data}><InitiativeActivity {...activityProps({ data, drafts: [] })}/></MentionShell>)
      const tab = (name: string) => user.click(screen.getByRole('tab', { name }))
      await tab('Comment')
      writeComposerDraft({ userId: viewer.id, type: 'initiative_update', resourceId: initiative.id, body: 'New update', updatedAt: '2026-10-01' }, data.workspace.id)
      await tab('Update')
      expect(screen.getByLabelText('Initiative update')).toHaveTextContent('New update')
      await tab('Comment')
      clearComposerDraft('initiative_update', initiative.id, viewer.id, data.workspace.id)
      await tab('Update')
      expect(screen.getByLabelText('Initiative update')).not.toHaveTextContent('New update')
    } finally { resetDraftAutosaves(); announceSessionChange() }
  })

  it('keeps an initiative comment across tab switches while posting an update', async () => {
    const user = userEvent.setup()
    let posted!: () => void
    const onCreateUpdate = vi.fn(() => new Promise<void>(resolve => { posted = resolve }))
    render(<MentionShell data={data}><InitiativeActivity {...activityProps({ onCreateUpdate })}/></MentionShell>)
    await user.click(await screen.findByRole('textbox', { name: 'Initiative update' }))
    await user.keyboard('Shipped')
    await user.click(screen.getByRole('button', { name: 'Post update' }))
    await user.click(screen.getByRole('tab', { name: 'Comment' }))
    await user.click(await screen.findByRole('textbox', { name: 'Initiative comment' }))
    await user.keyboard('Follow up')
    await user.click(screen.getByRole('tab', { name: 'Update' }))
    await user.click(screen.getByRole('tab', { name: 'Comment' }))
    await act(async () => { posted() })
    expect(screen.getByRole('textbox', { name: 'Initiative comment' })).toHaveTextContent('Follow up')
    await user.click(screen.getByRole('tab', { name: 'Update' }))
    expect(screen.getByRole('textbox', { name: 'Initiative update' })).not.toHaveTextContent('Shipped')
  })

  it('keeps an identical initiative comment while an update posts', async () => {
    const user = userEvent.setup()
    let posted!: () => void
    const onCreateUpdate = vi.fn(() => new Promise<void>(resolve => { posted = resolve }))
    render(<MentionShell data={data}><InitiativeActivity {...activityProps({ onCreateUpdate })}/></MentionShell>)
    await user.click(await screen.findByRole('textbox', { name: 'Initiative update' }))
    await user.keyboard('Shipped')
    await user.click(screen.getByRole('button', { name: 'Post update' }))
    expect(onCreateUpdate).toHaveBeenCalledOnce()
    await user.click(screen.getByRole('tab', { name: 'Comment' }))
    const comment = await screen.findByRole('textbox', { name: 'Initiative comment' })
    await user.click(comment)
    await user.keyboard('Shipped')
    await act(async () => { posted() })
    expect(comment).toHaveTextContent('Shipped')
    expect(screen.getByRole('button', { name: 'Comment' })).toBeEnabled()
  })

  it.each(['comment', 'update'])('deletes the posted initiative %s draft before sign-out', async (kind) => {
    resetDraftAutosaves()
    const draft = { id: 'posted-' + kind, type: kind === 'comment' ? 'comment' : 'initiative_update', resourceId: initiative.id, title: initiative.name, body: 'Shipped', metadata: { resourceType: 'initiative' } }
    let posted!: () => void
    const post = vi.fn(() => new Promise<void>(resolve => { posted = resolve }))
    const props = activityProps({ drafts: [draft], onComment: post, onCreateUpdate: post })
    render(<MentionShell data={data}><InitiativeActivity {...props}/></MentionShell>)
    fireEvent.click(screen.getByRole('button', { name: kind === 'comment' ? 'Comment' : 'Post update' }))
    expect(post).toHaveBeenCalledOnce()
    const logout = beginSessionFlush()
    try {
      expect(api.deleteDraft).not.toHaveBeenCalled()
      await act(async () => { posted() })
      expect(api.deleteDraft).toHaveBeenCalledWith(draft.id, expect.any(String))
      expect(await logout.saved).toBe(true)
    } finally { logout.release(); resetDraftAutosaves() }
  })

  it('posts an update with mentions as markdown links', async () => {
    const user = userEvent.setup()
    const onCreateUpdate = vi.fn().mockResolvedValue({})
    render(<MentionShell data={data}><InitiativeActivity {...activityProps({ onCreateUpdate })}/></MentionShell>)
    await mention(user, 'Initiative update')
    await user.click(screen.getByRole('button', { name: 'Post update' }))
    await waitFor(() => expect(onCreateUpdate).toHaveBeenCalledTimes(1))
    const body = onCreateUpdate.mock.calls[0][1].body as string
    expect(body).toContain(documentLink)
    expect(body).toContain(projectLink)
    await waitFor(() => expect(screen.getByRole('textbox', { name: 'Initiative update' })).not.toHaveTextContent('See'))
  })

  it('posts a comment with Cmd/Ctrl+Enter', async () => {
    const user = userEvent.setup()
    const onComment = vi.fn().mockResolvedValue(undefined)
    render(<MentionShell data={data}><InitiativeActivity {...activityProps({ onComment })}/></MentionShell>)
    await user.click(screen.getByRole('tab', { name: 'Comment' }))
    await user.click(await screen.findByRole('textbox', { name: 'Initiative comment' }))
    await user.keyboard('Nice{Control>}{Enter}{/Control}')
    await waitFor(() => expect(onComment).toHaveBeenCalledWith(initiative.id, 'Nice'))
  })
})

describe('initiative update and comment editors', () => {
  it('saves mentions of an edited update and shows the chips again when it is edited later', async () => {
    const user = userEvent.setup()
    const onSave = vi.fn().mockResolvedValue(undefined)
    const update = { id: 'update-1', body: 'Old', health: 'onTrack', createdAt: '', user: viewer } as never
    const first = render(<MentionShell data={data}><InlineUpdateEditor update={update} onCancel={vi.fn()} onSave={onSave}/></MentionShell>)
    await mention(user, 'Edit initiative update')
    await user.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(onSave).toHaveBeenCalledTimes(1))
    const body = onSave.mock.calls[0][0].body as string
    expect(body).toContain(documentLink)
    expect(body).toContain(projectLink)
    first.unmount()
    render(<MentionShell data={data}><InlineUpdateEditor update={{ ...(update as object), body } as never} onCancel={vi.fn()} onSave={onSave}/></MentionShell>)
    await waitFor(() => expect(document.querySelector('a[data-agent-entity="document"]')).toHaveTextContent('Launch plan'))
  })

  it('saves mentions of an edited comment', async () => {
    const user = userEvent.setup()
    const onSave = vi.fn().mockResolvedValue(undefined)
    const comment = { id: 'comment-1', body: 'Old', createdAt: '', user: viewer, reactions: [] } as never
    render(<MentionShell data={data}><InlineCommentEditor comment={comment} onCancel={vi.fn()} onSave={onSave}/></MentionShell>)
    await mention(user, 'Edit comment')
    await user.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(onSave).toHaveBeenCalledTimes(1))
    expect(onSave.mock.calls[0][0]).toContain(documentLink)
  })
})

describe('initiative description', () => {
  it('commits the markdown with mentions on blur and shows the chips when it is mounted again', async () => {
    const user = userEvent.setup()
    const onCommit = vi.fn()
    const first = render(<MentionShell data={data}><EditableArea label="Initiative description" placeholder="Add description…" value="" onCommit={onCommit}/><button type="button">Elsewhere</button></MentionShell>)
    await mention(user, 'Initiative description')
    await user.click(screen.getByRole('button', { name: 'Elsewhere' }))
    await waitFor(() => expect(onCommit).toHaveBeenCalledTimes(1))
    const saved = onCommit.mock.calls[0][0] as string
    expect(saved).toContain(documentLink)
    expect(saved).toContain(projectLink)
    first.unmount()
    render(<MentionShell data={data}><EditableArea label="Initiative description" value={saved} onCommit={onCommit}/></MentionShell>)
    await waitFor(() => expect(document.querySelector('a[data-agent-entity="document"]')).toHaveTextContent('Launch plan'))
    expect(document.querySelector('a[data-agent-entity="project"]')).toHaveTextContent('Project one')
  })
})

describe('updates floating panel', () => {
  it('opens only the nearby update editors and keeps distant text available', () => {
    const show = editorViewport()
    const mounts = vi.spyOn(Editor.prototype, 'mount')
    const updates = Array.from({ length: 20 }, (_, i) => ({
      id: String(i), initiativeId: initiative.id, body: `**Status ${i}**`, health: 'onTrack' as const,
      createdAt: '2026-10-01T00:00:00Z', user: viewer, comments: [], reactions: {}, attachments: [],
    }))
    try {
      render(<MentionShell data={data}><UpdatesFloatingPanel initiative={initiative} viewer={viewer} updates={updates}
        open onClose={vi.fn()} onOpenActivity={vi.fn()} onCreateUpdate={vi.fn()} onUpdate={vi.fn()}/></MentionShell>)
      const first = screen.getByText('Status 0').closest('article')!
      const last = screen.getByText('Status 19').closest('article')!
      expect(mounts).not.toHaveBeenCalled()
      show([first])
      expect(mounts).toHaveBeenCalledTimes(1)
      expect(last.querySelector('p strong')).toHaveTextContent('Status 19')
      show([last])
      show([first])
      expect(mounts).toHaveBeenCalledTimes(2)
    } finally { mounts.mockRestore() }
  })

  it('posts a new update with mentions as markdown links, and lists posted updates with chips', async () => {
    const user = userEvent.setup()
    const onCreateUpdate = vi.fn().mockResolvedValue({})
    const props = { initiative, viewer, open: true, onClose: vi.fn(), onOpenActivity: vi.fn(), onCreateUpdate, onUpdate: vi.fn() }
    const first = render(<MentionShell data={data}><UpdatesFloatingPanel {...props} updates={[]}/></MentionShell>)
    await user.click(screen.getAllByRole('button', { name: 'New update' })[0])
    await mention(user, 'Initiative update')
    await user.click(screen.getByRole('button', { name: 'Post update' }))
    await waitFor(() => expect(onCreateUpdate).toHaveBeenCalledTimes(1))
    const body = onCreateUpdate.mock.calls[0][1].body as string
    expect(body).toContain(documentLink)
    first.unmount()
    render(<MentionShell data={data}><UpdatesFloatingPanel {...props} updates={[{ id: 'update-1', body, health: 'onTrack', createdAt: '2026-10-01T00:00:00Z', user: viewer } as never]}/></MentionShell>)
    await waitFor(() => expect(document.querySelector('a[data-agent-entity="document"]')).toHaveTextContent('Launch plan'))
  })
})
