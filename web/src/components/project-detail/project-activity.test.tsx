import { editorViewport } from '@/test/editor-viewport'
import { Editor } from '@tiptap/core'
import type { ComponentProps } from 'react'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, project, viewer } from '@/test/fixtures'
import { MentionShell, pasteText, stubEditorEnvironment } from '@/test/mention-host-harness'
import { mentionFixture, mentionUrls } from '@/components/editor/mentions/mention-fixtures'
import type { AuditLogEntry, Comment, ProjectUpdate } from '@/types/flow'
import { ProjectActivity } from './project-activity'
import { projectUpdateChanges } from './project-update-changes'
import { DRAFT_AUTOSAVE_DELAY, resetDraftAutosaves } from '@/lib/draft-autosave'
import { writeComposerDraft } from '@/lib/composer-drafts'
import { announceSessionChange } from '@/lib/local-store-db'
import { beginSessionFlush } from '@/lib/session-cache-registry'

// Every case renders the same project; each starts from a fresh page, with no draft (autosave or local copy) left from the
// case before: leaving the page saves what is still waiting for the autosave delay.
beforeEach(() => { resetDraftAutosaves(); localStorage.clear() })

const apiMocks = vi.hoisted(() => ({
  listProjectHistory: vi.fn(async () => ({ nodes: [] as unknown[], nextCursor: '', total: 0 })),
  deleteDraft: vi.fn(async () => undefined),
  createDraft: vi.fn(async () => ({ id: 'draft-saved', updatedAt: '2026-09-27T12:00:00.000Z' })),
  updateDraft: vi.fn(async (id: string) => ({ id, updatedAt: '2026-09-27T12:00:00.000Z' })),
  fetchIssueRecord: vi.fn(),
  listProjectRecords: vi.fn(),
  listIssueRecords: vi.fn(async () => ({ items: [], hasMore: false, total: 0 })),
  uploadProjectCommentAttachment: vi.fn(async (_projectId: string, file: File) => ({ id: 'media-1', title: file.name, url: `/uploads/media-1_${file.name}`, contentType: file.type, size: file.size, createdAt: '2026-09-27T12:00:00.000Z' })),
}))
vi.mock('@/lib/api', async importOriginal => ({ ...(await importOriginal<typeof import('@/lib/api')>()), ...apiMocks }))
vi.mock('@/lib/route-pages', () => ({
  AgentChatPanel: ({ autoSubmit, initialPrompt, onClose, onDraft, pageContext }: { autoSubmit?: boolean; initialPrompt?: string; onClose: () => void; onDraft?: (draft: string) => void; pageContext?: { label: string } }) => <div data-testid="agent-panel" data-auto-submit={autoSubmit ? 'true' : undefined}><p>{initialPrompt}</p><span>{pageContext?.label}</span><button onClick={onClose} type="button">Close agent</button>{onDraft && <button onClick={() => onDraft('Agent drafted update')} type="button">Finish draft</button>}</div>,
}))

function activityProps() {
  const data = makeBootstrap()
  return {
    activities: [],
    documents: data.documents,
    drafts: [],
    initiatives: [],
    integrationConnections: [],
    issues: [],
    labelGroups: [],
    labels: [],
    onCommentProject: async () => ({}) as never,
    onCommentProjectUpdate: async () => ({}) as never,
    onConvertMilestone: async () => project,
    onCreateMilestone: async () => ({}) as never,
    onCreateReminder: async () => ({}) as never,
    onCreateResource: async () => ({}) as never,
    onCreateSavedView: async () => ({}) as never,
    onCreateUpdate: async () => ({}) as never,
    onDelete: async () => undefined,
    onDeleteIssues: async () => undefined,
    onDeleteMilestone: async () => undefined,
    onDeleteProjectUpdateAttachment: async () => ({}) as never,
    onDeleteResource: async () => undefined,
    onDeleteSavedView: async () => undefined,
    onDeleteUpdate: async () => undefined,
    onMoveMilestone: async () => undefined,
    onOpenIssue: () => undefined,
    onReorderMilestones: async () => [],
    onReactProjectUpdate: async () => ({}) as never,
    onSetSubscriptionEvents: async () => undefined,
    onTabChange: () => undefined,
    onToggleFavorite: async () => undefined,
    onUpdate: async () => project,
    onUpdateIssue: async () => ({}) as never,
    onUpdateMilestone: async () => ({}) as never,
    onUpdateProjectUpdate: async () => ({}) as never,
    onUpdateResource: async () => ({}) as never,
    onUpdateSavedView: async () => ({}) as never,
    onUploadProjectUpdateAttachment: async () => ({}) as never,
    onCreateIssue: () => undefined,
    onDeleteProjectUpdate: async () => undefined,
    onOpenMilestoneIssues: () => undefined,
    onOpenSavedView: () => undefined,
    onEditSavedView: () => undefined,
    onCreateProjectUpdate: async () => ({}) as never,
    onUpdateProject: async () => project,
    project,
    projectRelations: [],
    projectStatuses: [project.status],
    projectUpdates: [],
    projects: [project],
    savedViews: [],
    tab: 'activity' as const,
    teams: data.teams,
    users: data.users,
    viewer,
  } as unknown as ComponentProps<typeof ProjectActivity>
}

