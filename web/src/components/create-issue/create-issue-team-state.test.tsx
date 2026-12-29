import { loadStyleRules, testLocalizedStyle } from '@/test/localized-styles'
import dialogStyles from './create-issue-dialog.module.css'
import { act, render, screen, waitFor } from '@testing-library/react'
import { createRef, useImperativeHandle, useLayoutEffect, useState, type Ref } from 'react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { BootstrapData, Draft, Issue, IssueTemplate, Project, Team, TeamSettings, WorkflowState } from '@/types/flow'

const api = vi.hoisted(() => ({ fetchIssueSuggestionPreview: vi.fn(), createDraft: vi.fn(), updateDraft: vi.fn(), deleteDraft: vi.fn(), listIssueRecords: vi.fn() }))
vi.mock('@/lib/api', async importOriginal => ({ ...(await importOriginal<typeof import('@/lib/api')>()), ...api, realtimeClientId: () => 'create-issue-team-state-test' }))

import * as titleEditor from '@/components/issue/issue-title-editor'
import { EntityAgentThread } from '@/components/agent/entity-agent-thread'
import { IssueExplorerSurface } from '@/components/issue-explorer/issue-explorer-surface'
import { createIssueDisplayOptions } from '@/components/my-issues/my-issues-display-defaults'
import { issueTemplateCreateUrl } from '@/lib/issue-templates'
import { toast } from '@/lib/toast'
import { ApiError } from '@/lib/api-client'
import { Shell } from '@/components/settings/mention-field-shell'
import { stubEditorDom } from '@/components/settings/mention-field-test-kit'
import { createIssueShortcutContext, projectCreateIssueContext } from '@/lib/create-issue-shortcut'
import { makeBootstrap, makeIssue, project as baseProject, viewer } from '@/test/fixtures'
import { CreateIssueDialog, type CreateIssueDialogProps } from './create-issue-dialog'
import { useComposerOpen } from './use-composer-open'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { acceptAuthSession } from '@/lib/api-startup'
import { ClientStorage } from '@/lib/client-storage'
import { invalidateLocalStoreResponse, onLocalStoreSessionEnd } from '@/lib/local-store-db'

const state = (id: string, name: string, type: WorkflowState['type'], position: number, over: Partial<WorkflowState> = {}) => ({ id, name, color: '#888888', type, position, ...over }) as WorkflowState
// Workspace statuses, used by teams without a workflow of their own.
const workspaceStates = [state('ws-backlog', 'Backlog', 'backlog', 0), state('ws-todo', 'Todo', 'unstarted', 1), state('ws-progress', 'In Progress', 'started', 2), state('ws-done', 'Done', 'completed', 3)]
// A team with a custom workflow; its configured default is "Ready".
const customStates = [state('cus-triage', 'Intake', 'backlog', 0, { teamId: 'team-custom' }), state('cus-ready', 'Ready', 'unstarted', 1, { teamId: 'team-custom', default: true }), state('cus-review', 'Review', 'started', 2, { teamId: 'team-custom' }), state('cus-shipped', 'Shipped', 'completed', 3, { teamId: 'team-custom' })]
// A second custom workflow, for multi-team projects.
const otherStates = [state('oth-queued', 'Queued', 'unstarted', 0, { teamId: 'team-other' }), state('oth-doing', 'Doing', 'started', 1, { teamId: 'team-other' })]
// A sub-team keeps copies of its statuses but inherits the parent's workflow, so the copies are not valid.
const childCopies = [state('chd-ready', 'Child copy', 'unstarted', 0, { teamId: 'team-child' })]

const team = (id: string, key: string, name: string) => ({ id, key, name, color: '#5e6ad2' }) as Team
const teams = [team('team-custom', 'CUS', 'Custom team'), team('team-other', 'OTH', 'Other team'), team('team-plain', 'PLN', 'Plain team'), team('team-child', 'CHD', 'Child team')]
const settings = (teamId: string, over: Partial<TeamSettings> = {}) => ({ teamId, defaultStateId: '', access: 'public', ...over }) as TeamSettings
const teamSettings = {
  'team-custom': settings('team-custom', { defaultStateId: 'cus-ready' }),
  'team-other': settings('team-other', { defaultStateId: 'oth-queued' }),
  'team-plain': settings('team-plain', { defaultStateId: 'ws-todo' }),
  'team-child': settings('team-child', { defaultStateId: 'chd-ready', inheritWorkflowStatuses: true, parentTeamId: 'team-custom' }),
}
const singleTeamProject = { ...baseProject, id: 'project-single', slugId: 'single-team', name: 'Single team project', teamIds: ['team-custom'] } as Project
const multiTeamProject = { ...baseProject, id: 'project-multi', slugId: 'multi-team', name: 'Multi team project', teamIds: ['team-custom', 'team-other'] } as Project

function workspace(over: Partial<BootstrapData> = {}) {
  return makeBootstrap({
    teams, teamSettings, states: [...workspaceStates, ...customStates, ...otherStates, ...childCopies], cycleSettings: {}, teamMembers: [],
    projects: [singleTeamProject, multiTeamProject], issueTemplates: [], drafts: [], ...over,
  } as unknown as Partial<BootstrapData>)
}

const settle = async () => {
  await waitFor(() => expect(screen.getByLabelText('Issue title')).toHaveFocus())
  await act(() => new Promise<void>(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))))
}

function mount(props: Partial<CreateIssueDialogProps> = {}, data = workspace()) {
  const onCreate = vi.fn().mockResolvedValue(makeIssue() as Issue)
  const view = render(<Shell data={data}><CreateIssueDialog open data={data} onOpenChange={vi.fn()} onCreate={onCreate} {...props}/></Shell>)
  const rerender = (next: BootstrapData) => view.rerender(<Shell data={next}><CreateIssueDialog open data={next} onOpenChange={vi.fn()} onCreate={onCreate} {...props}/></Shell>)
  return { onCreate, rerender, unmount: view.unmount }
}

const statusTrigger = () => screen.getByRole('combobox', { name: 'Change status' })
const teamTrigger = () => screen.getByRole('combobox', { name: 'Set team' })

async function statusOptions(user: ReturnType<typeof userEvent.setup>) {
  await user.click(statusTrigger())
  const names = (await screen.findAllByRole('option', { hidden: true })).map(option => option.textContent?.replace(/\d+$/, '').trim())
  await user.keyboard('{Escape}')
  return names
}

async function chooseTeam(user: ReturnType<typeof userEvent.setup>, name: string) {
  await user.click(teamTrigger())
  await user.click(await screen.findByRole('option', { name: new RegExp(name), hidden: true }))
}

async function chooseStatus(user: ReturnType<typeof userEvent.setup>, name: string) {
  await user.click(statusTrigger())
  await user.click(await screen.findByRole('option', { name: new RegExp(`^${name}`), hidden: true }))
}

async function submit(user: ReturnType<typeof userEvent.setup>, title = 'New work') {
  await user.click(screen.getByLabelText('Issue title'))
  await user.keyboard(title)
  await user.click(screen.getByRole('button', { name: 'Create issue' }))
}

beforeEach(() => {
  localStorage.clear()
  localStorage.setItem('flow:locale', 'en-US')
  for (const mock of Object.values(api)) mock.mockReset()
  api.fetchIssueSuggestionPreview.mockResolvedValue({ suggestions: [] })
  api.listIssueRecords.mockResolvedValue({ items: [], hasMore: false, total: 0 })
  stubEditorDom()
})
afterEach(() => { vi.unstubAllGlobals() })

it.each(['Enter', 'c'])('returns focus to the control active before opening New issue with %s', async key => {
  const user = userEvent.setup()
  const data = workspace()
  function Page() {
    const [open, setOpen] = useState(false)
    return <Shell data={data}>
      <button onClick={() => setOpen(true)}>New issue</button>
      <button onKeyDown={event => { if (event.key === 'c') setOpen(true) }}>Display options</button>
      <CreateIssueDialog open={open} data={data} onOpenChange={setOpen} onCreate={vi.fn()}/>
    </Shell>
  }
  render(<Page/>)
  const previous = screen.getByRole('button', { name: key === 'Enter' ? 'New issue' : 'Display options' })
  act(() => previous.focus())
  await user.keyboard(key === 'Enter' ? '{Enter}' : key)
  await settle()
  await user.keyboard('{Escape}')
  await waitFor(() => expect(previous).toHaveFocus())
})

it('leaves focus for Ask Flow when the chat loads after New issue is suspended', async () => {
  const data = workspace()
  const page = (step: 'closed' | 'issue' | 'loading' | 'chat') => <Shell data={data}>
    <button>New issue</button>
    <CreateIssueDialog open={step !== 'closed'} suspended={step === 'loading' || step === 'chat'}
      data={data} onOpenChange={vi.fn()} onCreate={vi.fn()}/>
    {step === 'chat' && <EntityAgentThread focusComposer mentionData={data} conversationDraftKey="ask"
      messages={[]} input="" onInputChange={vi.fn()} onSubmit={vi.fn()}/>}
  </Shell>
  const view = render(page('closed'))
  act(() => screen.getByRole('button', { name: 'New issue' }).focus())
  view.rerender(page('issue'))
  await settle()
  view.rerender(page('loading'))
  // Let the dialog's deferred close autofocus run before the chat mounts.
  await act(() => new Promise<void>(resolve => setTimeout(resolve, 0)))
  view.rerender(page('chat'))
  await waitFor(() => expect(screen.getByRole('textbox', { name: 'Send a message to Flow Agent' })).toHaveFocus())
})

