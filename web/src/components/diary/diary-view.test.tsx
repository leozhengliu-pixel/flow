import { act, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mentionFixture, mentionUrls, searchMentionFixtureDocuments } from '@/components/editor/mentions/mention-fixtures'
import { MentionShell, pasteText, stubEditorEnvironment } from '@/test/mention-host-harness'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { DiaryView } from './diary-view'
import type { BootstrapData, FlowDocument } from '@/types/flow'

vi.mock('@/lib/api', () => ({
  searchDocuments: vi.fn(options => searchMentionFixtureDocuments(options)),
  getDocument: vi.fn(async () => ({ ...entry('Remote'), version: 5 })),
  fetchIssueRecord: vi.fn(),
  listProjectRecords: vi.fn(),
  listIssueRecords: vi.fn(async () => ({ items: [], hasMore: false, total: 0 })),
  realtimeClientId: () => 'diary-test',
  listDocuments: vi.fn(async () => []),
  createDocument: vi.fn(async () => ({
    id: 'diary-1',
    slugId: 'diary-1',
    title: 'Tuesday, September 22',
    icon: 'Diary',
    content: '',
    contentData: { diaryDate: '2026-09-22', kind: 'diary' },
    creator: { id: 'u1', name: 'ada', displayName: 'Ada', email: 'a@x', active: true, emailVerified: true },
    projectIds: [],
    teamIds: [],
    subscriberIds: [],
    favorite: false,
    createdAt: '2026-09-22T10:00:00.000Z',
    updatedAt: '2026-09-22T10:00:00.000Z',
    revisions: [],
  } satisfies FlowDocument)),
  updateDocument: vi.fn(),
  deleteDocument: vi.fn(),
}))

import { createDocument, deleteDocument, listDocuments, updateDocument } from '@/lib/api'
import { resetAgentRecordCache } from '@/components/agent/agent-entity-fetch'

function bootstrap(): BootstrapData {
  return {
    workspace: { id: 'ws-a', urlKey: 'alpha' },
    viewer: { id: 'u1', name: 'ada', displayName: 'Ada', email: 'a@x', active: true, emailVerified: true },
    documents: [],
  } as unknown as BootstrapData
}

const entry = (content: string): FlowDocument => ({
  id: 'diary-1',
  slugId: 'diary-1',
  title: 'Tuesday, September 22',
  icon: 'Diary',
  content,
  contentData: { diaryDate: '2026-09-22', kind: 'diary' },
  creator: { id: 'u1', name: 'ada', displayName: 'Ada', email: 'a@x', active: true, emailVerified: true },
  projectIds: [],
  teamIds: [],
  subscriberIds: [],
  favorite: false,
  createdAt: '2026-09-22T10:00:00.000Z',
  updatedAt: '2026-09-22T10:00:00.000Z',
  revisions: [],
}) as unknown as FlowDocument

const view = (...documents: FlowDocument[]) => <MentionShell data={mentionFixture()}><DiaryView data={{ ...bootstrap(), documents }} /></MentionShell>