describe('ProjectActivity', () => {
  it('keeps translated update status controls as one horizontal header row', async () => {
    const previousLocale = localStorage.getItem('flow:locale')
    localStorage.setItem('flow:locale', 'zh-CN')
    try {
      const { container } = render(<I18nProvider><ProjectActivity {...activityProps()} /></I18nProvider>)
      const composer = container.querySelector<HTMLElement>('.project-activity__composer')
      await userEvent.click(composer!.querySelector<HTMLButtonElement>('[role="tab"]:last-child')!)
      const header = composer?.querySelector(':scope > header')
      const tablist = header?.querySelector('[role="tablist"]')
      const health = header?.querySelector<HTMLButtonElement>('.project-activity__health')

      expect(composer).toHaveAttribute('data-mode', 'update')
      expect(tablist?.children).toHaveLength(2)
      expect(health).toBeTruthy()
      expect(health?.parentElement).toBe(header)
      expect(health).toHaveClass('is-onTrack')
      expect(health?.querySelector('svg.project-activity__health-icon')).toBeInTheDocument()
      await waitFor(() => expect(health).toHaveTextContent('进展正常'))
      expect(health?.textContent?.trim()).toBe('进展正常')
    } finally {
      if (previousLocale) localStorage.setItem('flow:locale', previousLocale)
      else localStorage.removeItem('flow:locale')
    }
  })

  it('opens on the update composer like the reference, and lists the project creation under the comment composer', async () => {
    const props = activityProps()
    const { container } = render(<I18nProvider><ProjectActivity {...props} project={{ ...props.project, lead: undefined, createdAt: '2026-09-27T12:00:00.000Z' }} /></I18nProvider>)
    const composer = container.querySelector<HTMLElement>('.project-activity__composer')
    expect(composer).toHaveAttribute('data-mode', 'update')
    expect(screen.getByRole('tab', { name: 'Update' })).toHaveAttribute('aria-selected', 'true')
    await userEvent.click(screen.getByRole('tab', { name: 'Comment' }))
    expect(composer).toHaveAttribute('data-mode', 'comment')
    expect(composer?.querySelector('.project-activity__health')).toBeNull()
    expect(screen.getByRole('button', { name: 'Comment' })).toHaveClass('is-submit')
    const feed = container.querySelector('.project-activity__feed')
    expect(feed).toHaveTextContent(`${props.viewer.displayName} created the project`)
    expect(feed?.querySelector('.project-activity__event svg')).toBeInTheDocument()
  })

  it('does not duplicate the creation entry when the API supplies one', () => {
    const props = activityProps()
    const created = { id: 'activity-created', type: 'project.created', createdAt: '2026-09-27T12:00:00.000Z', actor: props.viewer, metadata: {} }
    const { container } = render(<I18nProvider><ProjectActivity {...props} activities={[created] as never} /></I18nProvider>)
    expect(container.querySelectorAll('.project-activity__event')).toHaveLength(1)
  })

  it('names the recorded project creator instead of the lead', () => {
    const props = activityProps()
    const creator = { ...props.viewer, id: 'user-creator', displayName: 'Skyler Anderson', name: 'Skyler Anderson' }
    const { container } = render(<I18nProvider><ProjectActivity {...props} project={{ ...props.project, creatorId: creator.id, creator, createdAt: '2026-09-27T12:00:00.000Z' }} /></I18nProvider>)
    const feed = container.querySelector('.project-activity__feed')
    expect(feed).toHaveTextContent('Skyler Anderson created the project')
    expect(feed).not.toHaveTextContent(`${props.viewer.displayName} created the project`)
  })

  it('groups property-only history by month in chronological order', () => {
    const media = vi.spyOn(window, 'matchMedia').mockReturnValue({ matches: true, addEventListener: vi.fn(), removeEventListener: vi.fn() } as unknown as MediaQueryList)
    const props = activityProps()
    const activities = [
      { id: 'a1', type: 'project.updated', createdAt: '2026-08-02T12:00:00.000Z', actor: props.viewer, metadata: {} },
      { id: 'a2', type: 'project.updated', createdAt: '2026-09-02T12:00:00.000Z', actor: props.viewer, metadata: {} },
    ]
    const { container } = render(<I18nProvider><ProjectActivity {...props} activities={activities as never} project={{ ...props.project, createdAt: '2026-07-20T12:00:00.000Z' }} /></I18nProvider>)
    const feed = container.querySelector('.project-activity__feed')!
    expect(feed.querySelectorAll('h2')).toHaveLength(0)
    expect([...feed.querySelectorAll('.project-activity__month')].map(node => node.textContent)).toEqual(['September', 'August', 'July'])
    expect([...feed.children].map(node => node.classList.contains('project-activity__month') ? node.textContent : 'event')).toEqual(['September', 'event', 'August', 'event', 'July', 'event'])
    expect(feed.querySelectorAll('.project-activity__event')).toHaveLength(3)
    media.mockRestore()
  })

  it('uses the framed editor with the reference app placeholders in both modes and no property diff', async () => {
    const { container } = render(<I18nProvider><ProjectActivity {...activityProps()} /></I18nProvider>)
    const composer = container.querySelector<HTMLElement>('.project-activity__composer')!
    // Like the reference, comment mode shows no placeholder; update mode reads "Write a project update…".
    expect(composer.querySelector('.project-activity__editor [data-placeholder="Leave a comment…"]')).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('tab', { name: 'Update' }))
    await waitFor(() => expect(composer.querySelector('.project-activity__editor [data-placeholder="Write a project update…"]')).toBeInTheDocument())
    expect(composer.querySelector('textarea')).toBeNull()
    expect(composer.querySelector('.project-activity__metadata')).toBeNull()
    expect(composer).not.toHaveTextContent('No priority')
  })

  it('shows Write with Agent and keeps Post update neutral without Cancel while empty', async () => {
    render(<I18nProvider><ProjectActivity {...activityProps()} /></I18nProvider>)
    await userEvent.click(screen.getByRole('tab', { name: 'Update' }))
    const post = screen.getByRole('button', { name: 'Post update' })
    expect(post).toBeDisabled()
    expect(post).not.toHaveClass('is-primary')
    expect(screen.queryByRole('button', { name: 'Cancel' })).toBeNull()
    expect(screen.getByRole('button', { name: 'Attach images, files, or videos' })).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'Write with Agent' }))
    const panel = await screen.findByTestId('agent-panel')
    expect(panel).toHaveTextContent('Help me write an update for this project: Project one')
    expect(panel).toHaveAttribute('data-auto-submit', 'true')
  })

  it('writes the agent draft straight into the update composer', async () => {
    const { container } = render(<I18nProvider><ProjectActivity {...activityProps()} /></I18nProvider>)
    await userEvent.click(screen.getByRole('tab', { name: 'Update' }))
    await userEvent.click(screen.getByRole('button', { name: 'Write with Agent' }))
    await userEvent.click(await screen.findByRole('button', { name: 'Finish draft' }))
    // The reference app keeps the agent panel open next to the drafted update.
    expect(screen.getByTestId('agent-panel')).toBeInTheDocument()
    await waitFor(() => expect(container.querySelector('.project-activity__editor')).toHaveTextContent('Agent drafted update'))
    expect(screen.getByRole('button', { name: 'Post update' })).toBeEnabled()
    expect(screen.getByRole('button', { name: 'Post update' })).toHaveClass('is-primary')
  })

  it('keeps phone Agent writing after the feed and applies its draft to the composer', async () => {
    const matchMedia = vi.spyOn(window, 'matchMedia').mockImplementation(query => ({ matches: query === '(max-width: 767px)', media: query, onchange: null, addEventListener: vi.fn(), removeEventListener: vi.fn(), addListener: vi.fn(), removeListener: vi.fn(), dispatchEvent: () => false }))
    try {
      const { container } = render(<I18nProvider><ProjectActivity {...activityProps()} /></I18nProvider>)
      await userEvent.click(screen.getByRole('tab', { name: 'Update' }))
      const write = screen.getByRole('button', { name: 'Write with Agent' })
      expect(write.closest('.project-activity__tools')?.previousElementSibling).toHaveClass('project-activity__feed')
      expect(container.querySelector('.project-activity__composer .project-activity__agent')).toBeNull()
      await userEvent.click(write)
      await userEvent.click(await screen.findByRole('button', { name: 'Finish draft' }))
      await waitFor(() => expect(container.querySelector('.project-activity__editor')).toHaveTextContent('Agent drafted update'))
      expect(screen.getByRole('button', { name: 'Post update' })).toBeEnabled()
    } finally {
      matchMedia.mockRestore()
    }
  })

  it('deletes the posted project update draft before sign-out', async ({ onTestFinished }) => {
    window.history.replaceState(null, '', '/workspace/project/project-one/activity')
    onTestFinished(() => window.history.replaceState(null, '', '/'))
    const props = activityProps()
    const draft = { id: 'draft-posting', userId: viewer.id, type: 'project_update', resourceId: props.project.id, title: props.project.name, body: 'Shipped', metadata: { resourceType: 'project', health: 'onTrack' }, createdAt: '', updatedAt: '' }
    let posted!: (update: ProjectUpdate) => void
    const post = () => new Promise<ProjectUpdate>(resolve => { posted = resolve })
    render(<I18nProvider><ProjectActivity {...props} drafts={[draft]} onCreateUpdate={post}/></I18nProvider>)
    await screen.findByRole('textbox', { name: 'Project update' })
    apiMocks.deleteDraft.mockClear()
    fireEvent.click(screen.getByRole('button', { name: 'Post update' }))
    const logout = beginSessionFlush()
    try {
      expect(apiMocks.deleteDraft).not.toHaveBeenCalled()
      await act(async () => { posted({ id: 'update' } as ProjectUpdate) })
      expect(apiMocks.deleteDraft).toHaveBeenCalledWith(draft.id, 'workspace')
      expect(await logout.saved).toBe(true)
    } finally { logout.release() }
  })

  it.each(['success', 'failure'])('keeps identical text in the other project composer on post %s', async outcome => {
    let finish!: () => void
    const post = vi.fn(() => new Promise<ProjectUpdate>((resolve, reject) => {
      finish = () => outcome === 'failure' ? reject(new Error('post failed')) : resolve({ id: 'update' } as ProjectUpdate)
    }))
    render(<I18nProvider><ProjectActivity {...activityProps()} onCreateUpdate={post}/></I18nProvider>)
    const write = async (name: string) => {
      const box = await screen.findByRole('textbox', { name }) as HTMLElement & { editor: import('@tiptap/react').Editor }
      act(() => { box.editor.commands.setContent('<p>Shipped</p>') })
    }
    await write('Project update')
    fireEvent.click(screen.getByRole('button', { name: 'Post update' }))
    expect(post).toHaveBeenCalledOnce()
    fireEvent.click(screen.getByRole('tab', { name: 'Comment' }))
    await write('Project comment')
    await act(async () => { finish() })
    expect(screen.getByRole('textbox', { name: 'Project comment' })).toHaveTextContent('Shipped')
    expect(screen.getByRole('button', { name: 'Comment' })).toBeEnabled()
  })

  describe.each(['comment', 'project_update'] as const)('%s draft during posting', type => {
    beforeEach(() => sessionStorage.clear())
    const [current, other] = type === 'comment' ? ['Comment', 'Update'] : ['Update', 'Comment']
    const tab = (name: string) => fireEvent.click(screen.getByRole('tab', { name }))
    const field = (name = current) => screen.getByLabelText('Project ' + name.toLowerCase()) as HTMLElement & { editor: import('@tiptap/react').Editor }
    const write = (text: string, name = current) => act(() => { field(name).editor.commands.setContent('<p>' + text + '</p>') })
    const draft = { id: 'pending-post-' + type, userId: viewer.id, type, resourceId: project.id, title: project.name, body: 'Saved', metadata: { resourceType: 'project', health: 'onTrack' }, createdAt: '', updatedAt: '2026-09-01' }
    const open = (initial = [draft]) => {
      const props = activityProps()
      let finish!: (success: boolean) => void
      const post = vi.fn(() => new Promise<Comment & ProjectUpdate>((resolve, reject) => {
        finish = success => success ? resolve({ id: 'posted' } as Comment & ProjectUpdate) : reject(new Error('post failed'))
      }))
      const activity = (drafts: typeof initial) => <I18nProvider><ProjectActivity {...props} drafts={drafts} onCreateUpdate={post} onCommentProject={post}/></I18nProvider>
      apiMocks.createDraft.mockClear()
      apiMocks.updateDraft.mockClear()
      const page = render(activity(initial))
      tab(current)
      return {
        submit: () => {
          write('Submitted')
          fireEvent.click(screen.getByRole('button', { name: type === 'comment' ? 'Comment' : 'Post update' }))
          expect(post).toHaveBeenCalledOnce()
        },
        finish: (success: boolean) => act(async () => { finish(success) }),
        refresh: (item = draft) => page.rerender(activity([item])),
        unmount: page.unmount,
      }
    }

    it('clears the saved draft when only unsendable content remains', async ({ onTestFinished }) => {
      vi.useFakeTimers()
      announceSessionChange(viewer.id)
      onTestFinished(() => { vi.useRealTimers(); announceSessionChange() })
      const data = makeBootstrap()
      writeComposerDraft(draft, data.workspace.id)
      const fromStorage = () => render(<I18nProvider><ProjectActivity {...activityProps()} issueData={data}/></I18nProvider>)
      apiMocks.deleteDraft.mockClear()
      apiMocks.updateDraft.mockClear()
      const page = fromStorage()
      expect(field()).toHaveTextContent(draft.body)
      if (type === 'project_update') {
        fireEvent.change(document.querySelector('input[type=file]')!, { target: { files: [new File(['text'], 'notes.txt')] } })
        expect(screen.getByText('notes.txt')).toBeInTheDocument()
      }
      write('')
      expect(screen.getByRole('button', { name: type === 'comment' ? 'Comment' : 'Post update' })).toBeDisabled()
      expect(apiMocks.deleteDraft).not.toHaveBeenCalled()
      act(() => { vi.advanceTimersByTime(DRAFT_AUTOSAVE_DELAY) })
      expect(apiMocks.deleteDraft).toHaveBeenCalledExactlyOnceWith(draft.id, expect.any(String), draft.updatedAt)
      expect(apiMocks.updateDraft).not.toHaveBeenCalled()
      page.unmount()
      const returning = fromStorage()
      expect(field()).toHaveTextContent(/^$/)
      returning.unmount()
      await act(() => vi.advanceTimersByTimeAsync(0))
      resetDraftAutosaves()
      fromStorage()
      tab(current)
      expect(field()).toHaveTextContent(/^$/)
    })

    it.for([false, true])('clears only the opened device draft before its first save (replaced %s)', (replaced, { onTestFinished }) => {
      vi.useFakeTimers()
      announceSessionChange(viewer.id)
      onTestFinished(() => { vi.useRealTimers(); announceSessionChange() })
      const data = makeBootstrap()
      const local = { ...draft, id: undefined }
      writeComposerDraft(local, data.workspace.id)
      const mount = () => render(<I18nProvider><ProjectActivity {...activityProps()} issueData={data}/></I18nProvider>)
      const page = mount()
      expect(field()).toHaveTextContent(draft.body)
      if (replaced) writeComposerDraft({ ...local, body: 'Another edit' }, data.workspace.id)
      vi.clearAllMocks()
      write('')
      window.dispatchEvent(new PageTransitionEvent('pagehide'))
      page.unmount()
      resetDraftAutosaves()
      mount()
      tab(current)
      expect(apiMocks.createDraft).not.toHaveBeenCalled()
      expect(apiMocks.updateDraft).not.toHaveBeenCalled()
      expect(apiMocks.deleteDraft).not.toHaveBeenCalled()
      expect(field()).toHaveTextContent(replaced ? 'Another edit' : /^$/)
    })

    it.for(['Undo', 'Retype'])('saves text entered immediately after clearing a device draft (%s)', (action, { onTestFinished }) => {
      vi.useFakeTimers()
      announceSessionChange(viewer.id)
      onTestFinished(() => { vi.useRealTimers(); announceSessionChange() })
      const data = makeBootstrap()
      writeComposerDraft({ ...draft, id: undefined, updatedAt: new Date().toISOString() }, data.workspace.id)
      const page = render(<I18nProvider><ProjectActivity {...activityProps()} issueData={data}/></I18nProvider>)
      vi.clearAllMocks()
      write('')
      if (action === 'Undo') act(() => { field().editor.commands.undo() })
      else write('Typed again')
      const body = action === 'Undo' ? draft.body : 'Typed again'
      expect(field()).toHaveTextContent(body)
      page.unmount()
      expect(apiMocks.createDraft).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ type, body }), expect.any(String))
      expect(apiMocks.deleteDraft).not.toHaveBeenCalled()
    })

    it('leaves an untouched whitespace draft alone on mount', () => {
      apiMocks.deleteDraft.mockClear()
      open([{ ...draft, body: '   ' }]).unmount()
      expect(apiMocks.deleteDraft).not.toHaveBeenCalled()
    })

    it('keeps the same draft when typing again during the clear delay', () => {
      apiMocks.deleteDraft.mockClear()
      const page = open()
      write('')
      write('Replacement')
      page.unmount()
      expect(apiMocks.deleteDraft).not.toHaveBeenCalled()
      expect(apiMocks.createDraft).not.toHaveBeenCalled()
      expect(apiMocks.updateDraft).toHaveBeenCalledExactlyOnceWith(draft.id, expect.objectContaining({ body: 'Replacement' }), expect.any(String))
    })

    it('posts new text while the previous clear is waiting for a reply', async () => {
      const page = open()
      let finish!: () => void
      apiMocks.deleteDraft.mockClear().mockImplementationOnce(() => new Promise<undefined>(resolve => { finish = () => resolve(undefined) }))
      write('')
      window.dispatchEvent(new PageTransitionEvent('pagehide'))
      expect(apiMocks.deleteDraft).toHaveBeenCalledExactlyOnceWith(draft.id, expect.any(String), draft.updatedAt, true)
      page.submit()
      await page.finish(true)
      await act(async () => { finish() })
      expect(field()).toHaveTextContent(/^$/)
      expect(apiMocks.deleteDraft).toHaveBeenCalledOnce()
      expect(apiMocks.createDraft).not.toHaveBeenCalled()
    })

    it.each(['', 'New text'])('keeps the reopened composer separate from the posted draft (%s)', async edit => {
      apiMocks.deleteDraft.mockClear()
      const first = open()
      first.submit()
      first.unmount()
      const second = open()
      if (edit) write(edit)
      await first.finish(true)
      expect.soft(field()).toHaveTextContent(edit || /^$/)
      if (!edit) write('')
      second.unmount()
      expect(apiMocks.deleteDraft).toHaveBeenCalledExactlyOnceWith(draft.id, expect.any(String), draft.updatedAt)
      expect(apiMocks.updateDraft).not.toHaveBeenCalled()
      expect(apiMocks.createDraft).toHaveBeenCalledTimes(edit ? 1 : 0)
      if (edit) expect(apiMocks.createDraft).toHaveBeenCalledWith(expect.objectContaining({ type, body: edit }), expect.any(String))
    })

    it('restores a refused post in the reopened empty composer', async () => {
      const first = open()
      first.submit()
      first.unmount()
      open()
      await first.finish(false)
      expect(field()).toHaveTextContent('Submitted')
      expect(apiMocks.updateDraft).toHaveBeenCalledExactlyOnceWith(draft.id, expect.objectContaining({ type, body: 'Submitted' }), expect.any(String))
    })

    it.for([false, true])('saves a refused edit separately when the reopened composer has text (saved first %s)', async (savedFirst, { onTestFinished }) => {
      vi.useFakeTimers()
      onTestFinished(() => { vi.useRealTimers() })
      const first = open()
      first.submit()
      first.unmount()
      const second = open()
      write('New text')
      if (savedFirst) await act(() => vi.advanceTimersByTimeAsync(DRAFT_AUTOSAVE_DELAY))
      await first.finish(false)
      expect(field()).toHaveTextContent('New text')
      second.unmount()
      expect(apiMocks.createDraft).toHaveBeenCalledWith(expect.objectContaining({ type, body: 'New text' }), expect.any(String))
      expect(apiMocks.createDraft).toHaveBeenCalledWith(expect.objectContaining({ type, body: 'Submitted' }), expect.any(String))
      const keys = (apiMocks.createDraft.mock.calls as unknown as [{ clientKey: string }][]).map(([input]) => input.clientKey)
      expect(new Set(keys).size).toBe(2)
      expect(apiMocks.updateDraft).not.toHaveBeenCalled()
    })

    it.each([true, false])('flushes on leaving and keeps newer typing after reopening (post succeeds %s)', async success => {
      const first = open()
      first.submit()
      write('Before leaving')
      tab(other)
      first.unmount()
      expect.soft(apiMocks.createDraft).toHaveBeenCalledWith(expect.objectContaining({ type, body: 'Before leaving' }), expect.any(String))
      const next = open()
      expect.soft(field()).toHaveTextContent('Before leaving')
      write('After reopening')
      await first.finish(success)
      next.unmount()
      expect(apiMocks.updateDraft).toHaveBeenLastCalledWith('draft-saved', expect.objectContaining({ type, body: 'After reopening' }), expect.any(String))
    })

    it.each(['success', 'failure'])('keeps edits in both tabs through a switch and post %s', async outcome => {
      const page = open()
      page.submit()
      write('Next draft')
      tab(other)
      write('Other text', other)
      tab(current)
      expect(field()).toHaveTextContent('Next draft')
      tab(other)
      expect(field(other)).toHaveTextContent('Other text')
      page.refresh()
      await page.finish(outcome === 'success')
      tab(current)
      expect(field()).toHaveTextContent('Next draft')
      page.unmount()
      const input = expect.objectContaining({ type, body: 'Next draft' })
      if (outcome === 'success') expect(apiMocks.createDraft).toHaveBeenCalledWith(input, expect.any(String))
      else expect(apiMocks.updateDraft).toHaveBeenCalledWith(draft.id, input, expect.any(String))
    })

    it.each([false, true])('restores a failed post made before autosave with draft refresh %s', async refresh => {
      const page = open()
      page.submit()
      tab(other)
      if (refresh) page.refresh()
      await page.finish(false)
      tab(current)
      expect(field()).toHaveTextContent('Submitted')
      expect(apiMocks.updateDraft).toHaveBeenCalledWith(draft.id, expect.objectContaining({ body: 'Submitted' }), expect.any(String))
    })

    it.each(['post', 'discard'])('stays empty after a %s and a stale refresh', async action => {
      const page = open()
      if (action === 'post') page.submit()
      else fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
      tab(other)
      page.refresh()
      if (action === 'post') await page.finish(true)
      page.refresh()
      tab(current)
      expect(field()).toHaveTextContent(/^$/)
      page.unmount()
      expect(apiMocks.createDraft).not.toHaveBeenCalled()
      expect(apiMocks.updateDraft).not.toHaveBeenCalled()
    })

    it('uses a refreshed draft on selection while preserving local edits', () => {
      const page = open()
      tab(other)
      page.refresh({ ...draft, body: 'New revision', updatedAt: '2026-09-02' })
      tab(current)
      expect(field()).toHaveTextContent('New revision')
      write('Local edit')
      tab(other)
      page.refresh({ ...draft, body: 'Later revision', updatedAt: '2026-09-03' })
      tab(current)
      expect(field()).toHaveTextContent('Local edit')
    })

    it('refreshes the linked draft when returning to its tab and preserves unsaved edits', ({ onTestFinished }) => {
      const original = location.href
      onTestFinished(() => history.replaceState(null, '', original))
      history.replaceState(null, '', '?draftId=' + draft.id)
      const page = open([{ ...draft, id: 'other', body: 'Another draft' }, draft])
      expect(field()).toHaveTextContent('Saved')
      tab(other)
      page.refresh({ ...draft, body: 'Saved elsewhere', updatedAt: '2026-09-02' })
      tab(current)
      expect(field()).toHaveTextContent('Saved elsewhere')
      write('Local edit')
      tab(other)
      page.refresh({ ...draft, body: 'Another revision', updatedAt: '2026-09-03' })
      tab(current)
      expect(field()).toHaveTextContent('Local edit')
    })

    it('keeps typing in an empty editor separate from a draft that arrives later', () => {
      const page = open([])
      page.refresh()
      write('New text')
      page.unmount()
      expect(apiMocks.updateDraft).not.toHaveBeenCalled()
      expect(apiMocks.createDraft).toHaveBeenCalledWith(expect.objectContaining({ type, body: 'New text' }), expect.any(String))
    })
  })

  it.each(['posting', 'recovering'])('keeps the next update typed while %s the previous one', async phase => {
    const props = activityProps()
    let posted!: (update: ProjectUpdate) => void
    const post = vi.fn(() => new Promise<ProjectUpdate>(resolve => { posted = resolve }))
    const view = render(<I18nProvider><ProjectActivity {...props} onCreateUpdate={post}/></I18nProvider>)
    await screen.findByRole('textbox', { name: 'Project update' })
    const write = (text: string) => act(() => {
      const box = screen.getByRole('textbox', { name: 'Project update' }) as HTMLElement & { editor: import('@tiptap/react').Editor }
      box.editor.commands.setContent('<p>' + text + '</p>')
    })
    const tick = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms))
    vi.useFakeTimers()
    try {
      apiMocks.createDraft.mockClear().mockRejectedValueOnce(new TypeError('lost')).mockRejectedValueOnce(new TypeError('offline'))
      write('Posted')
      await tick(350)
      expect(apiMocks.createDraft).toHaveBeenCalledOnce()
      fireEvent.click(screen.getByRole('button', { name: 'Post update' }))
      expect(post).toHaveBeenCalledWith(props.project.id, expect.objectContaining({ body: 'Posted' }))
      if (phase === 'posting') write('Next update')
      await act(async () => { posted({ id: 'update' } as ProjectUpdate) })
      await tick(0)
      expect(apiMocks.createDraft).toHaveBeenCalledTimes(2)
      if (phase === 'recovering') write('Next update')
      await tick(2_000)
      expect(screen.getByRole('textbox', { name: 'Project update' })).toHaveTextContent('Next update')
      expect(apiMocks.createDraft).toHaveBeenCalledWith(expect.objectContaining({ body: 'Next update' }), expect.any(String))
    } finally { view.unmount(); vi.useRealTimers() }
  })

  it('opens and discards the linked draft alongside another update and comment', async ({ onTestFinished }) => {
    const original = location.href
    onTestFinished(() => history.replaceState(null, '', original))
    history.replaceState(null, '', '/workspace/project/project-one/activity?draftId=chosen')
    const props = activityProps()
    const update = { id: 'other', userId: viewer.id, type: 'project_update', resourceId: props.project.id, title: props.project.name, body: 'Other', metadata: { resourceType: 'project' }, createdAt: '', updatedAt: '' }
    const drafts = [update, { ...update, id: 'comment', type: 'comment' }, { ...update, id: 'chosen', body: 'Chosen' }]
    render(<I18nProvider><ProjectActivity {...props} drafts={drafts}/></I18nProvider>)
    expect(screen.getByLabelText('Project update')).toHaveTextContent('Chosen')
    await userEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(apiMocks.deleteDraft).toHaveBeenCalledWith('chosen', 'workspace')
    await userEvent.click(screen.getByRole('tab', { name: 'Comment' }))
    await userEvent.click(screen.getByRole('tab', { name: 'Update' }))
    expect(screen.getByLabelText('Project update')).not.toHaveTextContent('Chosen')
  })

  it('clears a device-only draft while its first save is pending', async () => {
    const data = makeBootstrap()
    announceSessionChange(viewer.id)
    let finish!: () => void
    try {
      writeComposerDraft({ userId: viewer.id, type: 'project_update', resourceId: project.id, body: 'Local update', updatedAt: '2026-09-01' }, data.workspace.id)
      apiMocks.createDraft.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ id: 'first-save', updatedAt: '2026-09-02' }) }))
      render(<I18nProvider><ProjectActivity {...activityProps()} issueData={data}/></I18nProvider>)
      await waitFor(() => expect(finish).toBeDefined())
      fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
      fireEvent.click(screen.getByRole('tab', { name: 'Comment' }))
      fireEvent.click(screen.getByRole('tab', { name: 'Update' }))
      expect(screen.getByLabelText('Project update')).toHaveTextContent(/^$/)
    } finally { await act(async () => finish?.()); announceSessionChange() }
  })

  it.each(['post', 'discard'])('clears a device-only draft after a %s across tab switches', async action => {
    const data = makeBootstrap()
    announceSessionChange(viewer.id)
    try {
      writeComposerDraft({ userId: viewer.id, type: 'project_update', resourceId: project.id, body: 'Local update', updatedAt: '2026-09-01' }, data.workspace.id)
      render(<I18nProvider><ProjectActivity {...activityProps()} issueData={data}/></I18nProvider>)
      expect(screen.getByLabelText('Project update')).toHaveTextContent('Local update')
      await userEvent.click(screen.getByRole('button', { name: action === 'post' ? 'Post update' : 'Cancel' }))
      await userEvent.click(screen.getByRole('tab', { name: 'Comment' }))
      await userEvent.click(screen.getByRole('tab', { name: 'Update' }))
      expect(screen.getByLabelText('Project update')).toHaveTextContent(/^$/)
    } finally { announceSessionChange() }
  })

  it.each(['comment', 'project_update'] as const)('opens the server card after leaving a local %s mirror', async type => {
    const original = location.href
    const data = makeBootstrap()
    const draft = { id: 'mirror-' + type, userId: viewer.id, type, resourceId: project.id, title: project.name, body: 'Server', metadata: { resourceType: 'project', health: 'onTrack' }, createdAt: '2026-09-01', updatedAt: '2026-09-02' }
    const open = (drafts: typeof draft[]) => render(<I18nProvider><ProjectActivity {...activityProps()} issueData={data} drafts={drafts}/></I18nProvider>)
    const field = () => screen.getByLabelText(type === 'comment' ? 'Project comment' : 'Project update')
    announceSessionChange(viewer.id)
    try {
      writeComposerDraft({ ...draft, body: 'Mirror', updatedAt: draft.createdAt }, data.workspace.id)
      const page = open([])
      expect(field()).toHaveTextContent('Mirror')
      page.unmount()
      history.replaceState(null, '', '?draftId=' + draft.id)
      vi.useFakeTimers()
      open([draft])
      expect(field()).toHaveTextContent('Server')
      await act(() => vi.advanceTimersByTimeAsync(350))
      expect(apiMocks.updateDraft).not.toHaveBeenCalledWith(draft.id, expect.anything(), expect.anything())
    } finally { vi.useRealTimers(); history.replaceState(null, '', original); announceSessionChange() }
  })

  it.each([
    ['comment', 'saving'], ['comment', 'retrying'],
    ['project_update', 'saving'], ['project_update', 'retrying'],
  ] as const)('reopens the pending %s edit while %s', async (type, phase) => {
    const original = location.href
    const draft = { id: 'pending-' + type, userId: viewer.id, type, resourceId: project.id, title: project.name, body: 'Saved', metadata: { resourceType: 'project', health: 'onTrack' }, createdAt: '', updatedAt: '2026-09-01T00:00:00Z' }
    const open = () => render(<I18nProvider><ProjectActivity {...activityProps()} drafts={[draft]}/></I18nProvider>)
    const field = () => screen.getByLabelText(type === 'comment' ? 'Project comment' : 'Project update') as HTMLElement & { editor: import('@tiptap/react').Editor }
    let finish!: () => void
    apiMocks.updateDraft.mockClear().mockImplementationOnce(() => new Promise((resolve, reject) => {
      finish = () => phase === 'retrying' ? reject(new TypeError('offline')) : resolve({ ...draft, updatedAt: '2026-09-02T00:00:00Z' })
    }))
    vi.useFakeTimers()
    try {
      const page = open()
      act(() => { field().editor.commands.setContent('<p>Typed</p>') })
      page.unmount()
      expect(apiMocks.updateDraft).toHaveBeenCalledWith(draft.id, expect.objectContaining({ body: 'Typed' }), expect.any(String))
      if (phase === 'retrying') await act(async () => { finish() })
      history.replaceState(null, '', '?draftId=' + draft.id)
      open()
      expect(field()).toHaveTextContent('Typed')
      if (phase === 'saving') finish()
      await act(() => vi.advanceTimersByTimeAsync(1000))
      expect(apiMocks.updateDraft).toHaveBeenCalledTimes(phase === 'retrying' ? 2 : 1)
      expect(apiMocks.updateDraft).toHaveBeenLastCalledWith(draft.id, expect.objectContaining({ body: 'Typed' }), expect.any(String))
    } finally { vi.useRealTimers(); history.replaceState(null, '', original) }
  })

  it('opens a newer project update without saving it again', async ({ onTestFinished }) => {
    onTestFinished(() => { vi.useRealTimers() })
    const props = activityProps()
    const draft = { id: 'reopened-update', userId: viewer.id, type: 'project_update', resourceId: props.project.id, title: props.project.name, metadata: { resourceType: 'project', health: 'onTrack' }, createdAt: '2026-09-01T00:00:00Z' }
    const open = (body: string, updatedAt: string) => render(<I18nProvider><ProjectActivity {...props} drafts={[{ ...draft, body, updatedAt }]}/></I18nProvider>)
    open('First', draft.createdAt).unmount()
    vi.useFakeTimers()
    open('Second', '2026-09-02T00:00:00Z')
    expect(screen.getByLabelText('Project update')).toHaveTextContent('Second')
    await act(() => vi.advanceTimersByTimeAsync(350))
    expect(apiMocks.updateDraft).not.toHaveBeenCalledWith(draft.id, expect.anything(), expect.anything())
  })

  it('skips the save when a focused project edit is undone after a list update', async ({ onTestFinished }) => {
    onTestFinished(() => { vi.useRealTimers() })
    const props = activityProps()
    const draft = { id: 'current-update', userId: viewer.id, type: 'project_update', resourceId: props.project.id, title: props.project.name, body: 'First', metadata: { resourceType: 'project', health: 'onTrack' }, createdAt: '', updatedAt: '2026-09-01T00:00:00Z' }
    const activity = (item: typeof draft) => <I18nProvider><ProjectActivity {...props} drafts={[item]}/></I18nProvider>
    const page = render(activity(draft))
    const field = screen.getByLabelText('Project update') as HTMLElement & { editor: import('@tiptap/react').Editor }
    act(() => field.focus())
    expect(field).toHaveFocus()
    vi.useFakeTimers()
    const next = { ...draft, body: 'Saved elsewhere', updatedAt: '2026-09-02T00:00:00Z' }
    page.rerender(activity(next))
    expect(field).toHaveTextContent('First')
    act(() => { field.editor.commands.setContent('<p>Firstx</p>') })
    act(() => { field.editor.commands.setContent('<p>First</p>') })
    await act(() => vi.advanceTimersByTimeAsync(350))
    expect(apiMocks.updateDraft).not.toHaveBeenCalledWith(draft.id, expect.anything(), expect.anything())
  })

  it('keeps edits to the linked draft when the composer switches tabs and back', async ({ onTestFinished }) => {
    const original = location.href
    onTestFinished(() => history.replaceState(null, '', original))
    history.replaceState(null, '', '/workspace/project/project-one/activity?draftId=linked-edit')
    const props = activityProps()
    const linked = { id: 'linked-edit', type: 'project_update', resourceId: props.project.id, title: props.project.name, body: 'First version', metadata: { resourceType: 'project' }, updatedAt: '2026-09-27T12:00:00.000Z' }
    const activity = (body: string) => <I18nProvider><ProjectActivity {...props} drafts={[{ ...linked, body }] as never}/></I18nProvider>
    const { rerender } = render(activity('First version'))
    const box = screen.getByLabelText('Project update') as HTMLElement & { editor: { commands: { setContent: (value: string) => void } } }
    act(() => { box.editor.commands.setContent('<p>Second version</p>') })
    await waitFor(() => expect(apiMocks.updateDraft).toHaveBeenCalledWith('linked-edit', expect.objectContaining({ body: 'Second version' }), expect.any(String)))
    rerender(activity('Second version'))
    apiMocks.updateDraft.mockClear()
    await userEvent.click(screen.getByRole('tab', { name: 'Comment' }))
    await userEvent.click(screen.getByRole('tab', { name: 'Update' }))
    expect(screen.getByLabelText('Project update')).toHaveTextContent('Second version')
    expect(apiMocks.updateDraft).not.toHaveBeenCalled()
  })

  it('turns the submit primary with a Cancel that clears the composer once it has content', async ({ onTestFinished }) => {
    window.history.replaceState(null, '', '/workspace/project/project-one/activity')
    onTestFinished(() => window.history.replaceState(null, '', '/'))
    const props = activityProps()
    const draft = { id: 'draft-update', type: 'project_update', resourceId: props.project.id, title: props.project.name, body: 'Shipped the beta', metadata: { resourceType: 'project', health: 'atRisk' }, createdAt: '2026-09-27T12:00:00.000Z', updatedAt: '2026-09-27T12:00:00.000Z' }
    const { container } = render(<I18nProvider><ProjectActivity {...props} drafts={[draft] as never} /></I18nProvider>)
    expect(container.querySelector('.project-activity__composer')).toHaveAttribute('data-mode', 'update')
    const post = screen.getByRole('button', { name: 'Post update' })
    expect(post).toBeEnabled()
    expect(post).toHaveClass('is-primary')
    await userEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    await waitFor(() => expect(screen.getByRole('button', { name: 'Post update' })).not.toHaveClass('is-primary'))
    expect(screen.getByRole('button', { name: 'Post update' })).toBeDisabled()
    expect(screen.queryByRole('button', { name: 'Cancel' })).toBeNull()
    expect(apiMocks.deleteDraft).toHaveBeenCalledWith('draft-update', 'workspace')
  })

  it('applies the same neutral/primary + Cancel behaviour to the comment submit', () => {
    const props = activityProps()
    const draft = { id: 'draft-comment', type: 'comment', resourceId: props.project.id, title: props.project.name, body: 'Looks good', metadata: { resourceType: 'project' }, createdAt: '2026-09-27T12:00:00.000Z', updatedAt: '2026-09-27T12:00:00.000Z' }
    render(<I18nProvider><ProjectActivity {...props} drafts={[draft] as never} /></I18nProvider>)
    expect(screen.getByRole('button', { name: 'Comment' })).toHaveClass('is-submit', 'is-primary')
    expect(screen.getByRole('button', { name: 'Cancel' })).toBeInTheDocument()
  })

  it('renders property changes since the previous update from project history', async () => {
    const props = activityProps()
    const update = (id: string, createdAt: string): ProjectUpdate => ({ id, projectId: props.project.id, body: `Body ${id}`, health: 'onTrack', createdAt, user: props.viewer, comments: [], reactions: {}, attachments: [] })
    const history: AuditLogEntry[] = [
      { id: 'h1', actor: props.viewer, action: 'updated', resourceType: 'project', resourceId: props.project.id, metadata: { changes: [{ field: 'priority', from: '', to: 'Low' }] }, createdAt: '2026-09-01T00:00:00.000Z' },
      { id: 'h2', actor: props.viewer, action: 'updated', resourceType: 'project', resourceId: props.project.id, metadata: { changes: [{ field: 'priority', from: 'Low', to: 'High' }, { field: 'targetDate', from: '', to: '2026-12-01' }] }, createdAt: '2026-09-02T00:00:00.000Z' },
      { id: 'h3', actor: props.viewer, action: 'updated', resourceType: 'project', resourceId: props.project.id, metadata: { changes: [{ field: 'lead', from: 'Ada', to: 'Grace' }] }, createdAt: '2026-09-10T00:00:00.000Z' },
    ]
    apiMocks.listProjectHistory.mockResolvedValueOnce({ nodes: history, nextCursor: '', total: history.length })
    const updates = [update('u2', '2026-09-12T00:00:00.000Z'), update('u1', '2026-09-05T00:00:00.000Z')]
    const { container } = render(<I18nProvider><ProjectActivity {...props} project={{ ...props.project, createdAt: '2026-08-01T00:00:00.000Z' }} projectUpdates={updates} /></I18nProvider>)
    await waitFor(() => expect(container.querySelectorAll('.project-activity__changes')).toHaveLength(2))
    const [latest, first] = Array.from(container.querySelectorAll('.project-activity__update'))
    expect(first.querySelector('.project-activity__changes')).toHaveTextContent('PriorityNo priority→High')
    expect(first.querySelector('.project-activity__changes')).toHaveTextContent('Target dateNone→Dec 1')
    expect(latest.querySelector('.project-activity__changes')).toHaveTextContent('LeadAda→Grace')
    expect(latest.querySelector('.project-activity__changes')).not.toHaveTextContent('Priority')
    expect(apiMocks.listProjectHistory).toHaveBeenCalledWith(props.project.id)
  })

  it('shows the attach button in Comment mode and inserts picked files inline via the project upload', async () => {
    URL.createObjectURL = vi.fn(() => 'blob:project-comment-media')
    URL.revokeObjectURL = vi.fn()
    const props = activityProps()
    const { container } = render(<I18nProvider><ProjectActivity {...props} /></I18nProvider>)
    const composer = container.querySelector<HTMLElement>('.project-activity__composer')!
    await userEvent.click(screen.getByRole('tab', { name: 'Comment' }))
    expect(composer).toHaveAttribute('data-mode', 'comment')
    const attach = screen.getByRole('button', { name: 'Attach images, files, or videos' })
    expect(attach).toHaveClass('project-activity__attach')
    // Same slot as Update mode: right side of the footer, directly before the submit.
    expect(attach.parentElement).toBe(screen.getByRole('button', { name: 'Comment' }).parentElement)
    await waitFor(() => expect(composer.querySelector('.project-activity__editor .ProseMirror')).toBeInTheDocument())
    const image = new File([new Uint8Array([137, 80, 78, 71])], 'diagram.png', { type: 'image/png' })
    await userEvent.upload(composer.querySelector<HTMLInputElement>('input[type="file"]')!, image)
    await waitFor(() => expect(apiMocks.uploadProjectCommentAttachment).toHaveBeenCalledWith(props.project.id, image))
    // Uploaded pictures carry no alt text (like the design reference), so find the picture by its source.
    await waitFor(() => expect(composer.querySelector('img[src="/uploads/media-1_diagram.png"]')).toBeInTheDocument())
    // Comment-mode files are embedded in the body, not queued as update attachments.
    expect(composer.querySelector('.project-activity__files')).toBeNull()
    await waitFor(() => expect(screen.getByRole('button', { name: 'Comment' })).toBeEnabled())
  })

  it.each([true, false])('keeps files picked during a project upload (failure=%s)', async fail => {
    let finish!: () => void
    const upload = vi.fn(() => new Promise<ProjectUpdate>((resolve, reject) => {
      finish = () => fail ? reject(new Error('upload failed')) : resolve({ id: 'update' } as ProjectUpdate)
    }))
    const { container } = render(<I18nProvider><ProjectActivity {...activityProps()} onUploadProjectUpdateAttachment={upload}/></I18nProvider>)
    const box = await screen.findByRole('textbox', { name: 'Project update' }) as HTMLElement & { editor: import('@tiptap/react').Editor }
    act(() => { box.editor.commands.setContent('<p>Shipped</p>') })
    const input = container.querySelector<HTMLInputElement>('.project-activity__composer input[type=file]')!
    await userEvent.upload(input, new File(['one'], 'one.txt'))
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Post update' })) })
    expect(upload).toHaveBeenCalledOnce()
    await userEvent.upload(input, new File(['two'], 'two.txt'))
    await act(async () => { finish() })
    expect(screen.queryByText('one.txt')).toBeNull()
    expect(screen.getByText('two.txt')).toBeInTheDocument()
  })

  it('keeps queuing Update-mode files as update attachments', async () => {
    apiMocks.uploadProjectCommentAttachment.mockClear()
    const { container } = render(<I18nProvider><ProjectActivity {...activityProps()} /></I18nProvider>)
    await userEvent.click(screen.getByRole('tab', { name: 'Update' }))
    const composer = container.querySelector<HTMLElement>('.project-activity__composer')!
    const file = new File(['notes'], 'notes.txt', { type: 'text/plain' })
    await userEvent.upload(composer.querySelector<HTMLInputElement>('input[type="file"]')!, file)
    expect(composer.querySelector('.project-activity__files')).toHaveTextContent('notes.txt')
    expect(apiMocks.uploadProjectCommentAttachment).not.toHaveBeenCalled()
  })

  it('drops changes that revert within the same update window', () => {
    const entry = (id: string, from: string, to: string, createdAt: string): AuditLogEntry => ({ id, actor: viewer, action: 'updated', resourceType: 'project', resourceId: 'p', metadata: { changes: [{ field: 'status', from, to }] }, createdAt })
    const changes = projectUpdateChanges([{ id: 'u', createdAt: '2026-09-05T00:00:00.000Z' } as ProjectUpdate], [entry('a', 'Backlog', 'Started', '2026-09-02T00:00:00.000Z'), entry('b', 'Started', 'Backlog', '2026-09-03T00:00:00.000Z')], '2026-09-01T00:00:00.000Z')
    expect(changes.get('u')).toEqual([])
  })
})