it.each(['desktop', 'phone'])('returns to the visible New issue button after switching from %s', async from => {
  const user = userEvent.setup()
  const data = workspace()
  function Page() {
    const [open, setOpen] = useState(false)
    return <Shell data={data}>
      <IssueExplorerSurface scopeName={teams[0].name} scopeTeam={teams[0]} activeView="all" viewHref={() => '#'}
        filters={[]} displayOptions={createIssueDisplayOptions()} detailsOpen={false} onFilterToggle={vi.fn()}
        onDisplayOptionsChange={vi.fn()} onDetailsOpenChange={vi.fn()} onNavigateView={vi.fn()}
        onCreateIssue={() => setOpen(true)}>Issues</IssueExplorerSurface>
      <CreateIssueDialog open={open} data={data} onOpenChange={setOpen} onCreate={vi.fn()}/>
    </Shell>
  }
  render(<Page/>)
  const desktop = screen.getByText('New issue').closest('button')!
  const phone = screen.getByLabelText('New issue')
  const [opener, alternate] = from === 'desktop' ? [desktop, phone] : [phone, desktop]
  alternate.style.display = 'none'
  act(() => opener.focus())
  await user.keyboard('{Enter}')
  await settle()
  opener.style.display = 'none'
  alternate.style.display = ''
  await user.keyboard('{Escape}')
  await waitFor(() => expect(alternate).toHaveFocus())
})

it('keeps focus on the status field chosen while Create Issue opens', async () => {
  mount()
  const status = statusTrigger()
  act(() => status.focus())
  expect(status).toHaveFocus()
  await act(async () => {
    for (let frame = 0; frame < 3; frame++) await new Promise(requestAnimationFrame)
  })
  expect(status).toHaveFocus()
})

it.each(['title', 'status'])('returns focus to the issue %s after Escape twice', async field => {
  const user = userEvent.setup()
  mount()
  await settle()
  const title = screen.getByLabelText('Issue title')
  await user.keyboard('Unfinished issue')
  const previous = field === 'title' ? title : statusTrigger()
  act(() => previous.focus())
  const writes = () => [api.createDraft, api.updateDraft, api.deleteDraft].map(mock => mock.mock.calls.length)
  const before = writes()
  await user.keyboard('{Escape}')
  expect(screen.getByRole('button', { name: 'Save' })).toHaveFocus()
  await user.keyboard('{Escape}')
  expect(screen.queryByText('Save to drafts?')).toBeNull()
  await waitFor(() => expect(previous).toHaveFocus())
  expect(writes()).toEqual(before)
  expect(title).toHaveTextContent('Unfinished issue')
  if (field === 'title') {
    await user.keyboard(' continued')
    expect(title).toHaveTextContent('Unfinished issue continued')
  }
})

it('continues typing after clicking outside Save to drafts', async () => {
  const user = userEvent.setup()
  const onOpenChange = vi.fn()
  mount({ onOpenChange })
  await settle()
  const title = screen.getByLabelText('Issue title')
  await user.keyboard('First part{Escape}')
  const confirmation = screen.getByRole('dialog', { name: 'Save to drafts?' })
  await user.click(confirmation.previousElementSibling!)
  expect(confirmation).not.toBeInTheDocument()
  await waitFor(() => expect(title).toHaveFocus())
  await user.keyboard(' continued')
  expect(title).toHaveTextContent('First part continued')
  expect(onOpenChange).not.toHaveBeenCalled()
})

it('returns to the title when the composer itself received focus while the draft prompt closed', async () => {
  const user = userEvent.setup()
  mount()
  await settle()
  const title = screen.getByLabelText('Issue title')
  const composer = title.closest<HTMLElement>('[role="dialog"]')!
  await user.keyboard('First part{Escape}')
  const confirmation = screen.getByRole('dialog', { name: 'Save to drafts?' })
  const received = vi.spyOn(composer, 'focus')
  // The focus trap selects the composer when content disappears inside it before the prompt returns focus.
  const removed = new MutationObserver(() => {
    if (confirmation.isConnected) return
    removed.disconnect()
    composer.focus()
  })
  removed.observe(document.body, { childList: true, subtree: true })
  await user.click(confirmation.previousElementSibling!)
  expect(received).toHaveBeenCalledOnce()
  expect(confirmation).not.toBeInTheDocument()
  await waitFor(() => expect(title).toHaveFocus())
})

it('leaves the title alone when discarding closes the composer', async () => {
  const user = userEvent.setup()
  const view = mount({ onOpenChange: open => { if (!open) view.unmount() } })
  await settle()
  const title = screen.getByLabelText('Issue title')
  await user.keyboard('Unfinished{Escape}')
  const focus = vi.spyOn(title, 'focus')
  await user.click(screen.getByRole('button', { name: 'Discard' }))
  expect(title).not.toBeInTheDocument()
  expect(focus).not.toHaveBeenCalled()
})

it('pauses pending suggestions while the composer is suspended', async () => {
  const data = workspace()
  data.workspaceSettings.featureFlags = { 'triage-intelligence': true }
  const dialog = (suspended: boolean) => <Shell data={data}><CreateIssueDialog open suspended={suspended} data={data} onOpenChange={vi.fn()} onCreate={vi.fn()}/></Shell>
  const view = render(dialog(false))
  await settle()
  const title = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/core').Editor }
  vi.useFakeTimers()
  try {
    act(() => { title.editor.commands.setContent('Edited note') })
    view.rerender(dialog(true))
    await act(() => vi.advanceTimersByTimeAsync(360))
    expect(api.fetchIssueSuggestionPreview).not.toHaveBeenCalled()
    view.rerender(dialog(false))
    await act(() => vi.advanceTimersByTimeAsync(360))
    expect(api.fetchIssueSuggestionPreview).toHaveBeenCalledOnce()
  } finally { vi.useRealTimers() }
})

it('checks the viewer before suggestions', async () => {
  const data = workspace()
  data.workspaceSettings.featureFlags = { 'triage-intelligence': true }
  mount({}, data)
  await settle()
  const title = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/core').Editor }
  const end = vi.fn(() => clearSessionCaches(viewer.id))
  const stop = onLocalStoreSessionEnd(end, () => viewer.id)
  vi.useFakeTimers()
  try {
    for (const id of [viewer.id, 'another']) {
      let finish!: () => void
      const check = vi.fn(() => new Promise<Response>(resolve => { finish = () => resolve(Response.json({ user: { id } })) }))
      vi.stubGlobal('fetch', check)
      api.fetchIssueSuggestionPreview.mockClear()
      act(() => { title.editor.commands.insertContent('Text') })
      window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:viewer', newValue: 'another' }))
      expect(check).toHaveBeenCalledOnce()
      await act(() => vi.advanceTimersByTimeAsync(360))
      expect.soft(api.fetchIssueSuggestionPreview).not.toHaveBeenCalled()
      await act(async () => { finish() })
      expect(api.fetchIssueSuggestionPreview).toHaveBeenCalledTimes(id === viewer.id ? 1 : 0)
    }
    expect(end).toHaveBeenCalledOnce()
  } finally { stop(); vi.useRealTimers() }
})

it('ignores a previous viewer’s draft save', async () => {
  let finish!: () => void
  api.createDraft.mockReturnValueOnce(new Promise(resolve => { finish = () => resolve({ id: 'saved' }) }))
  const onOpenChange = vi.fn()
  const onDraftSaved = vi.fn()
  const view = mount({ onOpenChange, onDraftSaved })
  await settle()
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  await user.keyboard('First draft')
  await user.click(screen.getByRole('button', { name: 'Save draft' }))
  expect(api.createDraft).toHaveBeenCalledOnce()
  clearSessionCaches(viewer.id)
  view.rerender(workspace({ viewer: { ...viewer, id: 'another' } }))
  await settle()
  await user.keyboard('Second draft')
  await act(async () => { finish() })
  expect(onOpenChange).not.toHaveBeenCalled()
  expect(onDraftSaved).not.toHaveBeenCalled()
  expect(screen.getByLabelText('Issue title')).toHaveTextContent('Second draft')
})

it('checks the opened issue revision on discard and keeps edits on conflict', async () => {
  const draft: Draft = {
    id: 'draft-1', type: 'issue', userId: viewer.id, title: 'Draft', body: '',
    metadata: { title: 'Draft', teamId: 'team-custom' }, createdAt: '', updatedAt: '2026-09-01T00:00:00.123456781Z',
  }
  const onOpenChange = vi.fn()
  const onDraftDeleted = vi.fn()
  api.deleteDraft.mockRejectedValueOnce(new ApiError('version conflict', 409))
  const view = mount({ draftId: draft.id, onOpenChange, onDraftDeleted }, workspace({ drafts: [draft] }))
  await settle()
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  const title = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/core').Editor }
  act(() => { title.editor.commands.setContent('Draft edited here') })
  await user.click(screen.getByRole('button', { name: 'Discard draft' }))
  view.rerender(workspace({ drafts: [{ ...draft, updatedAt: '2026-09-01T00:00:00.123456782Z' }] }))
  await user.click(screen.getByRole('button', { name: 'Discard' }))
  expect(api.deleteDraft).toHaveBeenCalledExactlyOnceWith(draft.id, undefined, draft.updatedAt)
  expect(onOpenChange).not.toHaveBeenCalled()
  expect(onDraftDeleted).not.toHaveBeenCalled()
  expect(screen.getByRole('alert')).toHaveTextContent('version conflict')
  expect(screen.getByLabelText('Issue title')).toHaveTextContent('Draft edited here')
})