describe('DiaryView', () => {
  beforeEach(() => {
    vi.mocked(listDocuments).mockReset().mockResolvedValue([])
    vi.mocked(updateDocument).mockReset()
    resetAgentRecordCache()
    stubEditorEnvironment()
  })
  afterEach(() => { vi.unstubAllGlobals() })

  it('requests active entries for this viewer, including documents without a creator', async () => {
    vi.mocked(listDocuments).mockResolvedValue([{ ...entry('Legacy entry'), creator: { ...bootstrap().viewer, id: '' } }])
    render(view())
    expect(await screen.findByRole('textbox', { name: 'Diary entry' })).toHaveTextContent('Legacy entry')
    expect(listDocuments).toHaveBeenCalledWith({
      archived: 'false', creatorId: 'u1', icon: 'Diary', includeMissingCreator: true,
    })
  })

  it('waits for a successful read before showing an empty diary and retries on reconnect and focus', async () => {
    vi.mocked(listDocuments).mockRejectedValueOnce(new Error('Offline')).mockRejectedValueOnce(new Error('503'))
    render(view())
    expect(screen.queryByText('No entries yet')).toBeNull()
    expect(await screen.findByText('Could not load documents')).toBeInTheDocument()
    await act(async () => { window.dispatchEvent(new Event('online')) })
    expect(listDocuments).toHaveBeenCalledTimes(2)
    expect(screen.queryByText('No entries yet')).toBeNull()
    await act(async () => { window.dispatchEvent(new Event('focus')) })
    expect(await screen.findByText('No entries yet')).toBeInTheDocument()
  })

  it('keeps the open editor on failure and retries on the next unrelated document change', async () => {
    const user = userEvent.setup()
    const header = { ...entry(''), contentOmitted: true, version: 1 }
    const changed = { ...header, version: 2 }
    vi.mocked(listDocuments).mockResolvedValueOnce([entry('')]).mockRejectedValueOnce(new Error('502')).mockResolvedValue([entry('Remote')])
    const { rerender } = render(view(header))
    const box = await screen.findByRole('textbox', { name: 'Diary entry' })
    await user.click(box)
    await user.keyboard('Draft')
    await act(async () => { rerender(view(changed)) })
    expect(screen.getByRole('textbox', { name: 'Diary entry' })).toBe(box)
    expect(box).toHaveTextContent('Draft')
    await act(async () => { rerender(view(changed, { ...header, id: 'other', icon: 'Note' })) })
    expect(listDocuments).toHaveBeenCalledTimes(3)
    expect(box).toHaveTextContent('Draft')
  })

  it('reloads once per own entry change and keeps the current draft through refreshes', async () => {
    const user = userEvent.setup()
    const own = { ...entry(''), version: 1 }
    const other = { ...entry(''), id: 'other', creator: { ...own.creator, id: 'u2' } }
    const show = (...documents: FlowDocument[]) => (
      <MentionShell data={mentionFixture()}><DiaryView data={{ ...bootstrap(), documents }} /></MentionShell>
    )
    vi.mocked(listDocuments).mockResolvedValue([own])
    vi.mocked(updateDocument).mockResolvedValue({ ...own, content: 'Saved', version: 2 })
    const { rerender } = render(show(own))
    const box = await screen.findByRole('textbox', { name: 'Diary entry' })
    await user.click(box)
    await user.keyboard('Saved')
    await user.tab()
    await waitFor(() => expect(updateDocument).toHaveBeenCalledTimes(1))
    rerender(show({ ...own }, other, { ...own, id: 'note', icon: 'Note' }))
    expect(listDocuments).toHaveBeenCalledTimes(1)
    await user.click(box)
    await user.keyboard('New ')
    expect(box).toHaveTextContent('New Saved')
    const changed = { ...own, version: 2, content: 'Saved' }
    vi.mocked(listDocuments).mockResolvedValue([changed])
    await act(async () => { rerender(show(changed, other)) })
    rerender(show({ ...changed }, { ...other, version: 3 }))
    expect(listDocuments).toHaveBeenCalledTimes(2)
    expect(screen.getByRole('textbox', { name: 'Diary entry' })).toHaveTextContent('New Saved')
  })

  it('follows a later version after saving and sends nothing on an untouched blur', async () => {
    const user = userEvent.setup()
    const original = { ...entry(''), version: 1 }
    const remote = { ...entry('Other device'), version: 3 }
    vi.mocked(listDocuments).mockResolvedValueOnce([original]).mockResolvedValue([remote])
    vi.mocked(updateDocument).mockResolvedValue({ ...entry('Saved'), version: 2 })
    const { rerender } = render(view(original))
    const box = await screen.findByRole('textbox', { name: 'Diary entry' })
    await user.click(box)
    await user.keyboard('Saved')
    await user.tab()
    await act(async () => { rerender(view(remote)) })
    await user.click(box)
    await user.tab()
    expect(updateDocument).toHaveBeenCalledTimes(1)
    expect(box).toHaveTextContent('Other device')
  })

  it.each(['refresh', 'response', 'fetch'])('saves the next edit against the version shown after conflict (%s)', async source => {
    const user = userEvent.setup()
    const original = { ...entry(''), version: 4 }
    const remote = { ...entry('Remote'), version: 5 }
    vi.mocked(listDocuments).mockResolvedValueOnce([original]).mockResolvedValue([remote])
    vi.mocked(updateDocument).mockRejectedValueOnce(Object.assign(new Error('This item changed in another session'), {
      status: 409, current: source === 'response' ? remote : undefined,
    })).mockResolvedValue({ ...entry('New Mine'), version: 6 })
    const { rerender } = render(view(original))
    const box = await screen.findByRole('textbox', { name: 'Diary entry' })
    await user.click(box)
    if (source === 'refresh') await act(async () => { rerender(view(remote)) })
    await user.keyboard('Mine')
    await user.tab()
    expect(updateDocument).toHaveBeenCalledWith(original.id, expect.objectContaining({ content: 'Mine', expectedVersion: 4 }), 'alpha')
    expect(await screen.findByText('Could not save')).toBeVisible()
    await user.click(box)
    await user.tab()
    expect(box).toHaveTextContent('Mine')
    expect(updateDocument).toHaveBeenCalledTimes(1)
    expect.soft(screen.queryByText('Remote')).toBeInTheDocument()
    await user.click(box)
    await user.keyboard('New ')
    await user.tab()
    expect(updateDocument).toHaveBeenLastCalledWith(original.id, expect.objectContaining({ content: 'New Mine', expectedVersion: 5 }), 'alpha')
    expect(screen.queryByText('Could not save')).toBeNull()
  })

  it('keeps edits made during a save and bases the next save on the confirmed version', async () => {
    const user = userEvent.setup()
    let confirm!: (doc: FlowDocument) => void
    const pending = new Promise<FlowDocument>(resolve => { confirm = resolve })
    vi.mocked(listDocuments).mockResolvedValue([{ ...entry(''), version: 1 }])
    vi.mocked(updateDocument).mockReturnValueOnce(pending).mockResolvedValue({ ...entry('New First'), version: 3 })
    render(view())
    const box = await screen.findByRole('textbox', { name: 'Diary entry' })
    await user.click(box)
    await user.keyboard('First')
    await user.tab()
    await user.click(box)
    await user.keyboard('New ')
    await user.tab()
    expect(updateDocument).toHaveBeenCalledTimes(1)
    await act(async () => { confirm({ ...entry('First'), version: 2 }) })
    expect(box).toHaveTextContent('New First')
    expect(updateDocument).toHaveBeenLastCalledWith('diary-1', expect.objectContaining({ content: 'New First', expectedVersion: 2 }), 'alpha')
  })

  it('keeps a queued deletion in the original workspace after navigation', async () => {
    const user = userEvent.setup()
    let confirm!: (doc: FlowDocument) => void
    vi.mocked(updateDocument).mockReturnValueOnce(new Promise(resolve => { confirm = resolve }))
    vi.mocked(listDocuments).mockResolvedValue([{ ...entry(''), version: 1 }])
    const { unmount } = render(view())
    const box = await screen.findByRole('textbox', { name: 'Diary entry' })
    await user.click(box)
    await user.keyboard('First')
    await user.tab()
    await user.click(box)
    await user.clear(box)
    await user.tab()
    expect(deleteDocument).not.toHaveBeenCalled()
    unmount()
    clearSessionCaches('u1', 'alpha')
    await act(async () => { confirm({ ...entry('First'), version: 2 }) })
    expect(deleteDocument).toHaveBeenCalledWith('diary-1', 'alpha')
  })

  it.each(['DELETE', 'PATCH'])('stops queued diary saves after sign-out during %s', async method => {
    const api = await vi.importActual<typeof import('@/lib/api')>('@/lib/api')
    const user = userEvent.setup()
    const writes: string[] = []
    let finish!: () => void
    vi.stubGlobal('fetch', async (_url: string, init: RequestInit) => {
      writes.push(init.method!)
      if (writes.length === 1) return new Promise<Response>(resolve => {
        finish = () => resolve(method === 'DELETE' ? new Response(null, { status: 204 }) : Response.json(entry('First')))
      })
      return Response.json(entry('Mine'))
    })
    vi.mocked(listDocuments).mockResolvedValue([entry('Original')])
    if (method === 'DELETE') vi.mocked(deleteDocument).mockImplementationOnce(api.deleteDocument)
    const page = (id: string) => <MentionShell data={mentionFixture()}>
      <DiaryView data={{ ...bootstrap(), viewer: { ...bootstrap().viewer, id } }} />
    </MentionShell>
    await vi.mocked(createDocument).withImplementation(api.createDocument, async () => {
      await vi.mocked(updateDocument).withImplementation(api.updateDocument, async () => {
        const first = render(page('u1'))
        const box = await screen.findByRole('textbox', { name: 'Diary entry' })
        await user.clear(box)
        if (method === 'PATCH') await user.keyboard('First')
        await user.tab()
        await user.click(box)
        await user.keyboard('Mine')
        await user.tab()
        expect(writes).toEqual([method])
        first.unmount()
        clearSessionCaches('u1')
        vi.mocked(listDocuments).mockResolvedValue([])
        render(page('u2'))
        await screen.findByText('No entries yet')
        await act(async () => finish())
      })
    })
    expect(writes).toEqual([method])
  })

  it('retries the same replacement after a lost response and saves later edits on that entry', async () => {
    const user = userEvent.setup()
    let deleted!: () => void
    const replacement = { ...entry('Again'), id: 'new', version: 1 }
    vi.mocked(listDocuments).mockResolvedValue([entry('Original')])
    vi.mocked(deleteDocument).mockReturnValueOnce(new Promise(resolve => { deleted = resolve }))
    const create = vi.mocked(createDocument).mockClear().mockRejectedValueOnce(new TypeError('offline')).mockResolvedValueOnce(replacement)
    vi.mocked(updateDocument).mockResolvedValue({ ...replacement, content: 'Again later', version: 2 })
    render(view())
    const box = await screen.findByRole('textbox', { name: 'Diary entry' })
    await user.clear(box)
    await user.tab()
    await user.click(box)
    await user.keyboard('Again')
    await act(async () => deleted())
    expect(create).toHaveBeenCalledOnce()
    await user.keyboard(' later')
    await user.tab()
    expect(create).toHaveBeenCalledTimes(2)
    expect(create.mock.calls[0]).toEqual([expect.objectContaining({ content: 'Again' }), 'alpha', expect.any(String)])
    expect(create.mock.calls[1]).toEqual(create.mock.calls[0])
    expect(updateDocument).toHaveBeenCalledWith('new', expect.objectContaining({ content: 'Again later', expectedVersion: 1 }), 'alpha')
  })

  it('keeps the replacement editor draft when the original retries creation', async () => {
    const user = userEvent.setup()
    let deleted!: () => void, created!: (doc: FlowDocument) => void
    const replacement = { ...entry('Again'), id: 'new', version: 1 }
    vi.mocked(listDocuments).mockResolvedValueOnce([entry('Original')]).mockResolvedValue([replacement])
    vi.mocked(deleteDocument).mockReturnValueOnce(new Promise(resolve => { deleted = resolve }))
    vi.mocked(createDocument).mockClear().mockRejectedValueOnce(new TypeError('offline'))
      .mockReturnValueOnce(new Promise(resolve => { created = resolve }))
    vi.mocked(updateDocument).mockResolvedValue({ ...replacement, content: 'Draft', version: 2 })
    const { rerender } = render(view())
    const box = await screen.findByRole('textbox', { name: 'Diary entry' })
    await user.clear(box)
    await user.tab()
    await user.click(box)
    await user.keyboard('Again')
    await act(async () => deleted())
    await act(async () => rerender(view(replacement)))
    const other = screen.getAllByRole('textbox', { name: 'Diary entry' }).find(editor => editor !== box)!
    await user.clear(other)
    await user.keyboard('Draft')
    expect(createDocument).toHaveBeenCalledTimes(2)
    await act(async () => created(replacement))
    expect(screen.getByRole('textbox', { name: 'Diary entry' })).toHaveTextContent('Draft')
    expect(updateDocument).not.toHaveBeenCalled()
    await user.tab()
    expect(updateDocument).toHaveBeenCalledWith('new', expect.objectContaining({ content: 'Draft', expectedVersion: 1 }), 'alpha')
  })

  it('saves typing during deletion and replacement under the new entry', async () => {
    const user = userEvent.setup()
    let deleted!: () => void, created!: (doc: FlowDocument) => void
    const replacement = { ...entry('Again'), id: 'new', version: 1 }
    vi.mocked(listDocuments).mockResolvedValue([entry('Original')])
    vi.mocked(deleteDocument).mockReturnValueOnce(new Promise(resolve => { deleted = resolve }))
    vi.mocked(createDocument).mockReturnValueOnce(new Promise(resolve => { created = resolve }))
    vi.mocked(updateDocument).mockImplementation(async (_, input) => ({ ...replacement, content: input.content!, version: 2 }))
    const { rerender } = render(view())
    const box = await screen.findByRole('textbox', { name: 'Diary entry' })
    await user.click(box)
    await user.clear(box)
    await user.tab()
    expect(deleteDocument).toHaveBeenCalledWith('diary-1', 'alpha')
    await user.click(box)
    await user.keyboard('Again')
    vi.mocked(listDocuments).mockResolvedValue([])
    await act(async () => rerender(view(entry('Original'))))
    expect(box).toBeInTheDocument()
    await act(async () => deleted())
    expect(createDocument).toHaveBeenCalledWith(expect.objectContaining({
      content: 'Again', contentData: { diaryDate: '2026-09-22', kind: 'diary' },
    }), 'alpha', expect.any(String))
    await user.keyboard(' later')
    await user.tab()
    await act(async () => created(replacement))
    expect(updateDocument).toHaveBeenCalledWith('new', expect.objectContaining({ content: 'Again later', expectedVersion: 1 }), 'alpha')
    expect(screen.getByRole('textbox', { name: 'Diary entry' })).toHaveTextContent('Again later')
  })

  it('renders empty state and creates an entry', async () => {
    const user = userEvent.setup()
    render(view())
    expect(await screen.findByText('No entries yet')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'New entry' }))
    expect(createDocument).toHaveBeenCalled()
    expect(await screen.findByRole('textbox', { name: 'Diary entry' })).toBeInTheDocument()
  })

  it('saves mentions as markdown links when the entry loses focus, and shows chips when the entry is loaded again', async () => {
    const user = userEvent.setup()
    vi.mocked(listDocuments).mockResolvedValue([entry('')])
    vi.mocked(updateDocument).mockImplementation(async (_id, input) => entry((input as { content: string }).content))
    const first = render(view())
    const box = await screen.findByRole('textbox', { name: 'Diary entry' })
    await user.click(box)
    await user.keyboard('Met @Launch')
    await user.click(await screen.findByRole('option', { name: /Launch plan/ }))
    pasteText(box, `${window.location.origin}${mentionUrls.project}`)
    await waitFor(() => expect(document.querySelector('a[data-agent-entity="project"]')).toHaveTextContent('Project one'))
    await user.click(screen.getByRole('button', { name: 'New entry' }))
    await waitFor(() => expect(updateDocument).toHaveBeenCalledTimes(1))
    const content = (vi.mocked(updateDocument).mock.calls[0][1] as { content: string }).content
    expect(content).toContain('[Launch plan](/workspace/document/plan-abc)')
    expect(content).toContain('[Project one](/workspace/project/project-one/overview)')
    first.unmount()
    vi.mocked(listDocuments).mockResolvedValue([entry(content)])
    render(view())
    await waitFor(() => expect(document.querySelector('a[data-agent-entity="document"]')).toHaveTextContent('Launch plan'))
  })
})
