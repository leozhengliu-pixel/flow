import { parseAppRoute } from "@/lib/app-routes"
import { Editor } from '@tiptap/core'
import { editorViewport } from '@/test/editor-viewport'
import * as cardModel from './pulse-card-model'
import { act, fireEvent, render, renderHook, screen, waitFor, within } from '@testing-library/react'
import { StrictMode } from 'react'
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { TooltipProvider } from '@/components/ui/tooltip'
import { ApiError, fetchInitiativeProjectUpdatesSubscription, fetchPulseFeed, markPulseSeen, setInitiativeProjectUpdatesSubscription, uploadInitiativeCommentAttachment, uploadProjectCommentAttachment } from '@/lib/api'
import * as subscriptions from '@/lib/pulse-subscriptions'
import userEvent from '@testing-library/user-event'
import { makeBootstrap, project, teammate, viewer } from '@/test/fixtures'
import type { BootstrapData, PulseFeedPage, PulseItem, SavedView } from '@/types/flow'
import { FeedStableLastSeen } from './feed-stable-last-seen'
import { PulsePage } from './pulse-page'
import { recordPulseSeen, resetPulseSeenForTests, usePulseFeed } from './use-pulse-feed'

vi.mock('@/lib/api', async original => ({
  ...(await original<typeof import('@/lib/api')>()),
  fetchPulseFeed: vi.fn(),
  fetchPulseUnread: vi.fn(async () => ({ count: 0 })),
  markPulseSeen: vi.fn(async () => ({})),
  updateUserSettings: vi.fn(async () => ({})),
  listProjectHistory: vi.fn(async () => ({ nodes: [] })),
  setInitiativeProjectUpdatesSubscription: vi.fn(async (_id: string, subscribed: boolean) => ({ subscribed })),
  fetchInitiativeProjectUpdatesSubscription: vi.fn(async () => ({ subscribed: false })),
  uploadProjectCommentAttachment: vi.fn(async (_id: string, file: File) => ({ id: 'att-p', title: file.name, url: `/uploads/p_${file.name}`, contentType: file.type, size: file.size })),
  uploadInitiativeCommentAttachment: vi.fn(async (_id: string, file: File) => ({ id: 'att-i', title: file.name, url: `/uploads/i_${file.name}`, contentType: file.type, size: file.size })),
}))

function pulseItem(id: string, createdAt: string, overrides: Partial<PulseItem> = {}): PulseItem {
  return {
    id,
    kind: 'project',
    source: { id: project.id, name: project.name, url: '/workspace/project/project-one/updates', icon: 'Project', color: '#5e6ad2' },
    reasons: [{ type: 'projectMember', sourceIds: [project.id] }],
    subscribed: true,
    update: { id: `update-${id}`, projectId: project.id, body: `Body of ${id}`, health: 'onTrack', createdAt, user: teammate, comments: [], reactions: {}, attachments: [] },
    ...overrides,
  } as PulseItem
}

function page(items: PulseItem[], extra: Partial<PulseFeedPage> = {}): PulseFeedPage {
  return { items, unreadCount: 0, ...extra }
}

const savedView = { id: 'view-1', name: 'Design feed', description: '', resource: 'pulse', scope: 'personal', ownerId: viewer.id, view: 'all', filters: [], display: {}, createdAt: '2026-09-01T00:00:00Z', updatedAt: '2026-09-01T00:00:00Z' } as SavedView

function data(overrides: Partial<BootstrapData> = {}) {
  return makeBootstrap({
    savedViews: [savedView],
    userSettings: { [viewer.id]: { userId: viewer.id, pulseWelcomeDismissed: true, pulseSchedule: 'weekly' } as BootstrapData['userSettings'][string] },
    teamMembers: [],
    ...overrides,
  })
}

function renderPage(props: Partial<Parameters<typeof PulsePage>[0]> = {}) {
  const handlers = {
    onNavigateView: vi.fn(), onNavigateSavedView: vi.fn(), onNavigate: vi.fn(),
    onCreateSavedView: vi.fn(), onUpdateSavedView: vi.fn(), onDeleteSavedView: vi.fn(),
    onCreateProject: vi.fn(), onCommentProject: vi.fn(), onReactProject: vi.fn(), onUploadProjectAttachment: vi.fn(), 
    onCreateInitiative: vi.fn(), onCommentInitiative: vi.fn(), onReactInitiative: vi.fn(), onUploadInitiativeAttachment: vi.fn(),
  }
  const result = render(<TooltipProvider><I18nProvider><PulsePage data={data()} view="following" {...handlers} {...props}/></I18nProvider></TooltipProvider>)
  return { ...result, handlers: { ...handlers, ...props } }
}

function observePaging() {
  let scroll: () => void
  vi.stubGlobal('IntersectionObserver', class {
    callback: (entries: { isIntersecting: boolean }[]) => void
    constructor(callback: (entries: { isIntersecting: boolean }[]) => void) { this.callback = callback }
    observe(element: Element) {
      if (element.closest('.pulse-feed-sentinel')) scroll = () => this.callback([{ isIntersecting: true }])
    }
    disconnect() {}
  })
  return () => act(async () => scroll())
}

function updates(count: number) {
  return Array.from({ length: count }, (_, i) => pulseItem(String(i + 1), new Date(Date.now() - i * 1000).toISOString()))
}

function pendingPage() {
  let finish!: (result: PulseFeedPage) => void
  const promise = new Promise<PulseFeedPage>(resolve => { finish = resolve })
  return { promise, finish: (result: PulseFeedPage) => act(async () => finish(result)) }
}

async function renderFeed(view: 'following' | 'popular' | 'all') {
  const feed = renderHook(tab => usePulseFeed({ view: tab, config: { filters: [], match: 'all' } }, { workspaceKey: 'workspace' }), { initialProps: view })
  await waitFor(() => expect(feed.result.current.loading).toBe(false))
  return feed
}

async function probeFeed(event = 'flow:pulse-activity') {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  act(() => { window.dispatchEvent(new CustomEvent(event)) })
  await act(async () => { await vi.advanceTimersByTimeAsync(600) })
  vi.useRealTimers()
}

beforeEach(() => {
  localStorage.clear()
  localStorage.setItem('flow:locale', 'en-US')
  FeedStableLastSeen.clear()
  resetPulseSeenForTests()
  vi.mocked(fetchPulseFeed).mockReset()
  vi.mocked(markPulseSeen).mockClear()
  vi.stubGlobal('IntersectionObserver', class { observe() {} disconnect() {} unobserve() {} })
})
afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