it('detaches the draft on discard conflict before backdrop close', async () => {
  const draft: Draft = {
    id: 'draft-1', type: 'issue', userId: viewer.id, title: 'Draft', body: '',
    metadata: { title: 'Draft', teamId: 'team-custom' }, createdAt: '', updatedAt: '2026-09-01T00:00:00Z',
  }
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  api.deleteDraft.mockRejectedValueOnce(new ApiError('version conflict', 409))
  mount({ draftId: draft.id }, workspace({ drafts: [draft] }))
  await settle()
  await user.keyboard('My edits')
  await user.click(screen.getByRole('button', { name: 'Discard draft' }))
  await user.click(screen.getByRole('button', { name: 'Discard' }))
  expect(screen.getByRole('alert')).toHaveTextContent('version conflict')
  expect(screen.getByLabelText('Issue title')).toHaveTextContent('My edits')
  await user.click(document.querySelector<HTMLElement>('[data-flow-motion="backdrop"]')!)
  expect(api.updateDraft).not.toHaveBeenCalled()
  expect(screen.getByText('Save to drafts?')).toBeVisible()
})

it('keeps a draft after failed discard', async () => {
  const draft: Draft = {
    id: 'draft-1', type: 'issue', userId: viewer.id, title: 'Draft', body: '',
    metadata: { title: 'Draft', teamId: 'team-custom' }, createdAt: '2026-08-01', updatedAt: '2026-08-01',
  }
  const onOpenChange = vi.fn()
  const onDraftDeleted = vi.fn()
  api.deleteDraft.mockRejectedValueOnce(new Error('Offline')).mockResolvedValueOnce(undefined)
  mount({ draftId: draft.id, onOpenChange, onDraftDeleted }, workspace({ drafts: [draft] }))
  await settle()
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  const discard = async () => {
    await user.click(screen.getByRole('button', { name: 'Discard draft' }))
    await user.click(screen.getByRole('button', { name: 'Discard' }))
  }
  await discard()
  expect(api.deleteDraft).toHaveBeenCalledOnce()
  expect(onOpenChange).not.toHaveBeenCalled()
  expect(onDraftDeleted).not.toHaveBeenCalled()
  expect(screen.queryByRole('alert')).toHaveTextContent('Offline')
  expect(screen.getByLabelText('Issue title')).toHaveTextContent('Draft')
  await discard()
  expect(onDraftDeleted).toHaveBeenCalledWith(draft.id)
  expect(onOpenChange).toHaveBeenCalledWith(false)
})

it('moves a saved issue draft immediately and keeps its last copy if storage refuses the move', async () => {
  const original = `flow:issue-draft:${viewer.id}:workspace:workspace-1:team-custom`
  const moved = `flow:issue-draft:${viewer.id}:workspace:workspace-1:team-other`
  mount({ initialTeamId: 'team-custom' })
  await settle()
  vi.useFakeTimers()
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  try {
    const title = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/core').Editor }
    act(() => { title.editor.commands.insertContent('Keep me') })
    await act(() => vi.advanceTimersByTimeAsync(250))
  } finally { vi.useRealTimers() }
  expect(localStorage.getItem(original)).toContain('Keep me')
  await chooseTeam(user, 'Other team')
  expect(localStorage.getItem(original)).toBeNull()
  const saved = localStorage.getItem(moved)
  expect(JSON.parse(saved ?? 'null')).toMatchObject({ title: 'Keep me', teamId: 'team-other' })
  await waitFor(() => expect(screen.queryAllByRole('option', { name: 'Custom team CUS', hidden: true })).toHaveLength(0))
  const storage = vi.spyOn(Storage.prototype, 'setItem')
  try {
    storage.mockImplementation(key => { if (key === original) throw new DOMException('Full', 'QuotaExceededError') })
    await chooseTeam(user, '^Custom team CUS$')
    expect(storage).toHaveBeenCalledWith(original, expect.stringContaining('Keep me'))
    expect(localStorage.getItem(original)).toBeNull()
    expect(localStorage.getItem(moved)).toBe(saved)
  } finally { storage.mockRestore() }
})

it.each(['submit', 'save', 'discard'])('keeps editing after switching to a team with a draft until %s', async action => {
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  const prefix = `flow:issue-draft:${viewer.id}:workspace:workspace-1:`
  const other = JSON.stringify({ title: 'Separate draft', teamId: 'team-other' })
  localStorage.setItem(prefix + 'team-other', other)
  const resumed = action === 'submit'
  if (resumed) localStorage.setItem(prefix + 'team-custom', JSON.stringify({ title: 'Start', teamId: 'team-custom' }))
  if (action === 'discard') localStorage.setItem(prefix + 'team-custom', JSON.stringify({ title: 'Earlier' }))
  const view = mount({ initialTeamId: 'team-custom', draftId: resumed ? 'local:team-custom' : undefined })
  await settle()
  await chooseTeam(user, 'Other team')
  const title = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/core').Editor }
  act(() => { title.editor.commands.insertContent('Later') })
  view.unmount()
  expect(localStorage.getItem(prefix + 'team-other')).toBe(other)
  const key = Object.keys(localStorage).find(key => key.startsWith(prefix) && localStorage.getItem(key)?.includes('Later'))
  expect(key).toBeDefined()
  expect(key!.startsWith(prefix + 'extra:')).toBe(true)
  if (action !== 'discard') expect(localStorage.getItem(prefix + 'team-custom')).toBeNull()
  if (action === 'save') localStorage.removeItem(prefix + 'team-other')
  const slot = key!.slice(prefix.length)
  const onOpenChange = vi.fn()
  api.createDraft.mockResolvedValue({ id: 'saved' })
  mount({ initialTeamId: slot, draftId: 'local:' + slot, onOpenChange })
  await settle()
  expect(screen.getByLabelText('Issue title')).toHaveTextContent('Later')
  expect(teamTrigger()).toHaveTextContent('OTH')
  const reopened = screen.getByLabelText('Issue title') as typeof title
  act(() => { reopened.editor.commands.insertContent(' again') })
  await waitFor(() => expect(localStorage.getItem(key!)).toContain('again'))
  expect(Object.keys(localStorage).filter(item => item.startsWith(prefix + 'extra:'))).toEqual([key])
  if (action === 'save') {
    expect(localStorage.getItem(prefix + 'team-other')).toBeNull()
    localStorage.setItem(prefix + 'team-other', other)
  }
  if (action === 'discard') await user.click(screen.getByRole('button', { name: 'Close' }))
  await user.click(screen.getByRole('button', { name: action === 'discard' ? 'Discard' : action === 'save' ? 'Save draft' : 'Create issue' }))
  await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
  expect(localStorage.getItem(key!)).toBeNull()
  expect(localStorage.getItem(prefix + 'team-other')).toBe(other)
  if (action === 'discard') expect(localStorage.getItem(prefix + 'team-custom')).toContain('Earlier')
})

it('keeps the other team’s local draft when discarding after a switch', async () => {
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  const original = `flow:issue-draft:${viewer.id}:workspace:workspace-1:team-custom`
  const destination = `flow:issue-draft:${viewer.id}:workspace:workspace-1:team-other`
  const other = JSON.stringify({ title: 'Separate draft', teamId: 'team-other' })
  localStorage.setItem(original, JSON.stringify({ title: 'Move me', teamId: 'team-custom' }))
  localStorage.setItem(destination, other)
  mount({ initialTeamId: 'team-custom', draftId: 'local:team-custom' })
  await settle()
  await chooseTeam(user, 'Other team')
  await user.click(screen.getByRole('button', { name: 'Close' }))
  await user.click(screen.getByRole('button', { name: 'Discard' }))
  expect(localStorage.getItem(original)).toBeNull()
  expect(localStorage.getItem(destination)).toBe(other)
})

it('keeps an earlier user draft when switching teams before the first autosave', async () => {
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  const key = `flow:issue-draft:${viewer.id}:team-other`
  const original = JSON.stringify({ title: 'Earlier draft', teamId: 'team-other', updatedAt: '2026-08-01' })
  localStorage.setItem(key, original)
  mount({ initialTeamId: 'team-custom' })
  await settle()
  await chooseTeam(user, 'Other team')
  await user.click(screen.getByLabelText('Issue title'))
  await user.keyboard('New text')
  const prefix = `flow:issue-draft:${viewer.id}:workspace:workspace-1:`
  await waitFor(() => expect(Object.keys(localStorage).some(id => id.startsWith(prefix) && localStorage.getItem(id)?.includes('New text'))).toBe(true))
  expect(localStorage.getItem(prefix + 'team-other')).toBeNull()
  expect(localStorage.getItem(key)).toBe(original)
  await user.click(screen.getByRole('button', { name: 'Close' }))
  await user.click(screen.getByRole('button', { name: 'Discard' }))
  expect(localStorage.getItem(key)).toBe(original)
  expect(Object.keys(localStorage).filter(id => id.startsWith(prefix))).toEqual([])
})

it('saves a new issue while you type although the team has an older local draft', async () => {
  const key = `flow:issue-draft:${viewer.id}:workspace:workspace-1:team-custom`
  localStorage.setItem(key, JSON.stringify({ title: 'Older draft', teamId: 'team-custom' }))
  mount({ initialTeamId: 'team-custom' })
  await settle()
  const title = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/core').Editor }
  act(() => { title.editor.commands.insertContent('Newer text') })
  const extra = key.replace(/team-custom$/, 'extra:')
  await waitFor(() => expect(Object.keys(localStorage).filter(id => id.startsWith(extra)).map(id => localStorage.getItem(id))).toEqual([expect.stringContaining('Newer text')]))
  expect(localStorage.getItem(key)).toContain('Older draft')
})

