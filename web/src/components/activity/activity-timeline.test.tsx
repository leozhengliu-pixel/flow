import { Composer } from '@/components/editor/composer'
import { Editor } from '@tiptap/core'
import { editorViewport } from '@/test/editor-viewport'
import { stubEditorEnvironment } from '@/test/mention-host-harness'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { resetAgentRecordCache } from '@/components/agent/agent-entity-fetch'
import { mentionFixture, mentionUrls } from '@/components/editor/mentions/mention-fixtures'
import { WorkspaceStoreProvider } from '@/store/application-store-context'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, makeIssue, viewer } from '@/test/fixtures'
import type { ActivityEvent, BootstrapData, Comment } from '@/types/flow'
const mocked = vi.hoisted(() => ({ fetchIssueRecord: vi.fn(), listProjectRecords: vi.fn() }))
vi.mock('@/lib/api', async importOriginal => ({ ...(await importOriginal<typeof import('@/lib/api')>()), ...mocked }))

import { ActivityTimeline } from './activity-timeline'

describe('issue activity timeline', () => {
  afterEach(() => { vi.useRealTimers(); window.history.replaceState(null, '', '/') })

  it('reveals the specific old notification event and clears its ring after two seconds', () => {
    vi.useFakeTimers()
    const events: ActivityEvent[] = Array.from({length:12},(_,i)=>({id:`event-${i}`,createdAt:new Date(2026,8,i+1).toISOString(),type:'issue.created',actor:viewer,metadata:{}}))
    const scroll = vi.fn()
    const originalScroll = Object.getOwnPropertyDescriptor(Element.prototype, 'scrollIntoView')!
    Object.defineProperty(Element.prototype, 'scrollIntoView', {configurable:true,value:scroll})
    try {
      const props = {events,comments:[],viewerId:viewer.id,onReply:vi.fn(),onEdit:vi.fn(),onDelete:vi.fn(),onReaction:vi.fn()}
      const {container,rerender} = render(<I18nProvider><ActivityTimeline {...props} highlightTarget={{kind:'activity',id:'event-0',key:'notification-1'}}/></I18nProvider>)
      act(()=>vi.advanceTimersByTime(20))
      expect(container.querySelector('#activity-event-0')).toHaveAttribute('data-activity-highlight','enter')
      expect(container.querySelectorAll('.timeline-item')).toHaveLength(12)
      expect(scroll).toHaveBeenCalledWith({behavior:'smooth',block:'center'})
      act(()=>vi.advanceTimersByTime(2000))
      expect(container.querySelector('#activity-event-0')).toHaveAttribute('data-activity-highlight','exit')
      rerender(<I18nProvider><ActivityTimeline {...props} highlightTarget={{kind:'activity',id:'event-1',key:'notification-2'}}/></I18nProvider>)
      expect(container.querySelector('#activity-event-0')).toBeInTheDocument()
      expect(container.querySelector('#activity-event-1')).toHaveAttribute('data-activity-highlight','enter')
      fireEvent.pointerDown(document.body)
      expect(container.querySelector('#activity-event-1')).toHaveAttribute('data-activity-highlight','dismiss')
    } finally { Object.defineProperty(Element.prototype, 'scrollIntoView', originalScroll) }
  })

  it('highlights the reply itself and waits for asynchronously loaded comments', () => {
    vi.useFakeTimers()
    const root = {id:'root',body:'Original',user:viewer,createdAt:'2026-09-01T00:00:00Z',reactions:{}} as Comment
    const reply = {...root,id:'reply',body:'The changed reply',parentId:'root'}
    const props = {events:[],viewerId:viewer.id,onReply:vi.fn(),onEdit:vi.fn(),onDelete:vi.fn(),onReaction:vi.fn(),highlightTarget:{kind:'comment' as const,id:'reply',key:'notification'}}
    const {container,rerender} = render(<I18nProvider><ActivityTimeline {...props} comments={[]}/></I18nProvider>)
    expect(container.querySelector('[data-activity-highlight]')).toBeNull()
    rerender(<I18nProvider><ActivityTimeline {...props} comments={[root,reply]}/></I18nProvider>)
    expect(container.querySelector('#comment-reply')).toHaveAttribute('data-activity-highlight','enter')
    expect(container.querySelector('[data-activity-anchor="comment-root"]')).not.toHaveAttribute('data-activity-highlight')
    act(()=>vi.advanceTimersByTime(6999))
    expect(container.querySelector('#comment-reply')).toHaveAttribute('data-activity-highlight','enter')
    act(()=>vi.advanceTimersByTime(1))
    expect(container.querySelector('#comment-reply')).toHaveAttribute('data-activity-highlight','exit')
  })

  it('keeps all 300 comments searchable and reveals comment 250 without mounting distant editors', async () => {
    const show = editorViewport()
    const mounts = vi.spyOn(Editor.prototype, 'mount')
    const user = userEvent.setup()
    const react = vi.fn().mockResolvedValue(undefined)
    const comments = Array.from({ length: 300 }, (_, i) => ({
      id: String(i), user: viewer, body: `Observation ${i}`, createdAt: new Date(2026, 8, i + 1).toISOString(),
      reactions: i === 250 ? { '👍': [viewer.id] } : {},
    } as Comment))
    comments[250].body = '**Observation 250**'
    window.history.replaceState(null, '', '#comment-250')
    try {
      const { container } = render(<I18nProvider><ActivityTimeline events={[]} comments={comments} viewerId={viewer.id} onReply={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} onReaction={react}/></I18nProvider>)
      const card = container.querySelector('[data-activity-anchor="comment-250"]')!
      expect(card).toHaveAttribute('data-activity-highlight', 'enter')
      expect(mounts.mock.calls.length).toBeLessThan(10)
      expect(container).toHaveTextContent('Observation 299')
      expect(card.querySelector('.comment-body strong')).toHaveTextContent('Observation 250')
      show([card])
      await waitFor(() => expect(card.querySelector('[contenteditable="false"] strong')).toHaveTextContent('Observation 250'))
      expect(card.querySelector('[role=document]')).toHaveAccessibleName('Comment')
      await user.click(card.querySelector('.reaction-pills button')!)
      expect(react).toHaveBeenCalledWith('250', '👍')
      await user.click(card.querySelector('[aria-label="Comment options"]')!)
      await user.click(await screen.findByRole('menuitem', { name: 'Edit comment' }))
      await waitFor(() => expect(card.querySelector('[contenteditable="true"]')).toHaveTextContent('Observation 250'))
    } finally {
      mounts.mockRestore()
      vi.unstubAllGlobals()
    }
  })

  it.each([
    ['edit', 'markdown'], ['reply', 'markdown'], ['edit', 'structured'], ['reply', 'structured'],
  ])('retains an unsent %s on a %s comment through incoming changes and collapsing a thread', async (mode, format) => {
    stubEditorEnvironment()
    const show = editorViewport()
    const user = userEvent.setup()
    const saved = format === 'structured'
      ? { body: 'Original. Ready?', bodyData: { type: 'doc', content: [{ type: 'paragraph', content: [{ type: 'text', text: 'Original. Ready?' }] }] } }
      : { body: '**Original**' }
    const root = { id: '250', ...saved, version: 1, user: viewer, createdAt: '2026-09-02T00:00:00Z', reactions: {} } as Comment
    const incoming = { ...root, id: 'earlier', createdAt: '2026-09-01T00:00:00Z' }
    const timeline = (comments: Comment[]) => <I18nProvider><ActivityTimeline events={[]} comments={comments} viewerId={viewer.id} onReply={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}/></I18nProvider>
    try {
      const { rerender } = render(timeline([root]))
      const card = document.getElementById('comment-250')!
      show([card])
      if (mode === 'edit') {
        await user.click(screen.getByRole('button', { name: 'Comment options' }))
        await user.click(await screen.findByRole('menuitem', { name: 'Edit comment' }))
      } else await user.click(screen.getByRole('button', { name: 'Reply' }))
      const box = await screen.findByRole('textbox')
      await user.click(box)
      await user.keyboard('unsent')
      show([])
      rerender(timeline([incoming, { ...root, version: 2, body: 'Remote', bodyData: undefined, resolved: true }]))
      expect(box).toHaveFocus()
      expect(box).toHaveTextContent('unsent')
      show([card])
      const toggle = screen.getByRole('button', { name: /resolved comment from/ })
      await user.click(toggle)
      expect(toggle).toHaveAttribute('aria-expanded', 'false')
      await user.click(toggle)
      expect(box).toBeInTheDocument()
      expect(box).toHaveTextContent('unsent')
    } finally { vi.unstubAllGlobals() }
  })

  it('opens an already collapsed thread when a link targets a reply', () => {
    const root = { id: 'root', body: 'Root', user: viewer, createdAt: '2026-09-01T00:00:00Z', resolved: true, reactions: {} } as Comment
    const comments = [root, { ...root, id: '250', parentId: root.id, body: 'Linked' }]
    const props = { comments, events: [], viewerId: viewer.id, onReply: vi.fn(), onEdit: vi.fn(), onDelete: vi.fn(), onReaction: vi.fn() }
    const { rerender } = render(<I18nProvider><ActivityTimeline {...props}/></I18nProvider>)
    const toggle = screen.getByRole('button', { name: /resolved comments from/ })
    expect(toggle).toHaveAttribute('aria-expanded', 'false')
    rerender(<I18nProvider><ActivityTimeline {...props} highlightTarget={{ kind: 'comment', id: '250', key: 'notice' }}/></I18nProvider>)
    expect(toggle).toHaveAttribute('aria-expanded', 'true')
    expect(document.getElementById('comment-250')).toHaveAttribute('data-activity-highlight', 'enter')
  })

  it('supports comment deep links without highlighting a different entry for stale IDs', () => {
    window.history.replaceState(null,'','#comment-comment-one')
    const comment = {id:'comment-one',body:'Linked comment',user:viewer,createdAt:'2026-09-01T00:00:00Z',reactions:{}} as Comment
    const props = {events:[],comments:[comment],viewerId:viewer.id,onReply:vi.fn(),onEdit:vi.fn(),onDelete:vi.fn(),onReaction:vi.fn()}
    const {container,rerender} = render(<I18nProvider><ActivityTimeline {...props}/></I18nProvider>)
    expect(container.querySelector('[data-activity-anchor="comment-comment-one"]')).toHaveAttribute('data-activity-highlight','enter')
    rerender(<I18nProvider><ActivityTimeline {...props} highlightTarget={{kind:'comment',id:'deleted',key:'missing'}}/></I18nProvider>)
    expect(container.querySelector('[data-activity-highlight]')).toBeNull()
  })

  it('lets a comment link override notification focus, then resets when another notification opens', () => {
    const comment = {id:'comment-one',body:'Linked comment',user:viewer,createdAt:'2026-09-01T00:00:00Z',reactions:{}} as Comment
    const events = [{id:'first',createdAt:'2026-09-01T00:00:00Z',type:'issue.created',actor:viewer,metadata:{}}] as ActivityEvent[]
    const props = {events,comments:[comment],viewerId:viewer.id,onReply:vi.fn(),onEdit:vi.fn(),onDelete:vi.fn(),onReaction:vi.fn()}
    const {container,rerender} = render(<I18nProvider><ActivityTimeline {...props} highlightTarget={{kind:'activity',id:'first',key:'notification-1'}}/></I18nProvider>)
    fireEvent.click(container.querySelector('a[href="#comment-comment-one"]')!)
    expect(container.querySelector('[data-activity-anchor="comment-comment-one"]')).toHaveAttribute('data-activity-highlight','enter')
    expect(container.querySelector('#activity-first')).not.toHaveAttribute('data-activity-highlight')
    rerender(<I18nProvider><ActivityTimeline {...props} highlightTarget={{kind:'activity',id:'first',key:'notification-2'}}/></I18nProvider>)
    expect(container.querySelector('#activity-first')).toHaveAttribute('data-activity-highlight','enter')
    expect(container.querySelector('[data-activity-anchor="comment-comment-one"]')).not.toHaveAttribute('data-activity-highlight')
  })

  it('filters autosaves before counting older entries and preserves meaningful history', () => {
    const events: ActivityEvent[] = Array.from({ length: 20 }, (_, i) => ({ id: `save-${i}`, createdAt: '2026-09-08T06:00:00Z', type: 'issue.updated', actor: viewer, metadata: { description: 'updated', descriptionBefore: 'old', descriptionStateBefore: 'private snapshot' } }))
    events.unshift({ id: 'created', createdAt: '2026-08-01T00:00:00Z', type: 'issue.created', actor: viewer, metadata: {} })
    const { container } = render(<I18nProvider><ActivityTimeline events={events} comments={[]} viewerId={viewer.id} context={makeBootstrap()} onReply={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}/></I18nProvider>)
    expect(screen.getByText(/^created$/)).toBeVisible()
    expect(screen.queryByText(/older activities/)).not.toBeInTheDocument()
    expect(container.querySelectorAll('.timeline-item')).toHaveLength(1)
    expect(container.textContent).not.toMatch(/descriptionBefore|private snapshot|changed description/)
    expect(container.querySelector('.activity-time time')).toHaveAttribute('dateTime', '2026-08-01T00:00:00Z')
  })

  it('copies a link to the specific comment, including its anchor', async () => {
    const user = userEvent.setup()
    const copy = vi.spyOn(navigator.clipboard, 'writeText').mockResolvedValue()
    const comment = { id: 'comment-one', body: 'Hello', user: viewer, createdAt: '2026-09-08T06:00:00Z', reactions: {} } as Comment
    render(<I18nProvider><ActivityTimeline events={[]} comments={[comment]} viewerId={viewer.id} onReply={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}/></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Comment options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Copy link to comment' }))
    expect(copy).toHaveBeenCalledWith(`${location.href.split('#')[0]}#comment-comment-one`)
  })

  it('subscribes to and mutes a single comment thread', async () => {
    const user = userEvent.setup()
    const other = { ...viewer, id: 'someone-else', displayName: 'Someone' }
    const root = { id: 'root', body: 'Question', user: other, createdAt: '2026-09-08T06:00:00Z', reactions: {} } as Comment
    const change = vi.fn().mockResolvedValue(undefined)
    const props = { events: [], comments: [root], viewerId: viewer.id, onReply: vi.fn(), onEdit: vi.fn(), onDelete: vi.fn(), onReaction: vi.fn(), onThreadSubscription: change }
    const { rerender } = render(<I18nProvider><ActivityTimeline {...props}/></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Comment options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Subscribe to thread' }))
    expect(change).toHaveBeenCalledWith('root', 'subscribed')
    await user.click(screen.getByRole('button', { name: 'Comment options' }))
    await user.click(screen.getByRole('menuitem', { name: 'Unsubscribe from thread' }))
    expect(change).toHaveBeenLastCalledWith('root', null)

    // Participants follow implicitly, so unsubscribing mutes the thread.
    const reply = { ...root, id: 'reply', parentId: 'root', user: viewer }
    rerender(<I18nProvider><ActivityTimeline {...props} comments={[{ ...root, id: 'root-2' }, { ...reply, parentId: 'root-2' }]}/></I18nProvider>)
    await user.click(screen.getAllByRole('button', { name: 'Comment options' })[0])
    await user.click(screen.getByRole('menuitem', { name: 'Unsubscribe from thread' }))
    expect(change).toHaveBeenLastCalledWith('root-2', 'muted')
    await user.click(screen.getAllByRole('button', { name: 'Comment options' })[0])
    expect(screen.getByRole('menuitem', { name: 'Unmute thread' })).toBeInTheDocument()
  })

  it('parses markdown comments and replies through RichComment', async () => {
    const comment = { id: 'comment-one', version: 1, body: '## Root heading\n\nRoot paragraph.', user: viewer, createdAt: '2026-09-01T00:00:00Z', reactions: {} } as Comment
    const reply = { ...comment, id: 'reply-one', parentId: 'comment-one', version: 2, body: '- reply item' }
    render(<I18nProvider><ActivityTimeline events={[]} comments={[comment, reply]} viewerId={viewer.id} onReply={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}/></I18nProvider>)
    expect(await screen.findByRole('heading', { name: 'Root heading' })).toBeVisible()
    expect(screen.getByText('Root paragraph.')).toBeVisible()
    expect(screen.getByText('reply item')).toBeVisible()
    expect(screen.getByRole('list')).toBeVisible()
  })

  it.for(['typing', 'another thread', 'reopened'])('keeps the current reply editor after a delayed send with %s', async (mode, { onTestFinished }) => {
    stubEditorEnvironment()
    onTestFinished(() => { vi.unstubAllGlobals() })
    const user = userEvent.setup()
    const root = { id: 'root', body: 'Note', user: viewer, version: 1, createdAt: '2026-09-01T00:00:00Z', reactions: {} }
    let finish!: () => void
    const reply = vi.fn().mockImplementationOnce(() => new Promise<void>(done => { finish = done })).mockResolvedValue(undefined)
    render(<I18nProvider><ActivityTimeline events={[]} comments={[root, { ...root, id: 'other' }]} viewerId={viewer.id} onReply={reply} onEdit={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}/></I18nProvider>)
    const open = () => user.click(screen.getAllByRole('button', { name: 'Reply' })[0])
    const editor = () => screen.findByRole('textbox', { name: 'Leave a reply…' })
    const send = () => user.click(screen.getByRole('button', { name: 'Submit comment' }))
    await open()
    await user.type(await editor(), 'First')
    await send()
    expect(reply.mock.calls[0][0]).toBe('First')
    if (mode === 'reopened') await user.click(screen.getByText('Cancel'))
    if (mode !== 'typing') await open()
    const current = await editor()
    await user.type(current, 'Second')
    expect(current).toHaveTextContent('Second')
    await act(async () => finish())
    expect(current).toBeInTheDocument()
    expect(current).toHaveTextContent('Second')
    await send()
    expect(reply.mock.calls[1][0]).toBe('Second')
    expect(reply.mock.calls[1][2]).toBe(mode === 'another thread' ? 'other' : 'root')
    expect(current).not.toBeInTheDocument()
  })

  it('keeps reply composer commands separate from its text cancel action', async () => {
    const user = userEvent.setup()
    const comment = { id: 'comment-one', body: 'Reply here', user: viewer, createdAt: '2026-09-01T00:00:00Z', reactions: {} } as Comment
    const { container } = render(<I18nProvider><ActivityTimeline events={[]} comments={[comment]} viewerId={viewer.id} onReply={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}/></I18nProvider>)

    await user.click(screen.getByRole('button', { name: 'Reply' }))
    const cancel = screen.getByRole('button', { name: 'Cancel' })
    const send = screen.getByRole('button', { name: 'Submit comment' })
    expect(container.querySelector('.composer-tools')).toBeInTheDocument()
    expect(cancel).toHaveClass('composer-cancel')
    expect(cancel).not.toHaveClass('composer-send')
    expect(send).toHaveClass('composer-send')
    expect(cancel.className).toContain('px-2')
    expect(send.className).toContain('size-7')
    expect(container.querySelector('.composer-tools')?.parentElement).toHaveClass('composer-toolbar')
    expect(screen.queryByRole('button', { name: 'Bold' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Italic' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Code' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Link' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Mention' })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Attach images, files, or videos' })).toBeVisible()
  })

  describe('referenced resources', () => {
    // Hours apart, so consecutive field changes are not folded into one row.
    const eventOf = (id: string, type: string, metadata: Record<string, string>): ActivityEvent => ({ id, type, createdAt: `2026-09-01T${String(Number(id.replace(/\D/g, '')) % 24).padStart(2, '0')}:00:00Z`, actor: viewer, metadata })
    const renderTimeline = (events: ActivityEvent[], data: BootstrapData) => render(<I18nProvider><MemoryRouter><WorkspaceStoreProvider account={null} data={data} session={null}>
      <ActivityTimeline events={events} comments={[]} context={data} viewerId={viewer.id} onReply={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}/>
    </WorkspaceStoreProvider></MemoryRouter></I18nProvider>)

    it('renders the project, cycle, label, milestone and related issue an event names as chips', async () => {
      const data = mentionFixture({ issues: [makeIssue(), makeIssue({ id: 'issue-2', identifier: 'TST-2', title: 'Second issue' })] })
      const { container } = renderTimeline([
        eventOf('e1', 'issue.updated', { project: 'project-1' }),
        eventOf('e2', 'issue.updated', { projectMilestone: 'milestone-1' }),
        eventOf('e3', 'issue.updated', { cycle: 'cycle-1' }),
        eventOf('e4', 'issue.updated', { labels: 'label-1' }),
        eventOf('e5', 'issue.relation_added', { type: 'duplicate', relatedIssueId: 'issue-2' }),
      ], data)
      expect(container.querySelector('#activity-e1')).toHaveTextContent('added to Project one')
      const rows = (id: string) => container.querySelector(`#activity-${id}`) as HTMLElement
      await waitFor(() => expect(rows('e1').querySelector('a[data-agent-entity="project"]')).toHaveAttribute('href', mentionUrls.project))
      expect(rows('e2').querySelector('a[data-agent-entity="milestone"]')).toHaveTextContent('Alpha')
      expect(rows('e3').querySelector('a[data-agent-entity="cycle"]')).toHaveAttribute('href', mentionUrls.cycle)
      expect(rows('e4').querySelector('a[data-agent-entity="label"]')).toHaveTextContent('Feature')
      const duplicate = rows('e5')
      expect(duplicate).toHaveTextContent('marked this issue as a duplicate of')
      expect(duplicate.querySelector('a[data-agent-entity="issue"]')).toHaveAttribute('href', '/workspace/issue/TST-2/second-issue')
      expect(container.querySelector('.timeline')?.textContent).not.toContain('](')
    })

    it('renders a related-issue relation as an inline link instead of a chip', async () => {
      const original = window.matchMedia
      Object.defineProperty(window, 'matchMedia', {
        configurable: true,
        writable: true,
        value: (query: string) => ({ matches: query === '(max-width: 767px)', media: query, onchange: null, addEventListener: () => undefined, removeEventListener: () => undefined, addListener: () => undefined, removeListener: () => undefined, dispatchEvent: () => false }),
      })
      try {
        const data = mentionFixture({ issues: [makeIssue(), makeIssue({ id: 'issue-2', identifier: 'TST-2', title: 'Second issue' })] })
        const { container } = renderTimeline([eventOf('e1', 'issue.relation_added', { type: 'related', relatedIssueId: 'issue-2' })], data)
        const row = container.querySelector('#activity-e1') as HTMLElement
        expect(row).toHaveTextContent('added related issue TST-2 Second issue')
        const link = row.querySelector('a.activity-relation-link') as HTMLAnchorElement
        expect(link).toHaveAttribute('href', '/workspace/issue/TST-2/second-issue')
        expect(link.querySelector('b')).toHaveTextContent('TST-2')
        expect(row.querySelector('[data-agent-entity="issue"]')).toBeNull()
        expect(row.querySelector('.activity-event-icon svg')).toHaveAttribute('data-action-glyph', 'related')
      } finally {
        window.matchMedia = original
      }
    })

    it('fetches the parent issue the paged client does not hold and keeps a placeholder when it is gone', async () => {
      resetAgentRecordCache()
      const remote = makeIssue({ id: '0a1b2c3d-1111-2222-3333-444455556666', identifier: 'TST-9', title: 'Remote parent' })
      mocked.fetchIssueRecord.mockReset().mockImplementation(async (id: string) => { if (id === remote.id) return remote; throw new Error('not found') })
      const data = mentionFixture({ issueCollectionPaged: true, issues: [], projects: [] })
      const { container } = renderTimeline([eventOf('e1', 'issue.updated', { parent: remote.id }), eventOf('e2', 'issue.relation_added', { type: 'blocked_by', relatedIssueId: '0a1b2c3d-9999-2222-3333-444455556666' })], data)
      await waitFor(() => expect(container.querySelector('#activity-e1 a[data-agent-entity="issue"]')).toHaveTextContent('TST-9 Remote parent'))
      expect(container.querySelector('#activity-e1')).toHaveTextContent('set parent to')
      await waitFor(() => expect(container.querySelector('#activity-e2 [data-agent-entity="issue"]')).toHaveAttribute('data-mention-state', 'missing'))
      expect(container.querySelector('#activity-e2')).toHaveTextContent('marked this issue as blocked by another issue')
    })
  })
})

it('keeps rich comment layout in place above the viewport while simple paragraphs stay searchable', async () => {
  editorViewport()
  const bounds = vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, -4000, 600, 80))
  const bodies = [
    '![Chart](/picture.svg)', '::video[Recording](/video.mp4)', '::file[Notes](/notes.txt)',
    '|A|B|\n|---|---|\n|1|2|', '```js\nconst a = 1\n```', '- [x] Reviewed', '@Viewer',
    '[Launch plan](/workspace/document/plan-abc)', 'TST-1', '$$\nx^2\n$$', 'Only **marks**',
  ]
  const comments = bodies.map((body, i) => ({ id: String(i), user: viewer, body, createdAt: '2026-09-02T00:00:00Z', reactions: {} } as Comment))
  try {
    const { container } = render(<I18nProvider><MemoryRouter><ActivityTimeline events={[]} comments={comments} viewerId={viewer.id} onReply={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}/></MemoryRouter></I18nProvider>)
    const rows = [...container.querySelectorAll('.comment-body')]
    expect(rows).toHaveLength(bodies.length)
    for (const row of rows.slice(0, -1)) expect(row.querySelector('[contenteditable=false]')).toBeInTheDocument()
    expect(rows.at(-1)?.querySelector('strong')).toHaveTextContent('marks')
    expect(rows.at(-1)?.querySelector('[contenteditable]')).toBeNull()
  } finally {
    bounds.mockRestore()
    vi.unstubAllGlobals()
  }
})

it('renders unopened replies only for the print and keeps the toggle collapsed', () => {
  editorViewport()
  const root = { id: 'r', body: 'Root', resolved: true, user: viewer, createdAt: '2026-09-02T00:00:00Z', reactions: {} } as Comment
  try {
    const { container } = render(<I18nProvider><ActivityTimeline events={[]} comments={[root, { ...root, id: 'ans', parentId: 'r', body: '**Reply**' }]} viewerId={viewer.id} onReply={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}/></I18nProvider>)
    const toggle = screen.getByRole('button', { name: /resolved comments from/ })
    expect(container.querySelector('#comment-ans')).toBeNull()
    act(() => { window.dispatchEvent(new Event('beforeprint')) })
    expect(container.querySelector('#comment-ans [contenteditable=false] strong')).toHaveTextContent('Reply')
    act(() => { window.dispatchEvent(new Event('afterprint')) })
    expect(container.querySelector('#comment-ans')).toBeNull()
    expect(toggle).toHaveAttribute('aria-expanded', 'false')
  } finally { vi.unstubAllGlobals() }
})

it.each([0, 1])('prints published text and retains hidden drafts while editing comment %i', async index => {
  stubEditorEnvironment()
  const user = userEvent.setup()
  const root = { id: 'root', body: 'Published root', resolved: true, user: viewer, createdAt: '2026-09-02T00:00:00Z', reactions: {} } as Comment
  const reply = { ...root, id: 'answer', parentId: root.id, body: 'Published reply' }
  const { container } = render(<I18nProvider><MemoryRouter>
    <ActivityTimeline events={[]} comments={[root, reply]} viewerId={viewer.id} onReply={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}/>
    <Composer initialValue="Unsent comment"/>
  </MemoryRouter></I18nProvider>)
  const toggle = screen.getByRole('button', { name: /resolved comments from/ })
  let draft!: HTMLElement
  let edit!: HTMLElement
  try {
    await user.click(toggle)
    await user.click(screen.getByRole('button', { name: 'Reply' }))
    draft = container.querySelector<HTMLElement>('.comment-thread__composer [contenteditable=true]')!
    await user.click(draft)
    await user.keyboard('Unsent reply')
    await user.click(screen.getAllByRole('button', { name: 'Comment options' })[index])
    await user.click(await screen.findByText('Edit comment'))
    edit = container.querySelector<HTMLElement>('.comment-card .composer [contenteditable=true]')!
    await user.click(edit)
    await user.keyboard('Unsent edit')
    await user.click(toggle)
    act(() => { window.dispatchEvent(new Event('beforeprint')) })
    const forms = container.querySelectorAll('.composer')
    expect(forms).toHaveLength(3)
    for (const form of forms) expect(form).not.toBeVisible()
    expect(container.querySelector('#comment-root .comment-body')).toHaveTextContent(root.body)
    expect(container.querySelector('#comment-answer .comment-body')).toHaveTextContent(reply.body)
  } finally {
    act(() => { window.dispatchEvent(new Event('afterprint')) })
    vi.unstubAllGlobals()
  }
  await user.click(toggle)
  expect(draft).toHaveTextContent('Unsent reply')
  expect(edit).toHaveTextContent('Unsent edit')
  expect(screen.getByText('Unsent comment')).toBeVisible()
})