describe('ProjectActivity comment cards', () => {
  const at = (msAgo: number) => new Date(Date.now() - msAgo).toISOString()
  const other = { ...viewer, id: 'user-2', name: 'other', displayName: 'Other person' }
  function commentProps(comments: Comment[], overrides: Record<string, unknown> = {}) {
    const props = activityProps()
    return { ...props, project: { ...props.project, createdAt: '2026-01-01T00:00:00.000Z', comments }, onCommentProject: vi.fn(async () => ({}) as never), onUpdateProjectComment: vi.fn(async () => ({}) as never), onDeleteProjectComment: vi.fn(async () => undefined), onReactProjectComment: vi.fn(async () => ({}) as never), ...overrides } as ComponentProps<typeof ProjectActivity>
  }
  const root = { id: 'c-root', version: 1, body: 'Root comment', user: viewer, createdAt: at(8 * 60_000 + 5_000), reactions: { '👍': [viewer.id] } } as Comment

  it('renders a posted comment as the reference app card above the timeline events with compact time and header actions', () => {
    const props = commentProps([root, { ...root, id: 'c-new', body: 'Fresh', createdAt: at(5_000), reactions: {} }])
    const { container } = render(<I18nProvider><ProjectActivity {...props} /></I18nProvider>)
    const cards = container.querySelectorAll<HTMLElement>('.project-activity__comment-card')
    expect(cards).toHaveLength(2)
    expect(cards[0].querySelector('header time')).toHaveTextContent(/^just now$/)
    expect(cards[1].querySelector('header time')).toHaveTextContent(/^8min ago$/)
    const card = cards[1]
    expect(card).toHaveAttribute('id', 'comment-c-root')
    expect(card.querySelector('header .avatar')).toBeInTheDocument()
    expect(card.querySelector('header strong')).toHaveTextContent(viewer.displayName)
    expect(within(card).getByRole('button', { name: 'Add reaction' })).toHaveClass('project-activity__comment-action')
    expect(within(card).getByRole('button', { name: 'Comment options' })).toHaveClass('project-activity__comment-action')
    expect(within(card).getByRole('button', { name: 'Open comments' })).toHaveAttribute('aria-expanded', 'false')
    expect(card.querySelector('.project-activity__comment-body')).toBeInTheDocument()
    // The timeline events keep their own style after the last card.
    expect(cards[1].nextElementSibling).toHaveClass('project-activity__event')
  })

  it('nests replies in the thread and posts new replies with the root parentId', async () => {
    const user = userEvent.setup()
    const replies = [{ ...root, id: 'c-reply-1', parentId: root.id, body: 'First reply', reactions: {} }, { ...root, id: 'c-reply-2', parentId: root.id, body: 'Second reply', user: other, reactions: {} }] as Comment[]
    const props = commentProps([root, ...replies])
    const { container } = render(<I18nProvider><ProjectActivity {...props} /></I18nProvider>)
    expect(container.querySelectorAll('.project-activity__comment-card')).toHaveLength(1)
    const toggle = screen.getByRole('button', { name: 'Open 2 comments' })
    expect(toggle).toHaveTextContent('2')
    expect(container.querySelector('.project-activity__thread')).toBeNull()
    await user.click(toggle)
    expect(toggle).toHaveAttribute('aria-expanded', 'true')
    const thread = container.querySelector<HTMLElement>('.project-activity__thread')!
    expect(thread.querySelectorAll('.project-activity__reply')).toHaveLength(2)
    expect(await within(thread).findByText('Second reply')).toBeInTheDocument()
    const editor = within(thread).getByRole('textbox', { name: 'Leave a reply…' }) as HTMLElement & { editor?: { commands: { setContent: (value: string) => void } } }
    await waitFor(() => expect(editor.editor).toBeTruthy())
    editor.editor!.commands.setContent('<p>Thanks!</p>')
    await user.click(within(thread).getByRole('button', { name: 'Submit comment' }))
    await waitFor(() => expect(props.onCommentProject).toHaveBeenCalledWith(props.project.id, 'Thanks!', expect.objectContaining({ type: 'doc' }), root.id))
  })

  it('offers edit and delete only on own comments and routes them to the project handlers', async () => {
    const user = userEvent.setup()
    const props = commentProps([root, { ...root, id: 'c-other', body: 'Not mine', user: other, reactions: {} }])
    const { container } = render(<I18nProvider><ProjectActivity {...props} /></I18nProvider>)
    const [ownCard, otherCard] = [container.querySelector<HTMLElement>('#comment-c-root')!, container.querySelector<HTMLElement>('#comment-c-other')!]

    await user.click(within(otherCard).getByRole('button', { name: 'Comment options' }))
    expect(screen.getByRole('menuitem', { name: 'Copy link to comment' })).toBeInTheDocument()
    expect(screen.getByRole('menuitem', { name: 'Copy content as Markdown' })).toBeInTheDocument()
    expect(screen.queryByRole('menuitem', { name: 'Edit' })).toBeNull()
    expect(screen.queryByRole('menuitem', { name: 'Delete' })).toBeNull()
    await user.keyboard('{Escape}')

    await user.click(within(ownCard).getByRole('button', { name: 'Comment options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Edit' }))
    expect(ownCard.querySelector('.project-activity__comment-body')).toBeNull()
    await user.click(within(ownCard).getByRole('button', { name: 'Submit comment' }))
    await waitFor(() => expect(props.onUpdateProjectComment).toHaveBeenCalledWith(props.project.id, root.id, 'Root comment', expect.anything()))
    await waitFor(() => expect(ownCard.querySelector('.project-activity__comment-body')).toBeInTheDocument())

    await user.click(within(ownCard).getByRole('button', { name: 'Comment options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Delete' }))
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Delete comment' }))
    await waitFor(() => expect(props.onDeleteProjectComment).toHaveBeenCalledWith(props.project.id, root.id))
  })

  const menuRows = (menu: HTMLElement) => Array.from(menu.querySelectorAll('[role=menuitem],[role=separator]')).map(node => node.getAttribute('role') === 'separator' ? '---' : node.textContent)

  it('lists the reference app\'s comment options in order for the viewer\'s own comment', async () => {
    const user = userEvent.setup()
    render(<I18nProvider><ProjectActivity {...commentProps([root])} /></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Comment options' }))
    const menu = screen.getByRole('menu')
    expect(menu).toHaveClass('project-action-menu', 'project-comment-menu')
    expect(menuRows(menu)).toEqual(['Edit', 'Unsubscribe from thread', '---', 'Resolve thread', '---', 'Copy link to comment', 'Copy content as Markdown', '---', 'New issue from comment…', '---', 'Delete'])
    const remove = screen.getByRole('menuitem', { name: 'Delete' })
    expect(remove).not.toHaveClass('is-danger')
    expect(remove).not.toHaveClass('danger')
    for (const item of screen.getAllByRole('menuitem')) expect(item.querySelector('.project-menu-icon svg')).toBeInTheDocument()
  })

  it('hides Edit and Delete on others\' comments and offers Subscribe to thread', async () => {
    const user = userEvent.setup()
    render(<I18nProvider><ProjectActivity {...commentProps([{ ...root, user: other }])} /></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Comment options' }))
    expect(menuRows(screen.getByRole('menu'))).toEqual(['Subscribe to thread', '---', 'Resolve thread', '---', 'Copy link to comment', 'Copy content as Markdown', '---', 'New issue from comment…'])
  })

  it('lets workspace admins delete others\' comments', async () => {
    const user = userEvent.setup()
    render(<I18nProvider><ProjectActivity {...commentProps([{ ...root, user: other }], { viewerRole: 'admin' })} /></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Comment options' }))
    expect(screen.getByRole('menuitem', { name: 'Delete' })).toBeInTheDocument()
    expect(screen.queryByRole('menuitem', { name: 'Edit' })).toBeNull()
  })

  it('toggles the viewer\'s thread subscription', async () => {
    const user = userEvent.setup()
    const onProjectCommentThreadSubscription = vi.fn(async () => undefined)
    // Authors follow their own thread implicitly, so unsubscribing mutes it.
    const { unmount } = render(<I18nProvider><ProjectActivity {...commentProps([root], { onProjectCommentThreadSubscription })} /></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Comment options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Unsubscribe from thread' }))
    expect(onProjectCommentThreadSubscription).toHaveBeenLastCalledWith(project.id, root.id, 'muted')
    unmount()

    // A muted author re-subscribes by clearing the explicit choice.
    const muted = [{ id: 'sub-1', userId: viewer.id, projectId: project.id, commentId: root.id, state: 'muted', createdAt: root.createdAt, updatedAt: root.createdAt }]
    const second = render(<I18nProvider><ProjectActivity {...commentProps([root], { onProjectCommentThreadSubscription, threadSubscriptions: muted })} /></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Comment options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Subscribe to thread' }))
    expect(onProjectCommentThreadSubscription).toHaveBeenLastCalledWith(project.id, root.id, null)
    second.unmount()

    // Non-participants subscribe explicitly and unsubscribe by clearing it.
    const theirs = { ...root, user: other }
    const third = render(<I18nProvider><ProjectActivity {...commentProps([theirs], { onProjectCommentThreadSubscription })} /></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Comment options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Subscribe to thread' }))
    expect(onProjectCommentThreadSubscription).toHaveBeenLastCalledWith(project.id, root.id, 'subscribed')
    third.unmount()
    render(<I18nProvider><ProjectActivity {...commentProps([theirs], { onProjectCommentThreadSubscription, threadSubscriptions: [{ ...muted[0], state: 'subscribed' }] })} /></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Comment options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Unsubscribe from thread' }))
    expect(onProjectCommentThreadSubscription).toHaveBeenLastCalledWith(project.id, root.id, null)
  })

  it('resolves a thread, collapses it, and offers Unresolve thread', async () => {
    const user = userEvent.setup()
    const onResolveProjectComment = vi.fn(async () => ({}) as never)
    const { unmount } = render(<I18nProvider><ProjectActivity {...commentProps([root], { onResolveProjectComment })} /></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Comment options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Resolve thread' }))
    expect(onResolveProjectComment).toHaveBeenCalledWith(project.id, root.id, true)
    unmount()

    const { container } = render(<I18nProvider><ProjectActivity {...commentProps([{ ...root, resolved: true }], { onResolveProjectComment })} /></I18nProvider>)
    const resolved = container.querySelector<HTMLElement>('.resolved-comment--resolved')!
    expect(resolved).toBeInTheDocument()
    expect(resolved.querySelector('.resolved-comment__thread')).toHaveAttribute('data-expanded', 'false')
    await user.click(within(resolved).getByRole('button', { name: 'Show thread' }))
    await user.click(within(resolved).getByRole('button', { name: 'Comment options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Unresolve thread' }))
    expect(onResolveProjectComment).toHaveBeenLastCalledWith(project.id, root.id, false)
  })

  it('opens the create-issue flow prefilled with the comment and this project', async () => {
    const user = userEvent.setup()
    const onCreateIssue = vi.fn()
    render(<I18nProvider><ProjectActivity {...commentProps([root], { onCreateIssue })} /></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Comment options' }))
    await user.click(screen.getByRole('menuitem', { name: 'New issue from comment…' }))
    expect(onCreateIssue).toHaveBeenCalledWith(project.id, undefined, { description: 'Root comment' })
  })

  it('uses the reply menu without thread-level actions', async () => {
    const user = userEvent.setup()
    const reply = { ...root, id: 'c-reply', parentId: root.id, body: 'A reply', reactions: {} } as Comment
    render(<I18nProvider><ProjectActivity {...commentProps([root, reply])} /></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Open 1 comment' }))
    const replyNode = document.getElementById('comment-c-reply')!
    await user.click(within(replyNode).getByRole('button', { name: 'Comment options' }))
    expect(menuRows(screen.getByRole('menu'))).toEqual(['Edit', '---', 'Copy link to comment', 'Copy content as Markdown', '---', 'New issue from comment…', '---', 'Delete'])
  })

  it('opens and reveals the thread a #comment- deep link points into', async () => {
    const reply = { ...root, id: 'c-reply', parentId: root.id, body: 'A reply', reactions: {} } as Comment
    const scrollIntoView = vi.spyOn(Element.prototype, 'scrollIntoView').mockImplementation(() => undefined)
    window.history.replaceState(null, '', '/workspace/project/project-one/activity#comment-c-reply')
    try {
      render(<I18nProvider><ProjectActivity {...commentProps([root, reply])} /></I18nProvider>)
      expect(screen.getByRole('button', { name: 'Open 1 comment' })).toHaveAttribute('aria-expanded', 'true')
      expect(document.getElementById('comment-c-reply')).toBeInTheDocument()
      await waitFor(() => expect(scrollIntoView).toHaveBeenCalled())
    } finally {
      scrollIntoView.mockRestore()
      window.history.replaceState(null, '', '/')
    }
  })

  it('reveals comment 250 and accepts the first reaction and edit without replacing a focused draft', async () => {
    stubEditorEnvironment()
    const show = editorViewport()
    const user = userEvent.setup()
    const props = commentProps([root, { ...root, id: '250', body: 'Linked **note**' }])
    const scroll = vi.spyOn(Element.prototype, 'scrollIntoView').mockImplementation(() => {})
    window.history.replaceState(null, '', '#comment-250')
    try {
      render(<I18nProvider><ProjectActivity {...props}/></I18nProvider>)
      const card = document.getElementById('comment-250')!
      expect(card.querySelector('.project-activity__comment-body strong')).toHaveTextContent('note')
      await waitFor(() => expect(scroll.mock.contexts).toContain(card))
      show([card])
      await user.click(within(card).getByRole('button', { name: /👍/ }))
      expect(props.onReactProjectComment).toHaveBeenCalledWith(project.id, '250', '👍')
      await user.click(within(card).getByRole('button', { name: 'Comment options' }))
      await user.click(await screen.findByRole('menuitem', { name: 'Edit' }))
      const box = await within(card).findByRole('textbox', { name: 'Edit comment…' })
      await user.click(box)
      await user.keyboard('unsent')
      show([])
      expect(box).toHaveFocus()
      expect(box).toHaveTextContent('unsent')
    } finally {
      scroll.mockRestore()
      vi.unstubAllGlobals()
      window.history.replaceState(null, '', '/')
    }
  })

  it('toggles reactions through the reaction pills', async () => {
    const user = userEvent.setup()
    const props = commentProps([root])
    render(<I18nProvider><ProjectActivity {...props} /></I18nProvider>)
    const pill = screen.getByRole('button', { name: /👍/ })
    expect(pill).toHaveAttribute('aria-pressed', 'true')
    await user.click(pill)
    expect(props.onReactProjectComment).toHaveBeenCalledWith(props.project.id, root.id, '👍')
  })
})

describe('ProjectActivity mentions in update edits and update comments', () => {
  const projectUpdate = (props: ReturnType<typeof activityProps>, body: string): ProjectUpdate => ({ id: 'update-1', projectId: props.project.id, body, health: 'onTrack', createdAt: new Date().toISOString(), user: props.viewer, comments: [], reactions: {}, attachments: [] })
  beforeEach(() => { stubEditorEnvironment() })
  afterEach(() => { vi.unstubAllGlobals() })

  it('opens just the visible update editors and keeps the rest searchable', async () => {
    const show = editorViewport()
    const props = activityProps()
    const updates = Array.from({ length: 20 }, (_, i) => ({ ...projectUpdate(props, `Progress **report ${i}**`), id: String(i) }))
    const mounts = vi.spyOn(Editor.prototype, 'mount')
    try {
      const { container } = render(<I18nProvider><ProjectActivity {...props} projectUpdates={updates}/></I18nProvider>)
      const first = container.querySelector('.project-activity__update')!
      show([first])
      await waitFor(() => expect(first.querySelector('[contenteditable="false"] strong')).toBeInTheDocument())
      expect(container).toHaveTextContent('Progress report 19')
      expect(mounts.mock.contexts.filter(editor => editor instanceof Editor && !editor.isEditable)).toHaveLength(1)
    } finally { mounts.mockRestore() }
  })

  it('edits a project update in the dialog with a mention and keeps the chip when the dialog is reopened', async () => {
    const user = userEvent.setup()
    const data = mentionFixture()
    const props = { ...activityProps(), documents: data.documents, users: data.users }
    const onUpdateProjectUpdate = vi.fn(async () => ({}) as never)
    const saved = projectUpdate(props, 'Status: [Launch plan](/workspace/document/plan-abc)')
    render(<MentionShell data={data}><ProjectActivity {...props} onUpdateProjectUpdate={onUpdateProjectUpdate} projectUpdates={[saved]}/></MentionShell>)

    await user.click(screen.getByRole('button', { name: 'Open update menu' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Edit' }))
    const dialog = await screen.findByRole('dialog')
    const box = within(dialog).getByRole('textbox', { name: 'Edit project update' })
    await waitFor(() => expect(box.querySelector('a[data-agent-entity="document"]')).toHaveTextContent('Launch plan'))
    await waitFor(() => expect(box).toHaveFocus())
    // The dialog is modal (the page behind it is inert), so the "@" option is picked with the keyboard.
    await user.keyboard(' and @Road')
    await screen.findByRole('option', { name: /Roadmap/ })
    await user.keyboard('{Enter}')
    pasteText(box, `${window.location.origin}${mentionUrls.project}`)
    await waitFor(() => expect(box.querySelector('a[data-agent-entity="project"]')).toHaveTextContent('Project one'))
    await user.keyboard('{Control>}{Enter}{/Control}')

    await waitFor(() => expect(onUpdateProjectUpdate).toHaveBeenCalled())
    const [, , input] = onUpdateProjectUpdate.mock.calls[0] as unknown as [string, string, { body: string }]
    expect(input.body).toContain('[Launch plan](/workspace/document/plan-abc)')
    expect(input.body).toContain('[Roadmap](/workspace/initiative/roadmap/overview)')
    expect(input.body).toContain(`[Project one](${mentionUrls.project})`)
  })

  it('keeps the next update comment when the previous post finishes', async () => {
    const user = userEvent.setup()
    const props = activityProps()
    const update = projectUpdate(props, 'Shipped')
    let finish!: () => void
    const post = vi.fn(() => new Promise<ProjectUpdate>(resolve => { finish = () => resolve(update) }))
    render(<MentionShell data={mentionFixture()}><ProjectActivity {...props} onCommentProjectUpdate={post} projectUpdates={[update]}/></MentionShell>)
    await user.click(screen.getByRole('button', { name: '0 comments' }))
    const box = screen.getByRole('textbox', { name: 'Add comment' })
    const send = within(box.closest('.project-activity__comment-box') as HTMLElement).getByRole('button', { name: 'Comment' })
    await user.type(box, 'First')
    await user.click(send)
    expect(post).toHaveBeenCalledOnce()
    await user.click(box)
    await user.keyboard('{Control>}a{/Control}Second')
    expect(box).toHaveTextContent('Second')
    await act(async () => { finish() })
    expect(box).toHaveTextContent('Second')
    await user.click(send)
    expect(post).toHaveBeenLastCalledWith(props.project.id, update.id, 'Second', expect.objectContaining({ type: 'doc' }))
    await act(async () => { finish() })
    expect(box).toHaveTextContent(/^$/)
  })

  it.each(['typing', 'reopening'])('keeps the update editor open after %s during a save', async action => {
    const user = userEvent.setup()
    const props = activityProps()
    const update = projectUpdate(props, 'Shipped')
    let finish!: () => void
    const save = vi.fn(() => new Promise<ProjectUpdate>(resolve => { finish = () => resolve(update) }))
    render(<MentionShell data={mentionFixture()}><ProjectActivity {...props} onUpdateProjectUpdate={save} projectUpdates={[update]}/></MentionShell>)
    const open = async () => {
      await user.click(screen.getByRole('button', { name: 'Open update menu' }))
      await user.click(await screen.findByRole('menuitem', { name: 'Edit' }))
      await waitFor(() => expect(screen.getByLabelText('Edit project update')).toHaveFocus())
    }
    await open()
    await user.keyboard('!')
    await user.click(screen.getByRole('button', { name: 'Save update' }))
    expect(save).toHaveBeenCalledOnce()
    if (action === 'reopening') {
      await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Cancel' }))
      await open()
    }
    await user.type(screen.getByLabelText('Edit project update'), 'More')
    await act(async () => { finish() })
    expect(screen.getByLabelText('Edit project update')).toHaveTextContent('More')
    await user.click(screen.getByRole('button', { name: 'Save update' }))
    expect(save).toHaveBeenLastCalledWith(props.project.id, update.id, expect.objectContaining({ body: expect.stringContaining('More') }))
    await act(async () => { finish() })
    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('writes a comment on an update with a mention and posts the markdown', async () => {
    const user = userEvent.setup()
    const data = mentionFixture()
    const props = { ...activityProps(), documents: data.documents, users: data.users }
    const onCommentProjectUpdate = vi.fn(async () => ({}) as never)
    render(<MentionShell data={data}><ProjectActivity {...props} onCommentProjectUpdate={onCommentProjectUpdate} projectUpdates={[projectUpdate(props, 'Shipped')]}/></MentionShell>)

    await user.click(screen.getByRole('button', { name: '0 comments' }))
    const box = await screen.findByRole('textbox', { name: 'Add comment' })
    await user.click(box)
    await user.keyboard('Plan @Launch')
    await user.click(await screen.findByRole('option', { name: /Launch plan/ }))
    await user.click(within(box.closest('.project-activity__comment-box') as HTMLElement).getByRole('button', { name: 'Comment' }))
    // The editor JSON goes along, so a mentioned agent (a user mention node) can start a session on the comment.
    await waitFor(() => expect(onCommentProjectUpdate).toHaveBeenCalledWith(props.project.id, 'update-1', 'Plan [Launch plan](/workspace/document/plan-abc)', expect.objectContaining({ type: 'doc' })))
  })

  it('shows what Flow did on behalf of a person: the creation and folded property changes', async () => {
    const props = activityProps()
    const agent = { id: 'builtin-flow-agent', type: 'agent', name: 'Flow', avatarUrl: '/favicon.svg', onBehalfOfId: props.viewer.id, onBehalfOfName: props.viewer.displayName }
    const at = (seconds: number) => new Date(Date.UTC(2026, 9, 12, 9, 0, seconds)).toISOString()
    const history: AuditLogEntry[] = [
      { id: 'h1', actor: props.viewer, botActor: agent, action: 'updated', resourceType: 'project', resourceId: props.project.id, metadata: { changes: [{ field: 'priority', from: '', to: 'High' }] }, createdAt: at(10) },
      { id: 'h2', actor: props.viewer, botActor: agent, action: 'milestone_created', resourceType: 'project', resourceId: props.project.id, metadata: { milestoneId: 'm1', milestoneName: 'Beta' }, createdAt: at(12) },
      { id: 'h3', actor: props.viewer, botActor: agent, action: 'updated', resourceType: 'project', resourceId: props.project.id, metadata: { changes: [{ field: 'targetDate', from: '', to: '2026-10-26' }] }, createdAt: at(11) },
    ]
    apiMocks.listProjectHistory.mockResolvedValueOnce({ nodes: history, nextCursor: '', total: 3 })
    const { container } = render(<I18nProvider><ProjectActivity {...props} project={{ ...props.project, creator: props.viewer, creatorId: props.viewer.id, botActor: agent, createdAt: at(0) }} /></I18nProvider>)
    const feed = container.querySelector('.project-activity__feed')!
    await waitFor(() => expect(feed).toHaveTextContent(`Flow set priority to High and set the target date to Oct 26 on behalf of ${props.viewer.displayName}`))
    expect(feed).toHaveTextContent(`Flow added milestone Beta on behalf of ${props.viewer.displayName}`)
    expect(feed).toHaveTextContent(`Flow created the project on behalf of ${props.viewer.displayName}`)
    expect(feed.querySelectorAll('.project-activity__event')).toHaveLength(3)
    expect(feed.querySelector('.project-activity__event-avatar [data-agent-avatar-slot]')).toBeInTheDocument()
  })
})