it.each(['submit', 'discard', 'save'])('clears only the resumed draft after a failed team move on %s', async action => {
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  const original = `flow:issue-draft:${viewer.id}:workspace:workspace-1:team-custom`
  const destination = `flow:issue-draft:${viewer.id}:workspace:workspace-1:team-other`
  const other = JSON.stringify({ title: 'Separate draft', teamId: 'team-other' })
  localStorage.setItem(original, JSON.stringify({ title: 'Move me', teamId: 'team-custom' }))
  const write = localStorage.setItem.bind(localStorage)
  const onOpenChange = vi.fn()
  api.createDraft.mockResolvedValue({ id: 'saved' })
  const storage = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new DOMException('Full', 'QuotaExceededError') })
  try {
    mount({ initialTeamId: 'team-custom', draftId: 'local:team-custom', onOpenChange })
    await settle()
    await chooseTeam(user, 'Other team')
    expect(storage).toHaveBeenCalledWith(destination, expect.stringContaining('Move me'))
    write(destination, other)
    expect(localStorage.getItem(original)).toContain('Move me')
    if (action === 'discard') await user.click(screen.getByRole('button', { name: 'Close' }))
    const name = action === 'discard' ? 'Discard' : action === 'save' ? 'Save draft' : 'Create issue'
    await user.click(screen.getByRole('button', { name }))
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
    expect.soft(localStorage.getItem(original)).toBeNull()
    expect(localStorage.getItem(destination)).toBe(other)
  } finally { storage.mockRestore() }
})

it.each(['submit', 'discard', 'replaced'])('moves only the current issue draft when changing teams before %s', async action => {
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  const key = `flow:issue-draft:${viewer.id}:workspace:workspace-1:team-custom`
  const { onCreate, unmount } = mount({ initialTeamId: 'team-custom' })
  await settle()
  vi.useFakeTimers()
  try {
    const title = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/core').Editor }
    act(() => { title.editor.commands.insertContent('Move me') })
    await act(() => vi.advanceTimersByTimeAsync(250))
  } finally { vi.useRealTimers() }
  expect(localStorage.getItem(key)).toContain('Move me')
  const replaced = JSON.stringify({ title: 'Another draft' })
  if (action === 'replaced') localStorage.setItem(key, replaced)
  await chooseTeam(user, 'Other team')
  if (action === 'discard') {
    await user.click(screen.getByRole('button', { name: 'Close' }))
    await user.click(screen.getByRole('button', { name: 'Discard' }))
  } else {
    await user.click(screen.getByRole('button', { name: 'Create issue' }))
    expect(onCreate).toHaveBeenCalledWith(expect.objectContaining({ teamId: 'team-other', title: 'Move me' }))
  }
  unmount()
  expect(localStorage.getItem(`flow:issue-draft:${viewer.id}:workspace:workspace-1:team-other`)).toBeNull()
  expect(localStorage.getItem(key)).toBe(action === 'replaced' ? replaced : null)
})

it('keeps the last local issue title on leave', async () => {
  const { unmount } = mount({ initialTeamId: 'team-custom' })
  await settle()
  vi.useFakeTimers()
  try {
    const title = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/core').Editor }
    act(() => { title.editor.commands.insertContent('Last') })
    expect(screen.getByLabelText('Issue title')).toHaveTextContent('Last')
    unmount()
    expect(JSON.parse(localStorage.getItem(`flow:issue-draft:${viewer.id}:workspace:workspace-1:team-custom`) ?? 'null')).toMatchObject({ title: 'Last' })
  } finally { vi.useRealTimers() }
})

it('reuses the filled desktop action glyphs alongside the compact controls', async () => {
  mount()
  await settle()
  for (const [label, glyph] of [['Expand', 'openFullPage'], ['Close', 'closeChat'], ['Attach images, files, or videos', 'attach']]) {
    const button = screen.getByRole('button', { name: label })
    expect(button.querySelector(`[data-flow-glyph="${glyph}"]`)).toHaveAttribute('fill', 'currentColor')
    expect(button.querySelector('.lucide')).toBeInTheDocument()
  }
})

it('shows submission progress, retains a refused draft, and keeps its project when creating more', async () => {
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  let rejectCreate!: (error: Error) => void
  const pending = new Promise<Issue>((_resolve, reject) => { rejectCreate = reject })
  const onCreate = vi.fn().mockReturnValueOnce(pending).mockResolvedValueOnce(makeIssue())
  const onOpenChange = vi.fn()
  mount({ initialTeamId: 'team-custom', initialProjectId: singleTeamProject.id, onCreate, onOpenChange })
  await settle()
  await submit(user, 'Project E2E follow-up')

  expect(screen.getByRole('button', { name: 'Creating…' })).toBeDisabled()
  expect(screen.getByLabelText('Issue title')).toHaveTextContent('Project E2E follow-up')
  expect(screen.getByRole('combobox', { name: 'Change project' })).toHaveTextContent(singleTeamProject.name)
  expect(onCreate).toHaveBeenCalledOnce()
  expect(onOpenChange).not.toHaveBeenCalled()

  await act(async () => rejectCreate(new Error('Issue create denied')))
  expect(screen.getByRole('alert')).toHaveTextContent('Issue create denied')
  expect(screen.getByLabelText('Issue title')).toHaveTextContent('Project E2E follow-up')
  await user.click(screen.getByRole('checkbox', { name: 'Create more' }))
  await user.click(screen.getByRole('button', { name: 'Create issue' }))

  expect(onCreate).toHaveBeenLastCalledWith(expect.objectContaining({ title: 'Project E2E follow-up', projectId: singleTeamProject.id, createMore: true }))
  await waitFor(() => expect(screen.getByLabelText('Issue title')).toHaveTextContent(/^$/))
  expect(screen.getByRole('combobox', { name: 'Change project' })).toHaveTextContent(singleTeamProject.name)
  expect(onOpenChange).not.toHaveBeenCalled()
})

it('removes the composer at the create receipt before the app closes it, and shows it again when reopened', async () => {
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  const data = workspace()
  let confirm!: (issue: Issue) => void
  const onCreate = vi.fn().mockReturnValueOnce(new Promise<Issue>(resolve => { confirm = resolve }))
  const onOpenChange = vi.fn()
  const composer = (open: boolean) => <Shell data={data}><CreateIssueDialog open={open} data={data} onOpenChange={onOpenChange} onCreate={onCreate}/></Shell>
  const view = render(composer(true))
  await settle()
  await submit(user, 'Closed at the receipt')
  expect(screen.getByRole('button', { name: 'Creating…' })).toBeDisabled()

  await act(async () => confirm(makeIssue()))
  expect(onOpenChange).toHaveBeenCalledWith(false)
  // The app still holds the composer open here; the composer is already gone instead of playing its exit.
  expect(screen.queryByLabelText('Issue title')).not.toBeInTheDocument()
  expect(screen.queryByRole('button', { name: 'Creating…' })).not.toBeInTheDocument()

  view.rerender(composer(false))
  view.rerender(composer(true))
  expect(await screen.findByLabelText('Issue title')).toHaveTextContent(/^$/)
  expect(screen.getByRole('button', { name: 'Create issue' })).toBeEnabled()
})

// The app's composer host: the receipt closes it as a transition, and V reopens it in fullscreen.
function ComposerHost({ data, onCreate, ref, onCommit }: { data: BootstrapData; onCreate: CreateIssueDialogProps['onCreate']; ref: Ref<{ reopen: () => void }>; onCommit: (open: boolean) => void }) {
  const [open, setOpen, isOpen] = useComposerOpen()
  const [expanded, setExpanded] = useState(false)
  useLayoutEffect(() => onCommit(open), [onCommit, open])
  useImperativeHandle(ref, () => ({
    reopen: () => {
      if (isOpen()) return
      setExpanded(true)
      setOpen(true)
    },
  }), [isOpen, setOpen])
  return <Shell data={data}><CreateIssueDialog open={open} initialExpanded={expanded} data={data} onCreate={onCreate} onOpenChange={next => { setOpen(next); if (!next) setExpanded(false) }}/></Shell>
}

it('reopens the composer when the shortcut arrives before the app has committed the receipt close', async () => {
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  const data = workspace()
  let confirm!: (issue: Issue) => void
  const onCreate = vi.fn().mockReturnValueOnce(new Promise<Issue>(resolve => { confirm = resolve }))
  const host = createRef<{ reopen: () => void }>()
  const committed: boolean[] = []
  const onCommit = (open: boolean) => { committed.push(open) }
  render(<ComposerHost data={data} onCreate={onCreate} ref={host} onCommit={onCommit}/>)
  act(() => host.current!.reopen())
  await settle()
  expect(document.querySelector('[data-flow-motion="create"]')).toHaveAttribute('data-expanded', 'true')
  await submit(user, 'Created before the reopen')

  await act(async () => {
    confirm(makeIssue())
    await new Promise(resolve => setTimeout(resolve, 0))
    // The receipt removed the composer; the app's close is still a pending transition.
    expect(screen.queryByLabelText('Issue title')).not.toBeInTheDocument()
    expect(committed.at(-1)).toBe(true)
    host.current!.reopen()
  })
  expect(committed).toContain(false)
  expect(await screen.findByLabelText('Issue title')).toHaveTextContent(/^$/)
  expect(document.querySelector('[data-flow-motion="create"]')).toHaveAttribute('data-expanded', 'true')
  expect(screen.getByRole('button', { name: 'Create issue' })).toBeEnabled()
})