describe('Pulse page', () => {
  it('draws only added Pulse cards on scroll, arrival and reply', async () => {
    const scroll = observePaging()
    const items = updates(16)
    const fresh = pulseItem('new', new Date(Date.now() + 1000).toISOString())
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(items)).mockResolvedValue(page([fresh, ...structuredClone(items)]))
    const links = vi.spyOn(cardModel, 'pulseUpdateLink')
    onTestFinished(() => { links.mockRestore() })
    const initial = data()
    const { rerender, handlers } = renderPage({ data: initial, view: 'all' })
    await screen.findByText('Body of 1')
    expect.soft(links).toHaveBeenCalledTimes(6)
    links.mockClear()
    await scroll()
    expect(screen.getByText('Body of 16')).toBeInTheDocument()
    expect.soft(links).toHaveBeenCalledTimes(10)
    links.mockClear()
    await probeFeed()
    const send = vi.fn().mockResolvedValue(fresh.update)
    rerender(<TooltipProvider><I18nProvider><PulsePage {...handlers} view="all" data={structuredClone(initial)} onCommentProject={send}/></I18nProvider></TooltipProvider>)
    expect.soft(links).toHaveBeenCalledTimes(0)
    links.mockClear()
    fireEvent.click(screen.getByText('New update available'))
    const card = (await screen.findByText('Body of new')).closest<HTMLElement>('[data-pulse-item]')!
    expect.soft(links).toHaveBeenCalledTimes(1)
    fireEvent.click(within(card).getByRole('button', { name: 'Leave a comment' }))
    const box = await within(card).findByRole('textbox') as HTMLElement & { editor: Editor }
    act(() => { box.editor.commands.insertContent('My reply') })
    expect(box).toHaveTextContent('My reply')
    await act(async () => { fireEvent.click(within(card).getByRole('button', { name: 'Comment' })) })
    expect(send).toHaveBeenCalledWith(project.id, fresh.update.id, 'My reply', expect.any(Object))
    expect(links.mock.calls.filter(([item]) => item.id !== fresh.id)).toHaveLength(0)
  })

  it('redraws only the renamed author’s posts across two full feeds of 100', async () => {
    const links = vi.spyOn(cardModel, 'pulseUpdateLink')
    onTestFinished(() => { links.mockRestore() })
    const feeds = []
    for (const view of ['following', 'all'] as const) {
      const scroll = observePaging()
      const items = updates(100)
      for (const item of items.slice(1)) item.update.user = viewer
      vi.mocked(fetchPulseFeed).mockResolvedValue(page(items))
      const feed = renderPage({ view })
      await within(feed.container).findByText('Body of 1')
      for (let i = 0; i < 10; i++) await scroll()
      feeds.push(feed)
    }
    expect(links).toHaveBeenCalledTimes(200)
    links.mockClear()
    const users = [viewer, { ...teammate, displayName: 'Fresh name', avatarUrl: '/fresh.png' }]
    for (const { rerender, handlers } of feeds) {
      rerender(<TooltipProvider><I18nProvider><PulsePage view="following" {...handlers} data={data({ users })}/></I18nProvider></TooltipProvider>)
    }
    expect.soft(links.mock.calls.map(([item]) => item.id)).toEqual(['1', '1'])
    for (const { container } of feeds) {
      expect.soft(container.querySelector('.pulse-post-author')).toHaveTextContent('Fresh name')
      expect.soft(container.querySelector('.pulse-byline-avatar img')).toHaveAttribute('src', '/fresh.png')
    }
  })

  it('shows current bylines when opening replies to a subscribed update', async () => {
    const [item] = updates(1)
    item.update.comments = [{ id: 'reply', version: 1, body: 'Reply', user: teammate, createdAt: item.update.createdAt, reactions: {} }]
    vi.mocked(fetchPulseFeed).mockResolvedValue(page([item]))
    const member = { ...teammate, displayName: 'Fresh name', avatarUrl: '/fresh.png' }
    const { container } = renderPage({ data: data({ users: [viewer, member] }) })
    fireEvent.click(await screen.findByRole('button', { name: 'Open comments' }))
    expect(container.querySelector('.pulse-post-comment strong')).toHaveTextContent('Fresh name')
    expect(container.querySelector('.pulse-post-comment img')).toHaveAttribute('src', '/fresh.png')
  })

  it('keeps an unsent reply through a remote edit and uses the latest post menu', async () => {
    const [item] = updates(1)
    const edited = structuredClone(item)
    edited.source = { ...item.source, name: 'Renamed project', url: '/workspace/project/renamed/updates' }
    edited.update.body = 'Revised by teammate'
    edited.update.reactions = { like: [teammate.id] }
    edited.update.user = { ...teammate, displayName: 'New author name', avatarUrl: '/new-avatar.png' }
    edited.subscribed = false
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page([item])).mockResolvedValue(page([edited]))
    const { rerender, handlers } = renderPage({ view: 'all' })
    const card = (await screen.findByText('Body of 1')).closest<HTMLElement>('[data-pulse-item]')!
    fireEvent.click(within(card).getByRole('button', { name: 'Leave a comment' }))
    const box = await within(card).findByRole('textbox') as HTMLElement & { editor: Editor }
    act(() => { box.editor.commands.insertContent('Still writing') })
    await probeFeed()
    expect(card).toHaveTextContent('Revised by teammate')
    expect(card).toHaveTextContent('Renamed project')
    expect(card).toHaveTextContent('New author name')
    expect(card.querySelector('.pulse-byline-avatar img')).toHaveAttribute('src', '/new-avatar.png')
    expect(within(card).getByRole('button', { name: /like/ })).toHaveTextContent('like1')
    const navigate = vi.fn()
    rerender(<TooltipProvider><I18nProvider><PulsePage {...handlers} view="all" data={data()} onNavigate={navigate}/></I18nProvider></TooltipProvider>)
    await userEvent.click(within(card).getByRole('button', { name: 'Post actions' }))
    expect(await screen.findByRole('menuitem', { name: 'Subscribe to this project' })).toBeInTheDocument()
    await userEvent.click(screen.getByRole('menuitem', { name: 'Go to update in project' }))
    expect(navigate).toHaveBeenCalledWith(edited.source.url)
    expect(within(card).getByRole('textbox')).toBe(box)
    expect(box).toHaveTextContent('Still writing')
  })

  it('keeps the draft editor on a For me card when unsubscribing', async () => {
    const toggle = vi.spyOn(subscriptions, 'changePulseSubscription').mockResolvedValue(false)
    onTestFinished(() => { toggle.mockRestore() })
    vi.mocked(fetchPulseFeed).mockResolvedValue(page(updates(1)))
    renderPage()
    fireEvent.click(await screen.findByRole('button', { name: 'Leave a comment' }))
    const box = await screen.findByRole('textbox') as HTMLElement & { editor: Editor }
    act(() => { box.editor.commands.insertContent('Unsent text') })
    await userEvent.click(screen.getByRole('button', { name: 'Post actions' }))
    await userEvent.click(await screen.findByRole('menuitem', { name: 'Unsubscribe from this project' }))
    expect(toggle).toHaveBeenCalledWith('project', project.id, false)
    expect(box).toBeInTheDocument()
    expect(box).toHaveTextContent('Unsent text')
  })

  it('keeps distant posts and replies searchable without opening their editors', async () => {
    const show = editorViewport()
    const items = updates(20)
    for (const item of items) item.update.body = `**Post ${item.id}**`
    const first = items[0]
    first.update.comments = Array.from({ length: 30 }, (_, i) => ({
      id: String(i), version: 1, body: `**Response ${i}**`, createdAt: first.update.createdAt, user: teammate, reactions: {},
    }))
    vi.mocked(fetchPulseFeed).mockResolvedValue(page(items))
    const mounts = vi.spyOn(Editor.prototype, 'mount')
    try {
      const { container, handlers } = renderPage()
      const post = await screen.findByText('Post 1')
      const card = post.closest<HTMLElement>('[data-pulse-item]')!
      expect(screen.getByText('Post 6').tagName).toBe('STRONG')
      expect(mounts).not.toHaveBeenCalled()
      show([card])
      expect(mounts).toHaveBeenCalledTimes(1)
      fireEvent.click(within(card).getByRole('button', { name: 'Open comments' }))
      const box = await within(card).findByRole('textbox', { name: 'Leave a comment…' }) as HTMLElement & { editor: Editor }
      expect(mounts).toHaveBeenCalledTimes(2)
      expect(screen.getByText('Response 29')).toBeInTheDocument()
      act(() => { box.editor.commands.insertContent('Unsent reply') })
      show([container.querySelector('.pulse-feed-sentinel')!])
      show([screen.getByText('Post 16').closest('[data-pulse-item]')!])
      expect(mounts).toHaveBeenCalledTimes(3)
      show([card.querySelector('.pulse-post-body')!])
      expect(box).toHaveTextContent('Unsent reply')
      fireEvent.click(card.querySelector('.pulse-post-byline')!)
      expect(card.querySelector('.pulse-post-byline')).toHaveAttribute('href', cardModel.pulseUpdateLink(first))
      expect(handlers.onNavigate).toHaveBeenCalledWith(`${first.source.url}#update-${first.update.id}`)
    } finally { mounts.mockRestore() }
  })

  it('loads the For me tab from the feed API and switches tabs with 1–3 and custom feeds with 4', async () => {
    vi.mocked(fetchPulseFeed).mockResolvedValue(page([pulseItem('a', new Date().toISOString())]))
    const { handlers } = renderPage()
    expect(await screen.findByText('Body of a')).toBeInTheDocument()
    expect(vi.mocked(fetchPulseFeed).mock.calls[0][0]).toMatchObject({ view: 'following', limit: 30 })
    const tabs = screen.getByRole('navigation', { name: 'Pulse views' })
    expect(within(tabs).getByRole('link', { name: 'For me' })).toHaveAttribute('aria-current', 'page')
    expect(within(tabs).getByRole('link', { name: 'Popular' })).toHaveAttribute('href', '/workspace/pulse/popular')
    expect(within(tabs).getByRole('link', { name: 'Recent' })).toHaveAttribute('href', '/workspace/pulse/all')
    expect(within(tabs).getByRole('link', { name: 'Design feed' })).toHaveAttribute('href', '/workspace/pulse/view/view-1')

    fireEvent.keyDown(window, { key: '2' })
    expect(handlers.onNavigateView).toHaveBeenLastCalledWith('popular')
    fireEvent.keyDown(window, { key: '3' })
    expect(handlers.onNavigateView).toHaveBeenLastCalledWith('all')
    fireEvent.keyDown(window, { key: '4' })
    expect(handlers.onNavigateSavedView).toHaveBeenLastCalledWith('view-1')
    // Pulse has no search box or filter button (the reference app has neither).
    expect(screen.queryByRole('textbox', { name: 'Find in feed…' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Add filter' })).not.toBeInTheDocument()
  })

  it('keeps the card menu read-only like the reference app: no Edit or Delete, even for your own update', async () => {
    const own = pulseItem('own', new Date().toISOString())
    vi.mocked(fetchPulseFeed).mockResolvedValue(page([{ ...own, update: { ...own.update, user: viewer } } as PulseItem]))
    renderPage()
    await screen.findByText('Body of own')
    await userEvent.click(screen.getByRole('button', { name: 'Post actions' }))
    expect(await screen.findByRole('menuitem', { name: /Copy link/ })).toBeInTheDocument()
    expect(screen.queryByRole('menuitem', { name: /Edit/ })).not.toBeInTheDocument()
    expect(screen.queryByRole('menuitem', { name: /Delete/ })).not.toBeInTheDocument()
  })

  it('the comment box has an attach button that uploads picked files through the project or initiative comment endpoint', async () => {
    const initiativeItem = pulseItem('init', new Date(Date.now() - 60_000).toISOString(), {
      kind: 'initiative',
      source: { id: 'initiative-1', name: 'Initiative one', url: '/workspace/initiative/initiative-one', icon: 'Initiative', color: '#5e6ad2' },
      update: { id: 'update-init', initiativeId: 'initiative-1', body: 'Body of init', health: 'onTrack', createdAt: new Date().toISOString(), user: teammate, comments: [], reactions: {}, attachments: [] },
    } as Partial<PulseItem>)
    vi.mocked(fetchPulseFeed).mockResolvedValue(page([pulseItem('a', new Date().toISOString()), initiativeItem]))
    renderPage()
    await screen.findByText('Body of a')
    const cards = document.querySelectorAll('[data-pulse-item]')
    for (const [index, upload, id] of [[0, uploadProjectCommentAttachment, project.id], [1, uploadInitiativeCommentAttachment, 'initiative-1']] as const) {
      const card = cards[index] as HTMLElement
      await userEvent.click(within(card).getByRole('button', { name: 'Leave a comment' }))
      const attach = await within(card).findByRole('button', { name: 'Attach images, files, or videos' })
      expect(attach).toHaveAttribute('type', 'button')
      const input = card.querySelector('input[type=file]') as HTMLInputElement
      expect(input.multiple).toBe(true)
      const file = new File(['hello'], `notes-${index}.txt`, { type: 'text/plain' })
      fireEvent.change(input, { target: { files: [file] } })
      await waitFor(() => expect(upload).toHaveBeenCalledWith(id, file))
    }
  })

  it('R opens the reply composer on the active update', async () => {
    vi.mocked(fetchPulseFeed).mockResolvedValue(page([pulseItem('a', new Date().toISOString()), pulseItem('b', new Date(Date.now() - 60_000).toISOString())]))
    renderPage()
    await screen.findByText('Body of b')
    const cards = document.querySelectorAll('[data-pulse-item]')
    fireEvent.mouseEnter(cards[1])
    expect(within(cards[1] as HTMLElement).getByRole('button', { name: 'Leave a comment' })).toHaveAttribute('aria-expanded', 'false')
    fireEvent.keyDown(window, { key: 'r' })
    await waitFor(() => expect(within(cards[1] as HTMLElement).getByRole('button', { name: 'Close comments' })).toHaveAttribute('aria-expanded', 'true'))
    expect(within(cards[0] as HTMLElement).getByRole('button', { name: 'Leave a comment' })).toBeInTheDocument()
  })

  it('groups Recent by date, shows "Last seen" above already-seen items, and none of that on Popular', async () => {
    // Local noon keeps both items (1 minute and 3 hours old) inside Today in every time zone.
    vi.setSystemTime(new Date(2026, 11, 10, 12))
    const now = Date.now()
    vi.mocked(fetchPulseFeed).mockResolvedValue(page([
      pulseItem('new', new Date(now - 60_000).toISOString()),
      pulseItem('old', new Date(now - 3 * 3600_000).toISOString()),
    ], { lastSeenAt: new Date(now - 3600_000).toISOString() }))
    const view = renderPage({ view: 'all' })
    await screen.findByText('Body of old')
    expect(screen.getAllByText('Today')).toHaveLength(1)
    expect(screen.getByText('Last seen')).toBeInTheDocument()
    view.unmount()
    FeedStableLastSeen.clear()
    renderPage({ view: 'popular' })
    await screen.findByText('Body of old')
    expect(screen.queryByText('Today')).not.toBeInTheDocument()
    expect(screen.queryByText('Last seen')).not.toBeInTheDocument()
  })

  it('shows the reference app empty copy', async () => {
    vi.mocked(fetchPulseFeed).mockResolvedValue(page([]))
    renderPage()
    expect(await screen.findByText('Updates from initiatives and projects that you’re a part of or subscribed to will show here.')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'New update' })).toBeInTheDocument()
  })

  it('appends a promoted Popular update once and keeps the draft on card 30', async () => {
    const scroll = observePaging()
    const items = updates(31)
    items[30].update.reactions = { like: [viewer.id] }
    const more = pendingPage()
    const fetch = vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(items.slice(0, 30), { nextCursor: 'old' })).mockReturnValueOnce(more.promise)
    renderPage({ view: 'popular' })
    await screen.findByText('Body of 1')
    await scroll()
    await scroll()
    await scroll()
    const card = screen.getByText('Body of 30').closest<HTMLElement>('[data-pulse-item]')!
    fireEvent.click(within(card).getByRole('button', { name: 'Leave a comment' }))
    const box = await within(card).findByRole('textbox', { name: 'Leave a comment…' }) as HTMLElement & { editor: import('@tiptap/core').Editor }
    act(() => { box.editor.commands.insertContent('Unsent reply') })
    await more.finish(page([items[30], ...items.slice(0, 30)]))
    await scroll()
    expect(fetch.mock.calls[1][0]).toMatchObject({ limit: 60, cursor: undefined })
    expect([...document.querySelectorAll<HTMLElement>('[data-pulse-item]')].map(node => node.dataset.pulseItem)).toEqual(items.map(item => item.id))
    fetch.mockResolvedValueOnce(page(items.slice(1)))
    await probeFeed()
    expect(screen.queryByText('Body of 1')).not.toBeInTheDocument()
    expect(box).toBeInTheDocument()
    expect(box).toHaveTextContent('Unsent reply')
    expect(within(card).getByRole('button', { name: 'Comment' })).toBeEnabled()
  })

  it('shows a promotion at rank 45 without remounting reply 50', async () => {
    const scroll = observePaging()
    const items = updates(61)
    const fetch = vi.mocked(fetchPulseFeed).mockImplementation(async ({ limit }) => page(items.slice(0, limit), { nextCursor: 'more' }))
    renderPage({ view: 'popular' })
    await screen.findByText('Body of 1')
    for (let i = 0; i < 5; i++) await scroll()
    const card = screen.getByText('Body of 50').closest<HTMLElement>('[data-pulse-item]')!
    fireEvent.click(within(card).getByRole('button', { name: 'Leave a comment' }))
    const box = await within(card).findByRole('textbox') as HTMLElement & { editor: import('@tiptap/core').Editor }
    act(() => { box.editor.commands.insertContent('Still writing') })
    items.splice(44, 0, ...items.splice(60, 1))
    await probeFeed()
    expect(fetch.mock.calls.at(-1)?.[0].limit).toBe(60)
    await act(async () => { fireEvent.click(screen.getByText('New update available')) })
    expect(box).toBeInTheDocument()
    expect(box).toHaveTextContent('Still writing')
    expect(document.querySelectorAll('[data-pulse-item]')[44]?.getAttribute('data-pulse-item')).toBe('61')
    expect(screen.getByText('Body of 60')).toBeInTheDocument()
    expect(screen.queryByText('New update available')).not.toBeInTheDocument()
  })

  it('keeps open and drafted Recent threads across complete refreshes', async () => {
    const scroll = observePaging()
    const items = updates(9)
    const fetch = vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(items))
    renderPage({ view: 'all' })
    await screen.findByText('Body of 1')
    await scroll()
    const thread = (id: string) => within(screen.getByText('Body of ' + id).closest<HTMLElement>('[data-pulse-item]')!)
    fireEvent.click(thread('7').getByRole('button', { name: 'Leave a comment' }))
    const open = await thread('7').findByRole('textbox')
    fireEvent.click(thread('8').getByRole('button', { name: 'Leave a comment' }))
    const draft = await thread('8').findByRole('textbox') as HTMLElement & { editor: import('@tiptap/core').Editor }
    act(() => { draft.editor.commands.insertContent('Saved locally') })
    fireEvent.click(thread('8').getByRole('button', { name: 'Close comments' }))
    fetch.mockResolvedValue(page([pulseItem('new', new Date(Date.now() + 1000).toISOString()), ...items.slice(0, 6)]))
    await probeFeed()
    expect(open).toBeInTheDocument()
    expect(screen.queryByText('Body of 9')).not.toBeInTheDocument()
    await act(async () => { fireEvent.click(screen.getByText('New update available')) })
    expect(open).toBeInTheDocument()
    fireEvent.click(thread('8').getByRole('button', { name: 'Leave a comment' }))
    expect(await thread('8').findByRole('textbox')).toHaveTextContent('Saved locally')
  })

  it.each(['all', 'following', 'popular'] as const)('loads one full %s window across a gap', async view => {
    const stream = updates(130)
    const fetch = vi.mocked(fetchPulseFeed)
      .mockResolvedValueOnce(page(stream.slice(45, 75), { nextCursor: 'old' }))
      .mockResolvedValueOnce(page(stream.slice(0, 30), { nextCursor: '30' }))
      .mockResolvedValueOnce(page(stream.slice(0, 100), { nextCursor: '100' }))
    const { result } = await renderFeed(view)
    act(() => result.current.setHeld(new Map([[stream[70].id, true]])))
    await probeFeed()
    expect(result.current.newItemsCount).toBe(30)
    await act(() => result.current.showNewItems())
    expect(fetch.mock.calls.map(([query]) => query.limit)).toEqual([30, 30, 100])
    expect(fetch.mock.calls.at(-1)?.[0].cursor).toBeUndefined()
    expect(result.current.items).toEqual(stream.slice(0, 100))
    expect(result.current.newItemsCount).toBe(0)
    expect(result.current.hasMore).toBe(false)
  })

  it('drops a running continuation and uses the full answer cursor', async () => {
    const stream = updates(120)
    const old = pendingPage()
    const fetch = vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(stream.slice(45, 75), { nextCursor: 'old' }))
      .mockReturnValueOnce(old.promise).mockResolvedValueOnce(page(stream.slice(0, 30), { nextCursor: '30' }))
      .mockResolvedValueOnce(page(stream.slice(0, 60), { nextCursor: '60' })).mockResolvedValueOnce(page(stream.slice(60, 90)))
    const { result } = await renderFeed('all')
    act(() => { void result.current.loadMore() })
    await probeFeed()
    await act(() => result.current.showNewItems())
    expect(result.current.loadingMore).toBe(false)
    await old.finish(page(stream.slice(75, 105), { nextCursor: '105' }))
    await act(() => result.current.loadMore())
    expect(fetch.mock.calls.at(-1)?.[0].cursor).toBe('60')
    expect(result.current.items).toEqual(stream.slice(0, 90))
  })

  it('keeps reply 31 through 60 arrivals and ten more during paging', async () => {
    const stream = updates(150), more = pendingPage()
    const fetch = vi.mocked(fetchPulseFeed)
      .mockResolvedValueOnce(page(stream.slice(70, 100), { nextCursor: 'old' }))
      .mockResolvedValueOnce(page(stream.slice(70, 130), { nextCursor: 'old' }))
      .mockResolvedValueOnce(page(stream.slice(10, 70), { nextCursor: '70' }))
      .mockResolvedValueOnce(page(stream.slice(10, 70), { nextCursor: '70' }))
    const { result } = await renderFeed('following')
    await act(() => result.current.loadMore())
    act(() => result.current.setHeld(new Map([[stream[100].id, true]])))
    await probeFeed()
    await act(() => result.current.showNewItems())
    fetch.mockResolvedValueOnce(page(stream.slice(0, 60), { nextCursor: '60' })).mockReturnValueOnce(more.promise)
    await probeFeed()
    act(() => { void result.current.loadMore() })
    expect(fetch.mock.calls).toHaveLength(6)
    expect(fetch.mock.calls.at(-1)?.[0]).toMatchObject({ limit: 90, cursor: undefined })
    expect(result.current.loadingMore).toBe(true)
    await act(() => result.current.showNewItems())
    expect(result.current.items).toEqual([...stream.slice(0, 70), stream[100]])
    await more.finish(page(stream.slice(10, 100), { nextCursor: '100' }))
    expect(result.current.items.map(item => item.id)).toContain(stream[100].id)
    expect(result.current.items).toEqual(stream.slice(0, 101))
  })

  it('advances from the last visible card when a draft extends the list', async () => {
    const scroll = observePaging()
    const stream = updates(105)
    const fetch = vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(stream.slice(60, 90), { nextCursor: 'old' }))
      .mockImplementation(async ({ cursor }) => {
        const start = Number(cursor ?? 0)
        return page(stream.slice(start, start + 30), { nextCursor: String(start + 30) })
      })
    renderPage({ view: 'all' })
    const card = (await screen.findByText('Body of 62')).closest<HTMLElement>('[data-pulse-item]')!
    fireEvent.click(within(card).getByRole('button', { name: 'Leave a comment' }))
    const box = await within(card).findByRole('textbox') as HTMLElement & { editor: import('@tiptap/core').Editor }
    act(() => { box.editor.commands.insertContent('Draft across pages') })
    await probeFeed()
    expect(screen.getByText('New updates available').closest('button')).toHaveTextContent('30')
    await act(async () => { fireEvent.click(screen.getByText('New updates available')) })
    const ids = () => [...document.querySelectorAll<HTMLElement>('[data-pulse-item]')].map(node => node.dataset.pulseItem)
    expect(ids()).toEqual([...stream.slice(0, 30), stream[61]].map(item => item.id))
    await scroll()
    expect(ids()).toEqual([...stream.slice(0, 60), stream[61]].map(item => item.id))
    expect(box).toBeInTheDocument()
    await scroll()
    expect(fetch.mock.calls.at(-1)?.[0].cursor).toBe('60')
    expect(box).toBeInTheDocument()
    expect(box).toHaveTextContent('Draft across pages')
    expect(ids().filter(id => id === '62')).toHaveLength(1)
  })

  it('keeps rank 33 after 31 arrivals and a reaction', async () => {
    const stream = updates(120)
    const fetch = vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(stream.slice(31, 61), { nextCursor: 'old' }))
      .mockImplementation(async ({ cursor, limit }) => page(stream.slice(Number(cursor ?? 0), Number(cursor ?? 0) + limit!), { nextCursor: String(limit) }))
    const { result } = await renderFeed('following')
    act(() => result.current.setHeld(new Map([[stream[32].id, true]])))
    await probeFeed()
    await act(() => result.current.showNewItems())
    stream[32] = { ...stream[32], update: { ...stream[32].update, reactions: { like: [viewer.id] } } } as PulseItem
    await probeFeed()
    if (result.current.newItemsCount) await act(() => result.current.showNewItems())
    await act(() => result.current.loadMore())
    expect(result.current.items[32]).toEqual(stream[32])
    expect(result.current.items).toEqual(stream.slice(0, 100))
    expect(fetch.mock.calls.map(([query]) => query.limit)).toEqual([30, 30, 100, 100])
  })

  it('finishes loading when a probe beats a view switch', async () => {
    const stream = updates(120), initial = pendingPage()
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(stream.slice(60, 90)))
      .mockReturnValueOnce(initial.promise).mockResolvedValueOnce(page(stream.slice(0, 30), { nextCursor: '30' }))
      .mockResolvedValueOnce(page(stream.slice(0, 100)))
    const { result, rerender } = await renderFeed('popular')
    rerender('all')
    await waitFor(() => expect(result.current.loading).toBe(true))
    await probeFeed()
    await act(() => result.current.showNewItems())
    await initial.finish(page(stream.slice(30, 60)))
    expect(result.current.loading).toBe(false)
    expect(result.current.items).toEqual(stream.slice(0, 100))
  })

  it('shows rank 100 alongside a held reply after 99 arrivals', async () => {
    const stream = updates(140)
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(stream.slice(99, 129), { nextCursor: 'old' }))
      .mockImplementation(async ({ cursor, limit }) => page(stream.slice(Number(cursor ?? 0), Number(cursor ?? 0) + limit!), { nextCursor: String(Number(cursor ?? 0) + limit!) }))
    const { result } = await renderFeed('all')
    act(() => result.current.setHeld(new Map([[stream[100].id, true]])))
    await probeFeed()
    await act(() => result.current.showNewItems())
    for (let i = 0; i < 3 && result.current.hasMore; i++) await act(() => result.current.loadMore())
    expect(result.current.items).toEqual(stream.slice(0, 101))
    const reacted = { ...stream[100].update, reactions: { like: [viewer.id] } }
    act(() => result.current.patchUpdate(stream[100].id, reacted))
    expect(result.current.items[100].update).toEqual(reacted)
    act(() => result.current.setHeld(new Map()))
    expect(result.current.items).toEqual(stream.slice(0, 100))
    expect(result.current.hasMore).toBe(false)
  })

  it('resumes For me after both larger pages only find newer posts', async () => {
    const stream = updates(110)
    const fetch = vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(stream.slice(60, 90), { nextCursor: 'old' }))
      .mockImplementation(async ({ limit }) => page(stream.slice(0, limit), { nextCursor: String(limit) }))
    const { result } = await renderFeed('following')
    await act(() => result.current.loadMore())
    expect(result.current.items).toEqual(stream.slice(60, 90))
    expect(result.current.newItemsCount).toBe(60)
    expect(result.current.hasMore).toBe(false)
    await act(() => result.current.showNewItems())
    expect(result.current.items).toEqual(stream.slice(0, 90))
    expect(result.current.hasMore).toBe(true)
    await act(() => result.current.loadMore())
    expect(fetch.mock.calls.map(([query]) => query.limit)).toEqual([30, 60, 90, 100])
    expect(result.current.items).toEqual(stream.slice(0, 100))
  })

  it('keeps a deletion from a newer probe when the older ranked page finishes', async () => {
    const stream = updates(61), more = pendingPage()
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(stream.slice(1, 31), { nextCursor: 'old' }))
      .mockReturnValueOnce(more.promise)
      .mockResolvedValueOnce(page([stream[0], ...stream.slice(2, 31)], { nextCursor: 'new' }))
    const { result } = await renderFeed('following')
    act(() => { void result.current.loadMore() })
    await probeFeed()
    expect(result.current.items).toEqual(stream.slice(2, 31))
    await more.finish(page(stream.slice(1)))
    expect(result.current.items).toEqual(stream.slice(2))
    expect(result.current.newItemsCount).toBe(1)
    await act(() => result.current.showNewItems())
    expect(result.current.items).toEqual([stream[0], ...stream.slice(2)])
  })

  it('continues an exhausted full page when older posts join For me', async () => {
    const stream = updates(42)
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(stream.slice(0, 30)))
      .mockResolvedValueOnce(page(stream.slice(0, 30), { nextCursor: '30' })).mockResolvedValueOnce(page(stream))
    const { result } = await renderFeed('following')
    expect(result.current.hasMore).toBe(false)
    await probeFeed('flow:pulse-subscriptions-changed')
    expect(result.current.hasMore).toBe(true)
    await act(() => result.current.loadMore())
    expect(result.current.items).toEqual(stream)
  })

  it('reaches older updates after following a project from a short complete list', async () => {
    const stream = updates(42), shown = [stream[5], stream[10]]
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(shown))
      .mockImplementation(async ({ cursor, limit }) => {
        const start = Number(cursor ?? 0), end = start + limit!
        return page(stream.slice(start, end), { nextCursor: end < stream.length ? String(end) : undefined })
      })
    const { result } = await renderFeed('following')
    expect(result.current.hasMore).toBe(false)
    await probeFeed('flow:pulse-subscriptions-changed')
    await act(() => result.current.showNewItems())
    for (let i = 0; i < 3 && result.current.hasMore; i++) await act(() => result.current.loadMore())
    expect(result.current.items).toEqual(stream)
  })

  it('keeps an update that arrives while the next page loads', async () => {
    const stream = updates(101), more = pendingPage()
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(stream.slice(1, 31), { nextCursor: '30' }))
      .mockReturnValueOnce(more.promise)
      .mockResolvedValueOnce(page(stream.slice(0, 30), { nextCursor: '30' }))
    const { result } = await renderFeed('following')
    act(() => { void result.current.loadMore() })
    await probeFeed()
    expect(result.current.newItemsCount).toBe(1)
    await more.finish(page(stream.slice(1, 61), { nextCursor: '60' }))
    expect(result.current.items).toEqual(stream.slice(1, 61))
    expect(result.current.newItemsCount).toBe(1)
    await act(() => result.current.showNewItems())
    expect(result.current.items).toEqual(stream.slice(0, 61))
  })

  it('leaves a card with only an open thread behind when the view changes', async () => {
    const stream = updates(2)
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page([stream[0]])).mockResolvedValueOnce(page([stream[1]]))
    const { rerender, handlers } = renderPage()
    const card = (await screen.findByText('Body of 1')).closest<HTMLElement>('[data-pulse-item]')!
    fireEvent.click(within(card).getByRole('button', { name: 'Leave a comment' }))
    await within(card).findByRole('textbox')
    rerender(<TooltipProvider><I18nProvider><PulsePage {...handlers} data={data()} view="popular"/></I18nProvider></TooltipProvider>)
    await screen.findByText('Body of 2')
    expect(screen.queryByText('Body of 1')).not.toBeInTheDocument()
  })

  it('keeps the same draft editor outside the refreshed range while a new view loads', async () => {
    const stream = updates(101), next = pendingPage()
    const fetch = vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page([stream[100]]))
      .mockResolvedValueOnce(page(stream.slice(0, 30), { nextCursor: '30' }))
      .mockResolvedValueOnce(page(stream.slice(0, 100), { nextCursor: '100' })).mockReturnValueOnce(next.promise)
    const { rerender, handlers } = renderPage()
    const card = (await screen.findByText('Body of 101')).closest<HTMLElement>('[data-pulse-item]')!
    fireEvent.click(within(card).getByRole('button', { name: 'Leave a comment' }))
    const box = await within(card).findByRole('textbox') as HTMLElement & { editor: import('@tiptap/core').Editor }
    act(() => { box.editor.commands.insertContent('Unsent across views') })
    await probeFeed()
    await act(async () => { fireEvent.click(screen.getByText('New updates available')) })
    expect(box).toBeInTheDocument()
    rerender(<TooltipProvider><I18nProvider><PulsePage {...handlers} data={data()} view="popular"/></I18nProvider></TooltipProvider>)
    await waitFor(() => expect(fetch).toHaveBeenCalledTimes(4))
    expect(box).toBeInTheDocument()
    await next.finish(page([stream[100]]))
    expect(within(card).getByRole('textbox')).toBe(box)
    expect(box).toBeInTheDocument()
    expect(box).toHaveTextContent('Unsent across views')
  })

  it('keeps a held reply shared by two views through a full refresh', async () => {
    const stream = updates(140)
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(stream.slice(100, 130), { nextCursor: 'old' }))
      .mockResolvedValueOnce(page(stream.slice(100, 130), { nextCursor: 'old' }))
      .mockImplementation(async ({ limit }) => page(stream.slice(0, limit), { nextCursor: 'more' }))
    const { result, rerender } = await renderFeed('following')
    act(() => result.current.setHeld(new Map([[stream[105].id, true]])))
    rerender('all')
    await waitFor(() => expect(fetchPulseFeed).toHaveBeenCalledTimes(2))
    await waitFor(() => expect(result.current.loading).toBe(false))
    await probeFeed()
    await act(() => result.current.showNewItems())
    expect(result.current.items).toEqual([...stream.slice(0, 100), stream[105]])
  })

  it('keeps the button after failure and ignores a second press during retry', async () => {
    const stream = updates(105), retry = pendingPage()
    const fetch = vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(stream.slice(40, 70)))
      .mockResolvedValueOnce(page(stream.slice(0, 30), { nextCursor: '30' }))
      .mockRejectedValueOnce(new Error('busy')).mockReturnValueOnce(retry.promise)
    const { result } = await renderFeed('all')
    await probeFeed()
    await act(() => result.current.showNewItems())
    expect(result.current).toMatchObject({ loading: false, newItemsCount: 30, items: stream.slice(40, 70) })
    act(() => { void result.current.showNewItems(); void result.current.showNewItems() })
    expect(result.current.loading).toBe(true)
    expect(result.current.items).toEqual(stream.slice(40, 70))
    expect(fetch).toHaveBeenCalledTimes(4)
    const before = Date.now()
    await retry.finish(page(stream.slice(0, 100)))
    expect(result.current).toMatchObject({ loading: false, newItemsCount: 0, items: stream.slice(0, 100) })
    expect(result.current.lastSeen).toBeGreaterThanOrEqual(before)
  })

  it('keeps a thread opened during the full refresh until it closes', async () => {
    const stream = updates(140), refresh = pendingPage()
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(stream.slice(100, 130)))
      .mockResolvedValueOnce(page(stream.slice(0, 30), { nextCursor: '30' })).mockReturnValueOnce(refresh.promise)
    const send = vi.fn().mockResolvedValue(stream[100].update)
    renderPage({ view: 'all', onCommentProject: send })
    const card = (await screen.findByText('Body of 101')).closest<HTMLElement>('[data-pulse-item]')!
    await probeFeed()
    fireEvent.click(screen.getByText('New updates available'))
    fireEvent.click(within(card).getByRole('button', { name: 'Leave a comment' }))
    const box = await within(card).findByRole('textbox') as HTMLElement & { editor: import('@tiptap/core').Editor }
    act(() => { box.editor.commands.insertContent('Writing during refresh') })
    await refresh.finish(page(stream.slice(0, 100), { nextCursor: '100' }))
    expect(box).toBeInTheDocument()
    expect(box).toHaveTextContent('Writing during refresh')
    expect(screen.getByText('Body of 100')).toBeInTheDocument()
    expect(document.querySelectorAll('[data-pulse-item]')).toHaveLength(101)
    fireEvent.click(within(card).getByRole('button', { name: 'Close comments' }))
    expect(card).toBeInTheDocument()
    fireEvent.click(within(card).getByRole('button', { name: 'Leave a comment' }))
    expect(await within(card).findByRole('textbox')).toHaveTextContent('Writing during refresh')
    await act(async () => { fireEvent.click(within(card).getByRole('button', { name: 'Comment' })) })
    expect(send).toHaveBeenCalledTimes(1)
    fireEvent.click(within(card).getByRole('button', { name: 'Close comments' }))
    expect(card).not.toBeInTheDocument()
    expect(document.querySelectorAll('[data-pulse-item]')).toHaveLength(100)
    expect(screen.getByText('Body of 100')).toBeInTheDocument()
  })

  it('discards a full refresh when switching views', async () => {
    const stream = updates(105), refresh = pendingPage()
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(stream.slice(40, 70)))
      .mockResolvedValueOnce(page(stream.slice(0, 30), { nextCursor: '30' }))
      .mockReturnValueOnce(refresh.promise).mockResolvedValueOnce(page([stream[104]]))
    const { result, rerender } = await renderFeed('all')
    await probeFeed()
    act(() => { void result.current.showNewItems() })
    expect(result.current.loading).toBe(true)
    rerender('popular')
    await waitFor(() => expect(result.current.loading).toBe(false))
    await refresh.finish(page(stream.slice(0, 100)))
    expect(result.current.items).toEqual([stream[104]])
  })

  it.each(['all', 'following'] as const)('orders %s boundaries by nanoseconds then ID', async view => {
    const at = '2026-12-01T12:00:00.1234Z'
    const first = [pulseItem('a', '2026-12-01T12:00:00.123400001Z'), pulseItem('d', at),
      pulseItem('b', at), pulseItem('z', '2026-12-01T12:00:00.123399999Z')]
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(first, { nextCursor: 'old' }))
      .mockResolvedValueOnce(page([pulseItem('c', '2026-12-01T07:00:00.123400000-05:00')], { nextCursor: 'next' }))
      .mockResolvedValueOnce(page([pulseItem('c', at), ...first.slice(2)]))
    const { result } = await renderFeed(view)
    await probeFeed()
    expect(result.current.items.map(item => item.id)).toEqual(['b', 'z'])
    expect(result.current.newItemsCount).toBe(1)
    await act(() => result.current.showNewItems())
    expect(result.current.items.map(item => item.id)).toEqual(['c', 'b', 'z'])
  })

  it('keeps only local unsubscribe notes when mentions disappear', async () => {
    const [local, mention] = updates(2)
    mention.subscribed = false
    mention.source = { ...mention.source, id: 'other' }
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page([local, mention])).mockResolvedValue(page([]))
    const { result } = await renderFeed('following')
    act(() => result.current.setSubscribed(local.source.id, false))
    await probeFeed()
    expect(result.current.items.map(item => item.id)).toEqual([local.id])
    const later = pulseItem('later', new Date().toISOString(), { subscribed: false })
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page([later]))
    await probeFeed()
    await act(() => result.current.showNewItems())
    expect(result.current.items).toContainEqual(later)
    await probeFeed()
    expect(result.current.items.map(item => item.id)).toEqual([local.id])
    act(() => result.current.setSubscribed(local.source.id, true))
    await probeFeed()
    expect(result.current.items).toEqual([])
  })

  it('holds late For me arrivals above yesterday behind the button', async () => {
    const at = (day: number, hour: number) => new Date(2026, 10, day, hour).toISOString()
    const today = pulseItem('today', at(5, 12)), yesterday = pulseItem('yesterday', at(4, 12))
    const late = pulseItem('late', at(5, 11)), older = pulseItem('older', at(4, 10))
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page([today, yesterday], { nextCursor: 'next', lastSeenAt: at(4, 16) }))
      .mockResolvedValue(page([today, late, yesterday, older]))
    const { result } = await renderFeed('following')
    await act(() => result.current.loadMore())
    expect(result.current.lastSeenFeedItemId).toBe(yesterday.id)
    expect(result.current.items).toEqual([today, yesterday, older])
    expect(result.current.newItemsCount).toBe(1)
    await act(() => result.current.showNewItems())
    expect(result.current.items).toEqual([today, late, yesterday, older])
  })

  it.each([400, 403, 404, 503])('pauses paging on %i until Retry', async status => {
    const scroll = observePaging()
    const items = updates(2)
    const fetch = vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page([items[0]], { nextCursor: 'next' }))
      .mockRejectedValueOnce(new ApiError('Unavailable', status)).mockResolvedValue(page([items[1]]))
    renderPage({ view: 'popular' })
    await screen.findByText('Body of 1')
    vi.useFakeTimers()
    await scroll()
    await act(async () => { await vi.advanceTimersByTimeAsync(61000) })
    expect(document.querySelector('.pulse-feed-sentinel')).toBeNull()
    expect(fetch).toHaveBeenCalledTimes(2)
    await act(async () => { fireEvent.click(screen.getByText('Retry')) })
    if (status === 503) expect(fetch.mock.calls.at(-1)?.[0]).toMatchObject({ limit: 30, cursor: 'next' })
    expect(screen.getByText('Body of 1')).toBeInTheDocument()
    expect(screen.getByText('Body of 2')).toBeInTheDocument()
    expect(screen.queryByText('Retry')).not.toBeInTheDocument()
  })

  it('keeps For me notes and offers newly followed updates after a deletion', async () => {
    const items = updates(59)
    const older = pulseItem('followed', items[10].update.createdAt)
    const fetch = vi.mocked(fetchPulseFeed)
      .mockResolvedValueOnce(page(items.slice(0, 30), { nextCursor: 'old' }))
      .mockResolvedValueOnce(page([...items.slice(0, 10), older, ...items.slice(10, 29)], { nextCursor: 'more' }))
      .mockResolvedValueOnce(page([...items.slice(0, 10), older, ...items.slice(10, 31), ...items.slice(32)]))
    const { result } = await renderFeed('following')
    await probeFeed('flow:pulse-subscriptions-changed')
    expect(result.current.newItemsCount).toBe(1)
    act(() => result.current.setSubscribed(project.id, false))
    await act(() => result.current.loadMore())
    expect(fetch.mock.calls.at(-1)?.[0]).toMatchObject({ limit: 60, cursor: undefined })
    expect(result.current.items.map(item => item.id)).toEqual([...items.slice(0, 31), ...items.slice(32)].map(item => item.id))
    expect(result.current.newItemsCount).toBe(1)
    await act(() => result.current.showNewItems())
    expect(result.current.items.map(item => item.id)).toEqual([...items.slice(0, 10), older, ...items.slice(10, 31), ...items.slice(32)].map(item => item.id))
    expect(result.current.items[0].subscribed).toBe(false)
    expect(result.current.newItemsCount).toBe(0)
    expect(result.current.hasMore).toBe(false)
  })

  it('grows ranked windows through 100 and probes the loaded range', async () => {
    const items = updates(101)
    const fetch = vi.mocked(fetchPulseFeed).mockImplementation(async ({ limit }) => page(items.slice(0, limit), { nextCursor: 'more' }))
    const { result } = await renderFeed('following')
    for (let i = 0; i < 3; i++) await act(() => result.current.loadMore())
    expect(result.current.items).toHaveLength(100)
    expect(result.current.hasMore).toBe(false)
    items.splice(72, 1, pulseItem('followed', items[72].update.createdAt))
    await probeFeed('flow:pulse-subscriptions-changed')
    expect(fetch.mock.calls.map(([query]) => query.limit)).toEqual([30, 60, 90, 100, 100])
    expect(result.current.newItemsCount).toBe(1)
  })

  it('counts new arrivals beyond the remaining room at the 100 card cap', async () => {
    const items = updates(90)
    const arrivals = updates(20).map(item => ({ ...item, id: 'new-' + item.id }))
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(items.slice(0, 30), { nextCursor: 'more' }))
      .mockResolvedValueOnce(page(items.slice(0, 60), { nextCursor: 'more' }))
      .mockResolvedValueOnce(page(items, { nextCursor: 'more' }))
      .mockResolvedValueOnce(page([...arrivals, ...items.slice(0, 80)], { nextCursor: 'more' }))
    const { result } = await renderFeed('popular')
    for (let i = 0; i < 3; i++) await act(() => result.current.loadMore())
    expect(result.current.items).toEqual([...items, ...arrivals.slice(0, 10)])
    expect(result.current.newItemsCount).toBe(10)
    expect(result.current.hasMore).toBe(false)
    act(() => result.current.setHeld(new Map([[items[89].id, true]])))
    await act(() => result.current.showNewItems())
    expect(result.current.items).toEqual([...arrivals, ...items.slice(0, 80), items[89]])
    expect(result.current.newItemsCount).toBe(0)
  })

  it('appends unseen entries from the second attempt without repeating the first page', async () => {
    const items = updates(32)
    const first = page(items.slice(0, 30), { nextCursor: 'more' })
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(first).mockResolvedValueOnce(first).mockResolvedValueOnce(page([items[30], ...items]))
    const { result } = await renderFeed('following')
    await act(() => result.current.loadMore())
    expect(result.current.items).toEqual(items)
    expect(result.current.hasMore).toBe(false)
  })

  it('asks again some seconds after a failed continuation', async () => {
    const items = updates(40)
    const { result } = await (vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(items.slice(0, 30), { nextCursor: 'more' })), renderFeed('following'))
    vi.useFakeTimers()
    vi.mocked(fetchPulseFeed).mockRejectedValueOnce(new Error('busy')).mockResolvedValue(page(items))
    let failed!: Promise<void>
    act(() => { failed = result.current.loadMore() })
    await act(async () => { await vi.advanceTimersByTimeAsync(1000) })
    expect(result.current.loadingMore).toBe(true)
    await act(async () => { await vi.advanceTimersByTimeAsync(5000); await failed })
    expect(result.current).toMatchObject({ loadingMore: false, hasMore: true })
    await act(() => result.current.loadMore())
    expect(result.current.items).toEqual(items)
  })

  it('shows the error instead of the previous tab when a tab cannot load', async () => {
    const items = updates(30)
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(items, { nextCursor: 'recent' })).mockRejectedValueOnce(new Error('busy'))
    const { result, rerender } = await renderFeed('all')
    rerender('popular')
    await waitFor(() => expect(result.current.error).toBe('busy'))
    expect(result.current).toMatchObject({ items: [], hasMore: false })
  })

  it('leaves arrivals above the head of For me behind the pill while scrolling', async () => {
    const items = updates(40)
    const arrivals = Array.from({ length: 5 }, (_, i) => pulseItem(`new-${i}`, new Date(Date.now() + 60_000 - i * 1000).toISOString()))
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(items.slice(0, 30), { nextCursor: 'more' }))
      .mockResolvedValue(page([...arrivals, ...items]))
    const { result } = await renderFeed('following')
    await act(() => result.current.loadMore())
    expect(result.current.items).toEqual(items)
    expect(result.current.newItemsCount).toBe(5)
  })

  it('removes an update deleted by someone else from For me while more pages exist', async () => {
    const items = updates(31)
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(items.slice(0, 30), { nextCursor: 'more' }))
      .mockResolvedValue(page(items.filter((_, index) => index !== 3), { nextCursor: 'more' }))
    const { result } = await renderFeed('following')
    await probeFeed()
    expect(result.current.items.map(item => item.id)).not.toContain(items[3].id)
    expect(result.current.items).toHaveLength(29)
  })

  it.each(['all', 'following'] as const)('counts a realtime arrival while %s loads its next page', async view => {
    const items = updates(40)
    const arrival = pulseItem('new', new Date(Date.now() + 1000).toISOString())
    const probe = pendingPage()
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(items.slice(0, 30), { nextCursor: 'more' }))
      .mockReturnValueOnce(probe.promise).mockResolvedValueOnce(page(view === 'all' ? items.slice(30) : items))
    const { result } = await renderFeed(view)
    await probeFeed()
    await act(() => result.current.loadMore())
    await probe.finish(page([arrival, ...items.slice(0, 29)], { nextCursor: 'more' }))
    expect(result.current.items).toHaveLength(40)
    expect(result.current.newItemsCount).toBe(1)
  })

  it('tries one larger ranked window then stops when nothing is new', async () => {
    const items = updates(30)
    const fetch = vi.mocked(fetchPulseFeed).mockResolvedValue(page(items, { nextCursor: 'more' }))
    const { result } = await renderFeed('popular')
    await act(() => result.current.loadMore())
    await act(() => result.current.loadMore())
    expect(fetch.mock.calls.map(([query]) => query.limit)).toEqual([30, 60, 90])
    expect(result.current.items).toHaveLength(30)
    expect(result.current.hasMore).toBe(false)
  })

  it('keeps Recent on its cursor and ignores a pending continuation after a tab switch', async () => {
    const items = updates(31)
    const pending = pendingPage()
    const fetch = vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(items.slice(0, 30), { nextCursor: 'old' }))
      .mockReturnValueOnce(pending.promise).mockResolvedValueOnce(page([items[30]], { nextCursor: 'recent' })).mockResolvedValueOnce(page([items[0]]))
    const { result, rerender } = await renderFeed('popular')
    act(() => { void result.current.loadMore() })
    rerender('all')
    await waitFor(() => expect(result.current.items).toEqual([items[30]]))
    await pending.finish(page(items))
    expect(result.current.loadingMore).toBe(false)
    await act(() => result.current.loadMore())
    expect(fetch.mock.calls.at(-1)?.[0]).toMatchObject({ view: 'all', cursor: 'recent', limit: 30 })
    expect(result.current.items).toEqual([items[30], items[0]])
  })

  it.each(['following', 'popular'] as const)('keeps cards %s added while an older realtime read was running', async view => {
    const items = updates(31)
    const pending = pendingPage()
    const promoted = pulseItem('promoted', new Date(Date.parse(items[0].update.createdAt) - 1500).toISOString())
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page(items.slice(0, 30), { nextCursor: 'old' }))
      .mockReturnValueOnce(pending.promise).mockResolvedValueOnce(page([promoted, ...items]))
    const { result } = await renderFeed(view)
    await probeFeed()
    await act(() => result.current.loadMore())
    await pending.finish(page(items.slice(0, 30), { nextCursor: 'old' }))
    if (view === 'following') {
      expect(result.current.items).toEqual(items)
      expect(result.current.newItemsCount).toBe(1)
      await act(() => result.current.showNewItems())
      expect(result.current.items).toEqual([...items.slice(0, 2), promoted, ...items.slice(2)])
    } else {
      expect(result.current.items).toEqual([...items.slice(0, 30), promoted, items[30]])
    }
    expect(result.current.newItemsCount).toBe(0)
  })

  it('keeps later For me cards tied at the realtime page boundary', async () => {
    const timestamp = new Date().toISOString()
    const first = page([pulseItem('b', timestamp)], { nextCursor: 'next' })
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(first)
      .mockResolvedValueOnce(page([pulseItem('a', timestamp)])).mockResolvedValue(first)
    const scroll = observePaging()
    renderPage()
    await screen.findByText('Body of b')
    await scroll()
    expect(screen.getByText('Body of a')).toBeInTheDocument()
    await probeFeed()
    expect(screen.getByText('Body of a')).toBeInTheDocument()
  })

  it('offers older updates from a newly followed project', async () => {
    const first = pulseItem('a', new Date().toISOString())
    const older = pulseItem('b', new Date(Date.now() - 60_000).toISOString())
    vi.mocked(fetchPulseFeed).mockResolvedValueOnce(page([first])).mockResolvedValue(page([first, older]))
    renderPage()
    await screen.findByText('Body of a')
    await probeFeed('flow:pulse-subscriptions-changed')
    fireEvent.click(screen.getByRole('button', { name: /New update available/ }))
    expect(await screen.findByText('Body of b')).toBeInTheDocument()
  })

  it('counts realtime arrivals in a "New update available" pill instead of inserting them', async () => {
    const first = pulseItem('a', new Date(Date.now() - 60_000).toISOString())
    vi.mocked(fetchPulseFeed).mockResolvedValue(page([first]))
    renderPage({ view: 'all' })
    await screen.findByText('Body of a')
    vi.mocked(fetchPulseFeed).mockResolvedValue(page([pulseItem('b', new Date().toISOString()), first]))
    vi.useFakeTimers({ shouldAdvanceTime: true })
    act(() => { window.dispatchEvent(new CustomEvent('flow:pulse-activity')) })
    await act(async () => { await vi.advanceTimersByTimeAsync(600) })
    vi.useRealTimers()
    const pill = await screen.findByRole('button', { name: /New update available/ })
    expect(pill).toHaveTextContent('1')
    expect(screen.queryByText('Body of b')).not.toBeInTheDocument()
    fireEvent.click(pill)
    expect(await screen.findByText('Body of b')).toBeInTheDocument()
  })

  it('R replies to the card under a resting cursor, then the focused card, never blindly the first', async () => {
    const now = Date.now()
    vi.mocked(fetchPulseFeed).mockResolvedValue(page([pulseItem('a', new Date(now).toISOString()), pulseItem('b', new Date(now - 60_000).toISOString()), pulseItem('c', new Date(now - 120_000).toISOString())]))
    renderPage()
    await screen.findByText('Body of c')
    const cards = document.querySelectorAll<HTMLElement>('[data-pulse-item]')
    // The card rendered under the pointer: no mouseenter, only a move.
    fireEvent.pointerMove(cards[1])
    fireEvent.keyDown(window, { key: 'r' })
    await waitFor(() => expect(within(cards[1]).getByRole('button', { name: 'Close comments' })).toBeInTheDocument())
    expect(within(cards[0]).getByRole('button', { name: 'Leave a comment' })).toBeInTheDocument()
    // Pointer leaves; keyboard focus sits in the third card.
    fireEvent.mouseLeave(cards[1])
    act(() => within(cards[2]).getByRole('button', { name: 'Post actions' }).focus())
    fireEvent.keyDown(window, { key: 'r' })
    await waitFor(() => expect(within(cards[2]).getByRole('button', { name: 'Close comments' })).toBeInTheDocument())
    expect(within(cards[0]).getByRole('button', { name: 'Leave a comment' })).toBeInTheDocument()
  })

  it('marks seen at the newest loaded For me update (not now), and only on the unfiltered For me tab', async () => {
    const newest = '2026-10-04T08:00:00.000Z'
    vi.mocked(fetchPulseFeed).mockResolvedValue(page([pulseItem('a', newest), pulseItem('b', '2026-10-03T08:00:00.000Z')]))
    const view = renderPage()
    await screen.findByText('Body of b')
    await waitFor(() => expect(markPulseSeen).toHaveBeenCalledWith(newest, { keepalive: undefined }))
    view.unmount()
    // Leaving never writes wall-clock now — at most the newest update the reader reached.
    expect(vi.mocked(markPulseSeen).mock.calls.every(([at]) => at === newest)).toBe(true)

    for (const tab of ['popular', 'all'] as const) {
      vi.mocked(markPulseSeen).mockClear()
      resetPulseSeenForTests()
      FeedStableLastSeen.clear()
      const other = renderPage({ view: tab })
      await screen.findByText('Body of b')
      other.unmount()
      expect(markPulseSeen).not.toHaveBeenCalled()
    }
  })

  it('StrictMode mount/unmount before the feed loads records nothing', async () => {
    vi.mocked(fetchPulseFeed).mockImplementation(() => new Promise(() => undefined))
    const handlers = { onNavigateView: vi.fn(), onNavigateSavedView: vi.fn(), onCreateSavedView: vi.fn(), onUpdateSavedView: vi.fn(), onDeleteSavedView: vi.fn(), onCreateProject: vi.fn(), onCommentProject: vi.fn(), onReactProject: vi.fn(), onUploadProjectAttachment: vi.fn(), onCreateInitiative: vi.fn(), onCommentInitiative: vi.fn(), onReactInitiative: vi.fn(), onUploadInitiativeAttachment: vi.fn(), onDeleteInitiativeAttachment: vi.fn() }
    const view = render(<StrictMode><TooltipProvider><I18nProvider><PulsePage data={data()} view="following" {...handlers}/></I18nProvider></TooltipProvider></StrictMode>)
    await act(async () => { await Promise.resolve() })
    view.unmount()
    expect(markPulseSeen).not.toHaveBeenCalled()
  })

  it('initiative cards offer "Subscribe to initiative\'s project updates" wired to the Pulse API', async () => {
    subscriptions.resetInitiativeProjectUpdatesChoices()
    const initiativeItem = pulseItem('i', new Date().toISOString(), {
      kind: 'initiative',
      source: { id: 'initiative-1', name: 'Growth', url: '/workspace/initiative/growth/updates', icon: 'Initiative', color: '#5e6ad2' },
      update: { id: 'update-i', initiativeId: 'initiative-1', body: 'Body of i', health: 'onTrack', createdAt: new Date().toISOString(), user: teammate, comments: [], reactions: {}, attachments: [] },
    } as Partial<PulseItem>)
    vi.mocked(fetchPulseFeed).mockResolvedValue(page([initiativeItem, pulseItem('p', new Date(Date.now() - 60_000).toISOString())]))
    renderPage()
    await screen.findByText('Body of i')
    const user = userEvent.setup()
    const [initiativeCard, projectCard] = document.querySelectorAll<HTMLElement>('[data-pulse-item]')
    await user.click(within(initiativeCard).getByRole('button', { name: 'Post actions' }))
    const subscribe = await screen.findByRole('menuitem', { name: "Subscribe to initiative's project updates" })
    expect(fetchInitiativeProjectUpdatesSubscription).toHaveBeenCalledWith('initiative-1', expect.any(AbortSignal))
    await user.click(subscribe)
    await waitFor(() => expect(setInitiativeProjectUpdatesSubscription).toHaveBeenCalledWith('initiative-1', true))
    await user.click(within(initiativeCard).getByRole('button', { name: 'Post actions' }))
    expect(await screen.findByRole('menuitem', { name: "Unsubscribe from initiative's project updates" })).toBeInTheDocument()
    await user.keyboard('{Escape}')
    // Project cards do not have it.
    await user.click(within(projectCard).getByRole('button', { name: 'Post actions' }))
    await screen.findByRole('menuitem', { name: 'Unsubscribe from this project' })
    expect(screen.queryByRole('menuitem', { name: /project updates/ })).not.toBeInTheDocument()
  })

  it('records last seen monotonically: never backwards, throttled while reading, forced on leave', () => {
    const base = Date.parse('2026-10-01T10:00:00Z')
    expect(recordPulseSeen(base)).toBe(true)
    expect(markPulseSeen).toHaveBeenLastCalledWith('2026-10-01T10:00:00.000Z', { keepalive: undefined })
    expect(recordPulseSeen(base - 60_000)).toBe(false)
    expect(recordPulseSeen(base + 5_000)).toBe(false)
    expect(recordPulseSeen(base + 5_000, { force: true, keepalive: true })).toBe(true)
    expect(markPulseSeen).toHaveBeenLastCalledWith('2026-10-01T10:00:05.000Z', { keepalive: true })
    expect(recordPulseSeen(base + 5_000, { force: true })).toBe(false)
    expect(markPulseSeen).toHaveBeenCalledTimes(2)
  })
})

it.each(['project', 'initiative'] as const)('opens the copied %s update on its activity tab', kind => {
  const item = pulseItem('older', '2026-01-01', { kind })
  item.update.id = kind + '_update_1798400000000000000_0123456789'
  item.source.url = kind === 'project' ? '/workspace/project/plan/overview' : '/workspace/initiative/plan'
  const url = new URL(cardModel.pulseUpdateLink(item))
  const route = parseAppRoute(url.pathname, url.search, url.hash)
  expect(route).toMatchObject({ kind, tab: 'activity', [kind + 'SlugId']: 'plan', updateId: item.update.id })
})