describe('new issue: the status comes from the target team workflow', () => {
  it('a workspace Todo handed in for a custom-workflow team becomes that team default and is never offered', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    // What the app used to pass for every create entry: the first workspace unstarted status.
    const { onCreate } = mount({ initialTeamId: 'team-custom', initialStateId: 'ws-todo' })
    await settle()
    expect(statusTrigger()).toHaveTextContent(/^Ready$/)
    expect(await statusOptions(user)).toEqual(['Intake', 'Ready', 'Review', 'Shipped'])
    await submit(user)
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-custom', stateId: 'cus-ready' })
  })

  it('an inheriting sub-team uses the parent workflow, not its own copies', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const { onCreate } = mount({ initialTeamId: 'team-child', initialStateId: 'chd-ready' })
    await settle()
    expect(statusTrigger()).toHaveTextContent(/^Ready$/)
    expect(await statusOptions(user)).toEqual(['Intake', 'Ready', 'Review', 'Shipped'])
    await submit(user)
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-child', stateId: 'cus-ready' })
  })

  it('a team without its own workflow uses the workspace statuses and its configured default', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const { onCreate } = mount({ initialTeamId: 'team-plain' })
    await settle()
    expect(statusTrigger()).toHaveTextContent(/^Todo$/)
    expect(await statusOptions(user)).toEqual(['Backlog', 'Todo', 'In Progress', 'Done'])
    await submit(user)
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-plain', stateId: 'ws-todo' })
  })

  it('keeps a valid explicit status and replaces a foreign one with the team default', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const valid = mount({ initialTeamId: 'team-custom', initialStateId: 'cus-review' })
    await settle()
    expect(statusTrigger()).toHaveTextContent(/^Review$/)
    await submit(user)
    await waitFor(() => expect(valid.onCreate).toHaveBeenCalled())
    expect(valid.onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-custom', stateId: 'cus-review' })
  })

  it('a group preset from another team does not leak into the status menu', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const { onCreate } = mount({ initialContext: { teamId: 'team-custom', stateId: 'oth-doing' } })
    await settle()
    expect(statusTrigger()).toHaveTextContent(/^Ready$/)
    expect(await statusOptions(user)).not.toContain('Doing')
    await submit(user)
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-custom', stateId: 'cus-ready' })
  })

  it('a group preset without a team opens in a team whose workflow has that status', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const { onCreate } = mount({ initialContext: { stateId: 'oth-doing' } })
    await settle()
    expect(teamTrigger()).toHaveTextContent('OTH')
    expect(statusTrigger()).toHaveTextContent(/^Doing$/)
    await submit(user)
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-other', stateId: 'oth-doing' })
  })
})

describe('new issue: switching team', () => {
  it('promotes Backlog when a cycle is selected and clears the cycle when Backlog is chosen', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const data = workspace({
      cycles: [{ id: 'next-cycle', teamId: 'team-custom', name: 'Cycle 1', status: 'upcoming', number: 1 } as BootstrapData['cycles'][number]],
      cycleSettings: { 'team-custom': { enabled: true } as BootstrapData['cycleSettings'][string] },
    })
    const { onCreate } = mount({ initialTeamId: 'team-custom', initialStateId: 'cus-triage' }, data)
    await settle()
    const cycle = screen.getByRole('combobox', { name: 'Add to cycle' })
    await user.click(cycle)
    await user.click(await screen.findByRole('option', { name: 'Cycle 1', hidden: true }))
    expect(statusTrigger()).toHaveTextContent(/^Ready$/)
    expect(cycle).toHaveTextContent('Cycle 1')
    await chooseStatus(user, 'Intake')
    expect(cycle).not.toHaveTextContent('Cycle 1')
    await chooseStatus(user, 'Ready')
    await submit(user)
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0].cycleId).toBe('')
  })

  it('selects the new team default when the chosen status is not in its workflow', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const { onCreate } = mount({ initialTeamId: 'team-custom' })
    await settle()
    await chooseStatus(user, 'Review')
    await chooseTeam(user, 'Other team')
    await waitFor(() => expect(statusTrigger()).toHaveTextContent(/^Queued$/))
    expect(await statusOptions(user)).toEqual(['Queued', 'Doing'])
    await submit(user)
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-other', stateId: 'oth-queued' })
  })

  it('keeps a status the new team workflow still has', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const { onCreate } = mount({ initialTeamId: 'team-custom' })
    await settle()
    await chooseStatus(user, 'Review')
    await chooseTeam(user, 'Child team')
    expect(statusTrigger()).toHaveTextContent(/^Review$/)
    await submit(user)
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-child', stateId: 'cus-review' })
  })
})

describe('new issue: templates, drafts and loading', () => {
  const template = (over: Partial<IssueTemplate>) => ({ id: 'tpl', name: 'Template', priority: 0, labelIds: [], creator: viewer, createdAt: '', updatedAt: '', templateType: 'standard', ...over }) as IssueTemplate

  it('applies a template status only when it is valid for the team', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const data = workspace({ issueTemplates: [
      template({ id: 'foreign', name: 'Foreign status', scope: 'team', teamId: 'team-custom', stateId: 'ws-progress' }),
      template({ id: 'valid', name: 'Valid status', scope: 'team', teamId: 'team-custom', stateId: 'cus-review' }),
      template({ id: 'moves', name: 'Moves team', scope: 'workspace', teamId: 'team-other', stateId: 'oth-doing' }),
    ] })
    const { onCreate } = mount({ initialTeamId: 'team-custom' }, data)
    await settle()
    const pick = async (name: string) => {
      await user.click(screen.getByRole('combobox', { name: 'Choose a template' }))
      await user.click(await screen.findByRole('option', { name: new RegExp(name), hidden: true }))
    }
    await pick('Valid status')
    expect(statusTrigger()).toHaveTextContent(/^Review$/)
    await pick('Foreign status')
    await waitFor(() => expect(statusTrigger()).toHaveTextContent(/^Ready$/))
    expect(await statusOptions(user)).not.toContain('In Progress')
    await pick('Moves team')
    await waitFor(() => expect(teamTrigger()).toHaveTextContent('OTH'))
    expect(statusTrigger()).toHaveTextContent(/^Doing$/)
    await submit(user)
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-other', stateId: 'oth-doing' })
  })

  it('submits the team and workflow from a copied template link', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const linked = template({ title: 'Release', scope: 'team', teamId: 'team-other', stateId: 'oth-doing' })
    const data = workspace({ issueTemplates: [linked] })
    const link = new URL(issueTemplateCreateUrl(data, linked))
    const { onCreate } = mount({ initialTemplateId: link.searchParams.get('template')! }, data)
    await settle()
    await submit(user, ' notes')
    expect(onCreate.mock.calls[0][0]).toMatchObject({ templateId: linked.id, teamId: 'team-other', stateId: 'oth-doing' })
  })

  it('a template opened from a link with a foreign status falls back to the team default', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const data = workspace({ issueTemplates: [template({ id: 'linked', name: 'Linked', title: 'Linked', scope: 'team', teamId: 'team-custom', stateId: 'ws-progress' })] })
    const { onCreate } = mount({ initialTeamId: 'team-custom', initialTemplateId: 'linked' }, data)
    await settle()
    await waitFor(() => expect(statusTrigger()).toHaveTextContent(/^Ready$/))
    await submit(user, ' issue')
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-custom', stateId: 'cus-ready' })
  })

  it('a restored local draft with a stale status is corrected for its team', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    localStorage.setItem(`flow:issue-draft:${viewer.id}:workspace:workspace-1:team-custom`, JSON.stringify({ title: 'Saved', teamId: 'team-custom', description: null, stateId: 'ws-todo', priority: 0, estimate: 0, assigneeId: viewer.id, projectId: '', projectMilestoneId: '', cycleId: '', dueDate: '', labelIds: [] }))
    const { onCreate } = mount({ draftId: 'local:team-custom', initialTeamId: 'team-custom' })
    await settle()
    expect(statusTrigger()).toHaveTextContent(/^Ready$/)
    await submit(user, ' draft')
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-custom', stateId: 'cus-ready' })
  })

  it('a restored server draft keeps its valid status in its own team', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const draft = { id: 'draft-1', type: 'issue', title: 'Server draft', body: '', metadata: { title: 'Server draft', teamId: 'team-other', stateId: 'oth-doing' } } as unknown as Draft
    const { onCreate } = mount({ draftId: 'draft-1' }, workspace({ drafts: [draft] } as Partial<BootstrapData>))
    await settle()
    expect(teamTrigger()).toHaveTextContent('OTH')
    expect(statusTrigger()).toHaveTextContent(/^Doing$/)
    await submit(user, ' more')
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-other', stateId: 'oth-doing' })
  })

  it('does not submit before the statuses load, then uses the requested status once they do', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const { onCreate, rerender } = mount({ initialTeamId: 'team-custom', initialStateId: 'cus-review' }, workspace({ states: [] }))
    await settle()
    await submit(user)
    expect(await screen.findByRole('alert')).toHaveTextContent('Statuses are still loading')
    expect(onCreate).not.toHaveBeenCalled()
    rerender(workspace())
    await waitFor(() => expect(statusTrigger()).toHaveTextContent(/^Review$/))
    await user.click(screen.getByRole('button', { name: 'Create issue' }))
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-custom', stateId: 'cus-review' })
  })

  // The workspace statuses are in, the custom team's own statuses arrive later.
  const withoutCustom = (over: Partial<BootstrapData> = {}) => workspace({ states: [...workspaceStates, ...otherStates, ...childCopies], ...over })

  it('restores a requested status once the team statuses arrive after the workspace ones', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const { onCreate, rerender } = mount({ initialTeamId: 'team-custom', initialStateId: 'cus-review' }, withoutCustom())
    await settle()
    // Until then the team looks like it uses the workspace workflow.
    expect(statusTrigger()).toHaveTextContent(/^Todo$/)
    rerender(workspace())
    await waitFor(() => expect(statusTrigger()).toHaveTextContent(/^Review$/))
    await submit(user)
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-custom', stateId: 'cus-review' })
  })

  it('restores a template status once the team statuses arrive', async () => {
    const late = template({ id: 'late', name: 'Late template', title: 'Late', scope: 'team', teamId: 'team-custom', stateId: 'cus-shipped' })
    const { rerender } = mount({ initialTeamId: 'team-custom', initialTemplateId: 'late' }, withoutCustom({ issueTemplates: [late] }))
    await settle()
    expect(statusTrigger()).toHaveTextContent(/^Todo$/)
    rerender(workspace({ issueTemplates: [late] }))
    await waitFor(() => expect(statusTrigger()).toHaveTextContent(/^Shipped$/))
  })

  it('restores a draft status once the team statuses arrive', async () => {
    localStorage.setItem(`flow:issue-draft:${viewer.id}:workspace:workspace-1:team-custom`, JSON.stringify({ title: 'Saved', teamId: 'team-custom', description: null, stateId: 'cus-review', priority: 0, estimate: 0, assigneeId: viewer.id, projectId: '', projectMilestoneId: '', cycleId: '', dueDate: '', labelIds: [] }))
    const { rerender } = mount({ draftId: 'local:team-custom', initialTeamId: 'team-custom' }, withoutCustom())
    await settle()
    expect(statusTrigger()).toHaveTextContent(/^Todo$/)
    rerender(workspace())
    await waitFor(() => expect(statusTrigger()).toHaveTextContent(/^Review$/))
  })

  it('never replaces a status the user picked with the earlier request', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const { onCreate, rerender } = mount({ initialTeamId: 'team-custom', initialStateId: 'cus-review' }, withoutCustom())
    await settle()
    // Picked before the team statuses arrive: that workspace status is then invalid, so the team default wins, not the request.
    await chooseStatus(user, 'Done')
    rerender(workspace())
    await waitFor(() => expect(statusTrigger()).toHaveTextContent(/^Ready$/))
    // Picked once they are in: later data refreshes keep it.
    await chooseStatus(user, 'Shipped')
    rerender(workspace({ states: [...workspaceStates, ...customStates, state('cus-extra', 'Extra', 'started', 4, { teamId: 'team-custom' }), ...otherStates] }))
    await act(() => new Promise<void>(resolve => requestAnimationFrame(() => resolve())))
    expect(statusTrigger()).toHaveTextContent(/^Shipped$/)
    await submit(user)
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-custom', stateId: 'cus-shipped' })
  })

  it('keeps the team default when the request is still invalid after the team statuses arrive', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const { onCreate, rerender } = mount({ initialTeamId: 'team-custom', initialStateId: 'oth-doing' }, withoutCustom())
    await settle()
    rerender(workspace())
    await waitFor(() => expect(statusTrigger()).toHaveTextContent(/^Ready$/))
    await submit(user)
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-custom', stateId: 'cus-ready' })
  })

  it('does not submit for a team that has no usable status', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    // Only team workflows exist, so a team without its own has nothing to use.
    const { onCreate } = mount({ initialTeamId: 'team-plain' }, workspace({ states: [...customStates, ...otherStates] }))
    await settle()
    await submit(user)
    expect(await screen.findByRole('alert')).toHaveTextContent('Plain team has no status for new issues')
    expect(onCreate).not.toHaveBeenCalled()
  })
})

describe('new issue from a project', () => {
  it('the empty project list entry of a single-team project creates in that team with its default', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const data = workspace()
    const { onCreate } = mount({ initialContext: projectCreateIssueContext(data, singleTeamProject.id), initialProjectId: singleTeamProject.id })
    await settle()
    await submit(user)
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ projectId: singleTeamProject.id, teamId: 'team-custom', stateId: 'cus-ready' })
  })

  it('a status group of the second team in a multi-team project creates in that team', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const data = workspace()
    const { onCreate } = mount({ initialContext: projectCreateIssueContext(data, multiTeamProject.id, undefined, { stateId: 'oth-doing' }), initialProjectId: multiTeamProject.id })
    await settle()
    expect(statusTrigger()).toHaveTextContent(/^Doing$/)
    expect(await statusOptions(user)).toEqual(['Queued', 'Doing'])
    await submit(user)
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ projectId: multiTeamProject.id, teamId: 'team-other', stateId: 'oth-doing' })
  })

  it('the C shortcut on a multi-team project opens in its first team with that team default', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const data = workspace()
    const context = createIssueShortcutContext({ kind: 'project', workspaceSlug: 'workspace', projectSlugId: multiTeamProject.slugId, tab: 'issues' }, data)
    expect(context).toEqual({ projectId: multiTeamProject.id, teamId: 'team-custom' })
    const { onCreate } = mount({ initialContext: context, initialProjectId: multiTeamProject.id })
    await settle()
    expect(await statusOptions(user)).toEqual(['Intake', 'Ready', 'Review', 'Shipped'])
    await submit(user)
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ teamId: 'team-custom', stateId: 'cus-ready' })
  })
})

describe('create issue team picker', () => {
  it('lists a sub-team under its parent as a tree with the team key, like the Team property', async () => {
    const user = userEvent.setup()
    mount()
    await settle()
    await user.click(teamTrigger())
    const rows = await screen.findAllByRole('option', { hidden: true })
    const names = rows.map(row => row.textContent)
    expect(names.indexOf('Child teamCHD')).toBe(names.indexOf('Custom teamCUS') + 1)
    const child = rows[names.indexOf('Child teamCHD')]
    expect(child).toHaveAttribute('data-indent', '1')
    expect(child.querySelector('.property-command-tree-elbow')).not.toBeNull()
    expect(rows[names.indexOf('Custom teamCUS')]).not.toHaveAttribute('data-indent')
  })
})

describe('projectCreateIssueContext', () => {
  const data = workspace()
  it('uses the given team, else the project team whose workflow has the status, else the first project team', () => {
    expect(projectCreateIssueContext(data, multiTeamProject.id)).toMatchObject({ projectId: multiTeamProject.id, teamId: 'team-custom' })
    expect(projectCreateIssueContext(data, multiTeamProject.id, 'milestone-1', { stateId: 'oth-queued' })).toMatchObject({ projectId: multiTeamProject.id, projectMilestoneId: 'milestone-1', teamId: 'team-other', stateId: 'oth-queued' })
    expect(projectCreateIssueContext(data, multiTeamProject.id, undefined, { stateId: 'ws-todo' })).toMatchObject({ teamId: 'team-custom' })
    expect(projectCreateIssueContext(data, multiTeamProject.id, undefined, { teamId: 'team-plain', stateId: 'oth-queued' })).toMatchObject({ teamId: 'team-plain' })
  })
})

it('resumes an earlier issue draft only for its recorded owner', async () => {
  localStorage.setItem('flow:create-issue-draft:team-custom', JSON.stringify({ title: 'Original draft', teamId: 'team-custom' }))
  const { keepUncopiedDrafts } = await import('@/test/uncopied-drafts')
  keepUncopiedDrafts(viewer.id)
  const view = mount({ initialTeamId: 'team-custom', draftId: 'local:team-custom' })
  await settle()
  expect(screen.getByLabelText('Issue title')).toHaveTextContent('Original draft')
  view.rerender(workspace({ viewer: { ...viewer, id: 'another' } }))
  await settle()
  expect(screen.getByLabelText('Issue title')).not.toHaveTextContent('Original draft')
})

it('restores a device issue draft only for the account that wrote it', async () => {
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  const view = mount({ initialTeamId: 'team-custom', draftId: 'local:team-custom' })
  await settle()
  await user.keyboard('Saved on this device')
  await waitFor(() => expect(Object.values(localStorage).some(value => value.includes('Saved on this device'))).toBe(true))
  expect(localStorage.getItem(`flow:issue-draft:${viewer.id}:workspace:workspace-1:team-custom`)).toContain('Saved on this device')
  view.rerender(workspace({ viewer: { ...viewer, id: 'another' } }))
  await settle()
  expect(screen.getByLabelText('Issue title')).not.toHaveTextContent('Saved on this device')
  expect(Object.values(localStorage).some(value => value.includes('Saved on this device'))).toBe(true)
  await user.keyboard('Another account')
  await waitFor(() => expect(localStorage.getItem('flow:issue-draft:another:workspace:workspace-1:team-custom')).toContain('Another account'))
  view.rerender(workspace())
  await settle()
  expect(screen.getByLabelText('Issue title')).toHaveTextContent('Saved on this device')
  expect(screen.getByLabelText('Issue title')).not.toHaveTextContent('Another account')
})

it('keeps local issue drafts separate when two workspaces have the same team reference', async () => {
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  const view = mount({ initialTeamId: 'team-custom', draftId: 'local:team-custom' })
  await settle()
  await user.keyboard('First workspace')
  await waitFor(() => expect(Object.values(localStorage).join()).toContain('First workspace'))
  view.rerender(workspace({ workspace: { ...workspace().workspace, id: 'second', urlKey: 'second' } }))
  await settle()
  expect(screen.getByLabelText('Issue title')).not.toHaveTextContent('First workspace')
  await user.keyboard('Second workspace')
  await waitFor(() => expect(Object.values(localStorage).join()).toContain('Second workspace'))
  view.rerender(workspace())
  await settle()
  expect(screen.getByLabelText('Issue title')).toHaveTextContent('First workspace')
  expect(screen.getByLabelText('Issue title')).not.toHaveTextContent('Second workspace')
})

it('opens an earlier local draft at quota and removes it on submit', async () => {
  const key = `flow:issue-draft:${viewer.id}:team-custom`
  localStorage.setItem(key, JSON.stringify({ title: 'Saved locally', teamId: 'team-custom', stateId: 'cus-ready', labelIds: [] }))
  const storage = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new DOMException('Full', 'QuotaExceededError') })
  try {
    const { onCreate } = mount({ draftId: 'local:team-custom', initialTeamId: 'team-custom' })
    await settle()
    expect(screen.getByLabelText('Issue title')).toHaveTextContent('Saved locally')
    await submit(userEvent.setup({ pointerEventsCheck: 0 }), ' draft')
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    await waitFor(() => expect(localStorage.getItem(key)).toBeNull())
  } finally { storage.mockRestore() }
})

it.each([true, false])('binds issue uploads to the submitting session (switch %s)', async change => {
  let finish!: (issue: Issue) => void
  const pending = new Promise<Issue>(resolve => { finish = resolve })
  const onCreate = vi.fn(() => pending)
  const onUpload = vi.fn(async () => {})
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  const view = mount({ initialTeamId: 'team-custom', onCreate, onUpload })
  await settle()
  const file = new File(['Draft attachment'], 'draft.txt', { type: 'text/plain' })
  await user.upload(document.querySelector<HTMLInputElement>('input[type=file]')!, file)
  expect(screen.getByText(file.name)).toBeInTheDocument()
  await submit(user, 'Attached issue')
  expect(onCreate).toHaveBeenCalledOnce()
  if (change) {
    clearSessionCaches(viewer.id)
    view.rerender(workspace({ viewer: { ...viewer, id: 'another' } }))
  }
  const issue = makeIssue()
  await act(async () => { finish(issue) })
  if (change) {
    expect(onUpload).not.toHaveBeenCalled()
    expect(localStorage.getItem(`flow:issue-draft:${viewer.id}:workspace:workspace-1:team-custom`)).toContain('Attached issue')
  } else expect(onUpload).toHaveBeenCalledWith(issue.id, file)
})

it.each(['expiry', 'switch', 'logout', 'peer logout', 'delayed peer logout'])('handles pending issue edits on %s', async reason => {
  const other = { ...viewer, id: 'another' }
  const login = (user: typeof viewer) => acceptAuthSession({ user, memberships: [], expiresAt: '' })
  login(viewer)
  const late = 'flow:create-issue-draft:team-custom'
  localStorage.setItem(late, JSON.stringify({ title: 'Older tab', teamId: 'team-custom' }))
  const key = `flow:issue-draft:${viewer.id}:workspace:workspace-1:team-custom`
  const view = mount({ initialTeamId: 'team-custom' })
  await settle()
  vi.useFakeTimers()
  const end = vi.fn(() => clearSessionCaches(viewer.id))
  const stop = onLocalStoreSessionEnd(end, () => viewer.id)
  const storage = vi.spyOn(Storage.prototype, 'setItem')
  try {
    const title = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/core').Editor }
    act(() => { title.editor.commands.insertContent('First') })
    await act(() => vi.advanceTimersByTimeAsync(250))
    expect(localStorage.getItem(key)).toContain('First')
    act(() => { title.editor.commands.insertContent(' revision') })
    expect(localStorage.getItem(key)).not.toContain('revision')
    storage.mockClear()
    if (reason === 'expiry') {
      await invalidateLocalStoreResponse('/api/auth/session', new Response(null, { status: 401 }), '')
    } else if (reason === 'switch') {
      vi.stubGlobal('fetch', vi.fn(async () => Response.json({ user: other })))
      await act(async () => { window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:viewer', newValue: other.id })) })
    } else if (reason === 'logout') {
      const { logoutAccount } = await vi.importActual<typeof import('@/lib/api')>('@/lib/api')
      vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 204 })))
      await logoutAccount(() => { end(); view.unmount() })
    } else {
      ClientStorage.clearAllNonAuthData()
      if (reason === 'delayed peer logout') await act(() => vi.advanceTimersByTimeAsync(250))
      window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:session-ended', newValue: 'end' }))
    }
    expect(end).toHaveBeenCalledOnce()
    if (reason !== 'logout') view.unmount()
    await act(() => vi.advanceTimersByTimeAsync(250))
    login(other)
    // Nobody can prove whose text an older tab saved, so signing out removes it.
    if (reason.endsWith('logout')) expect(localStorage.getItem(late)).toBeNull()
    else expect(localStorage.getItem(late)).toContain('Older tab')
    expect(localStorage.getItem('flow:issue-draft:another:team-custom')).toBeNull()
    expect(localStorage.getItem('flow:issue-draft:another:workspace:workspace-1:team-custom')).toBeNull()
    if (reason.endsWith('logout')) {
      expect(storage).not.toHaveBeenCalledWith(key, expect.anything())
      expect(localStorage.getItem(key)).toBeNull()
    } else expect(localStorage.getItem(key)).toContain('First revision')
  } finally { storage.mockRestore(); stop(); vi.useRealTimers() }
})

it.each(['related', 'parent'] as const)('keeps issue follow-ups in the submitting workspace (%s)', async kind => {
  const original = location.href
  const draft: Draft = {
    id: 'draft-1', type: 'issue', userId: viewer.id, title: 'Draft', body: '',
    metadata: { title: 'Draft', teamId: 'team-custom' }, createdAt: '2026-08-01', updatedAt: '2026-08-01',
  }
  const data = workspace({ drafts: [draft] })
  let finish!: (issue: Issue) => void
  const pending = new Promise<Issue>(resolve => { finish = resolve })
  const onCreate = vi.fn(() => pending)
  const link = vi.fn()
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    link(url, new Headers(init.headers).get('X-Workspace-Key'))
    return Response.json(makeIssue())
  })
  try {
    history.replaceState(null, '', '/workspace/my-issues')
    const view = mount({ draftId: draft.id, initialContext: { related: { kind, issueId: 'existing' } }, onCreate }, data)
    await settle()
    await submit(userEvent.setup({ pointerEventsCheck: 0 }), ' linked')
    expect(onCreate).toHaveBeenCalledOnce()
    history.replaceState(null, '', '/other/my-issues')
    view.unmount()
    await act(async () => { finish(makeIssue()) })
    expect.soft(link).toHaveBeenCalledWith('/api/issue-records/existing' + (kind === 'parent' ? '' : '/relations'), 'workspace')
    expect(api.deleteDraft).toHaveBeenCalledWith(draft.id, 'workspace', draft.updatedAt)
  } finally { history.replaceState(null, '', original) }
})

it.each([
  ['link', 'Could not add link'],
  ['upload', 'Issue created, but 1 attachment failed to upload'],
  ['draft deletion', 'Could not discard draft'],
])('finishes creation after failed %s', async (failure, message) => {
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  const draft: Draft = {
    id: 'draft-1', type: 'issue', userId: viewer.id, title: 'Draft', body: '',
    metadata: { title: 'Draft', teamId: 'team-custom' }, createdAt: '2026-08-01', updatedAt: '2026-08-01',
  }
  const error = vi.spyOn(toast, 'error')
  const onUpload = vi.fn(async () => { if (failure === 'upload') throw new Error('Upload failed') })
  const onOpenChange = vi.fn()
  if (failure === 'draft deletion') api.deleteDraft.mockRejectedValueOnce(new Error('Deletion failed'))
  vi.stubGlobal('fetch', async () => Response.json({}, { status: failure === 'link' ? 403 : 200 }))
  try {
    const { onCreate } = mount({
      draftId: draft.id, initialContext: { related: { kind: 'related', issueId: 'existing' } }, onUpload, onOpenChange,
    }, workspace({ drafts: [draft] }))
    await settle()
    await user.upload(document.querySelector<HTMLInputElement>('input[type=file]')!, new File(['Note'], 'note.txt'))
    if (failure === 'draft deletion') await user.click(screen.getByRole('checkbox', { name: 'Create more' }))
    await user.click(screen.getByRole('button', { name: 'Create issue' }))
    if (failure === 'draft deletion') {
      expect(screen.getByLabelText('Issue title')).toHaveTextContent(/^$/)
      await user.click(screen.getByRole('button', { name: 'Create issue' }))
      expect(onOpenChange).not.toHaveBeenCalled()
    } else {
      expect(onOpenChange).toHaveBeenCalledWith(false)
      expect(screen.queryByLabelText('Issue title')).toBeNull()
    }
    expect(onCreate).toHaveBeenCalledOnce()
    expect(onUpload).toHaveBeenCalledOnce()
    expect(api.deleteDraft).toHaveBeenCalledWith(draft.id, 'workspace', draft.updatedAt)
    expect(error).toHaveBeenCalledExactlyOnceWith(message)
  } finally { error.mockRestore() }
})

it('checks the submitted draft revision after upload', async () => {
  const draft: Draft = {
    id: 'draft-1', type: 'issue', userId: viewer.id, title: 'Draft', body: '',
    metadata: { title: 'Draft', teamId: 'team-custom' }, createdAt: '', updatedAt: '2026-09-01T00:00:00Z',
  }
  let finish!: () => void
  const onUpload = vi.fn(() => new Promise<void>(resolve => { finish = resolve }))
  const onDraftDeleted = vi.fn()
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  const view = mount({ draftId: draft.id, onUpload, onDraftDeleted }, workspace({ drafts: [draft] }))
  await settle()
  await user.upload(document.querySelector<HTMLInputElement>('input[type=file]')!, new File(['Note'], 'note.txt'))
  await user.click(screen.getByRole('button', { name: 'Create issue' }))
  expect(onUpload).toHaveBeenCalledOnce()
  expect(api.deleteDraft).not.toHaveBeenCalled()
  view.rerender(workspace({ drafts: [{ ...draft, title: 'Edited elsewhere', updatedAt: '2026-09-02T00:00:00Z' }] }))
  api.deleteDraft.mockRejectedValueOnce(new ApiError('version conflict', 409))
  await act(async () => { finish() })
  expect(api.deleteDraft).toHaveBeenCalledExactlyOnceWith(draft.id, 'workspace', draft.updatedAt)
  expect(onDraftDeleted).not.toHaveBeenCalled()
})

async function beginUpload() {
  let finish!: () => void
  const onUpload = vi.fn(() => new Promise<void>(resolve => { finish = resolve }))
  const onOpenChange = vi.fn()
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  const view = mount({ initialTeamId: 'team-custom', onOpenChange, onUpload })
  await settle()
  await user.upload(document.querySelector<HTMLInputElement>('input[type=file]')!, new File(['First'], 'first.txt'))
  await user.keyboard('First issue')
  const key = `flow:issue-draft:${viewer.id}:workspace:workspace-1:team-custom`
  await waitFor(() => expect(localStorage.getItem(key)).toContain('First issue'))
  await user.click(screen.getByRole('button', { name: 'Create issue' }))
  expect(onUpload).toHaveBeenCalledOnce()
  return { ...view, key, onOpenChange, user, finish: () => act(async () => { finish() }) }
}

it('retires the local draft before upload', async () => {
  const view = await beginUpload()
  expect.soft(localStorage.getItem(view.key)).toBeNull()
  clearSessionCaches(viewer.id)
  view.unmount()
  await view.finish()
  expect(localStorage.getItem(view.key)).toBeNull()
})

it('keeps a created issue out of drafts when its status changes during upload', async () => {
  const view = await beginUpload()
  await chooseStatus(view.user, 'Review')
  expect(statusTrigger()).toHaveTextContent('Review')
  await act(() => new Promise<void>(resolve => setTimeout(resolve, 250)))
  expect.soft(localStorage.getItem(view.key)).toBeNull()
  await view.finish()
  expect(view.onOpenChange).toHaveBeenCalledWith(false)
  expect(localStorage.getItem(view.key)).toBeNull()
})

it('ignores an earlier composer upload', async () => {
  const view = await beginUpload()
  view.rerender(workspace({ workspace: { ...workspace().workspace, id: 'workspace-2', urlKey: 'other' } }))
  await settle()
  await view.user.keyboard('Second issue')
  await view.finish()
  expect(view.onOpenChange).not.toHaveBeenCalled()
  expect(screen.getByLabelText('Issue title')).toHaveTextContent('Second issue')
})

it('keeps a reopened composer', async () => {
  const data = workspace()
  const onOpenChange = vi.fn()
  let finish!: (issue: Issue) => void
  const onCreate = vi.fn(() => new Promise<Issue>(resolve => { finish = resolve }))
  const composer = (open: boolean) => <Shell data={data}><CreateIssueDialog open={open} data={data} onOpenChange={onOpenChange} onCreate={onCreate}/></Shell>
  const view = render(composer(true))
  await settle()
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  await submit(user, 'Earlier')
  view.rerender(composer(false))
  view.rerender(composer(true))
  await settle()
  await user.keyboard('Later')
  await act(async () => { finish(makeIssue()) })
  expect(onOpenChange).not.toHaveBeenCalled()
  expect(screen.getByLabelText('Issue title')).toHaveTextContent('Later')
  await waitFor(() => expect(localStorage.getItem(`flow:issue-draft:${viewer.id}:workspace:workspace-1:team-custom`)).toContain('Later'))
})

it('saves the next issue locally', async () => {
  const draft: Draft = {
    id: 'draft-1', type: 'issue', userId: viewer.id, title: 'Draft', body: '',
    metadata: { title: 'Draft', teamId: 'team-custom' }, createdAt: '2026-08-01', updatedAt: '2026-08-01',
  }
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  mount({ draftId: draft.id }, workspace({ drafts: [draft] }))
  await settle()
  await user.click(screen.getByRole('checkbox', { name: 'Create more' }))
  await user.click(screen.getByRole('button', { name: 'Create issue' }))
  expect(api.deleteDraft).toHaveBeenCalledWith(draft.id, 'workspace', draft.updatedAt)
  await settle()
  await user.keyboard('Next issue')
  expect(screen.queryByLabelText('Discard draft')).toBeNull()
  await waitFor(() => expect(localStorage.getItem(`flow:issue-draft:${viewer.id}:workspace:workspace-1:team-custom`)).toContain('Next issue'))
  await user.click(screen.getByRole('button', { name: 'Close' }))
  expect(api.updateDraft).not.toHaveBeenCalled()
  expect(screen.getByRole('button', { name: 'Discard' })).toBeInTheDocument()
})

it('keeps new issue edits during upload', async () => {
  const view = await beginUpload()
  const title = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/core').Editor }
  act(() => { title.editor.commands.setContent('Next title') })
  await view.user.upload(document.querySelector<HTMLInputElement>('input[type=file]')!, new File(['Next'], 'next.txt'))
  await view.finish()
  expect(view.onOpenChange).not.toHaveBeenCalled()
  expect(screen.getByLabelText('Issue title')).toHaveTextContent('Next title')
  expect(screen.getByText('next.txt')).toBeInTheDocument()
  expect(screen.queryByText('first.txt')).toBeNull()
  await waitFor(() => expect(localStorage.getItem(view.key)).toContain('Next title'))
})

it('keeps new files after upload', async () => {
  const view = await beginUpload()
  await view.user.upload(document.querySelector<HTMLInputElement>('input[type=file]')!, new File(['Next'], 'next.txt'))
  await view.finish()
  expect(view.onOpenChange).not.toHaveBeenCalled()
  expect(screen.getByLabelText('Issue title')).toHaveTextContent(/^$/)
  expect(screen.getByText('next.txt')).toBeInTheDocument()
  expect(screen.queryByText('first.txt')).toBeNull()
})

it('keeps edits made while saving an issue draft', async () => {
  let finish!: () => void
  api.createDraft.mockReturnValueOnce(new Promise(resolve => { finish = () => resolve({ id: 'saved' }) }))
  api.updateDraft.mockResolvedValueOnce({ id: 'saved' })
  const onOpenChange = vi.fn()
  mount({ initialTeamId: 'team-custom', onOpenChange })
  await settle()
  const user = userEvent.setup({ pointerEventsCheck: 0 })
  await user.keyboard('First')
  await user.click(screen.getByRole('button', { name: 'Save draft' }))
  const title = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/core').Editor }
  act(() => { title.editor.commands.setContent('First edit') })
  const key = `flow:issue-draft:${viewer.id}:workspace:workspace-1:team-custom`
  await waitFor(() => expect(localStorage.getItem(key)).toContain('First edit'))
  await act(async () => { finish() })
  expect.soft(onOpenChange).not.toHaveBeenCalled()
  expect(localStorage.getItem(key)).toContain('First edit')
  await user.click(screen.getByRole('button', { name: 'Close' }))
  expect(api.updateDraft).toHaveBeenCalledWith('saved', expect.objectContaining({ title: 'First edit' }))
  expect(onOpenChange).toHaveBeenCalledWith(false)
  expect(localStorage.getItem(key)).toBeNull()
})

it('keeps edits before the create reply', async () => {
  let finish!: (issue: Issue) => void
  const onCreate = vi.fn(() => new Promise<Issue>(resolve => { finish = resolve }))
  const view = mount({ onCreate })
  await settle()
  await submit(userEvent.setup({ pointerEventsCheck: 0 }), 'Earlier')
  const title = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/core').Editor }
  act(() => { title.editor.commands.setContent('Later') })
  await act(async () => { finish(makeIssue()) })
  view.unmount()
  expect(localStorage.getItem(`flow:issue-draft:${viewer.id}:workspace:workspace-1:team-custom`)).toContain('Later')
})

it.each([true, false])('clears the original issue only when resumed (resume %s)', async resume => {
  const key = 'flow:create-issue-draft:team-custom'
  const original = JSON.stringify({ title: 'Original issue', teamId: 'team-custom', labelIds: [] })
  localStorage.setItem(key, original)
  const { keepUncopiedDrafts } = await import('@/test/uncopied-drafts')
  keepUncopiedDrafts(viewer.id)
  const { onCreate } = mount({ initialTeamId: 'team-custom', draftId: resume ? 'local:team-custom' : undefined })
  await settle()
  await submit(userEvent.setup({ pointerEventsCheck: 0 }), 'Work')
  await waitFor(() => expect(onCreate).toHaveBeenCalledWith(expect.objectContaining({ title: resume ? 'Original issueWork' : 'Work' })))
  expect(localStorage.getItem(key)).toBe(resume ? null : original)
})

it('renders the title only once per edit with suggestions disabled', async () => {
  const data = workspace()
  data.workspaceSettings.featureFlags = { 'triage-intelligence': false }
  const titleRender = vi.spyOn(titleEditor, 'IssueTitleEditor')
  try {
    mount({}, data)
    await settle()
    const title = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/core').Editor }
    titleRender.mockClear()
    for (const letter of 'abcd') act(() => { title.editor.commands.insertContent(letter) })
    expect(title).toHaveTextContent('abcd')
    expect(titleRender).toHaveBeenCalledTimes(4)
    expect(api.fetchIssueSuggestionPreview).not.toHaveBeenCalled()
  } finally { titleRender.mockRestore() }
})

testLocalizedStyle('draft controls and description', async t => {
  const draft: Draft = {
    id: 'draft-1', type: 'issue', userId: viewer.id, title: 'Draft', body: 'Description',
    metadata: { title: 'Draft', teamId: 'team-custom' }, createdAt: '', updatedAt: '',
  }
  mount({ draftId: draft.id }, workspace({ drafts: [draft] }))
  await waitFor(() => expect(screen.getByLabelText(t('Issue title'))).toHaveFocus())
  loadStyleRules('components/create-issue/create-issue-dialog.module', '.saveDraft', dialogStyles)
  loadStyleRules('styles/tokens', '[role="dialog"]')
  const discard = screen.getByLabelText(t('Discard draft'))
  expect(getComputedStyle(discard).width).toBe('28px')
  expect(getComputedStyle(discard.querySelector('svg')!).height).toBe('14px')
  const dialog = screen.getByRole('dialog')
  expect(dialog).toHaveAttribute('aria-label', t('Create issue'))
  expect(getComputedStyle(dialog.querySelector('.description-editor p')!).color).toBe('var(--composer-text)')
})

it('uses the shared status names when creating an issue', async ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  mount({ initialTeamId: 'team-custom', initialStateId: 'cus-review' })
  const trigger = screen.getByRole('combobox', { name: '更改状态' })
  expect.soft(trigger).toHaveTextContent('Review')
  await userEvent.click(trigger)
  expect(screen.queryByRole('option', { name: /Review/ })).toBeInTheDocument()
})
