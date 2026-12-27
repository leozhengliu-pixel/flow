import { Editor } from '@tiptap/core'
import { editorViewport } from '@/test/editor-viewport'
import { act, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useLocation } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mentionFixture, mentionUrls, searchMentionFixtureDocuments } from '@/components/editor/mentions/mention-fixtures'
import { MentionShell, pasteText, stubEditorEnvironment } from '@/test/mention-host-harness'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { forgetDiaryDrafts } from './diary-drafts'
import { DiaryPage } from './diary-page'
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
  afterEach(() => { act(() => clearSessionCaches()); vi.unstubAllGlobals() })

  it('opens five entries once each and keeps all five ready as new entries arrive', async () => {
    editorViewport()
    const docs = Array.from({ length: 5 }, (_, i) => ({ ...entry(`Note ${i}`), id: String(i) }))
    vi.mocked(listDocuments).mockResolvedValue(docs)
    const mounts = vi.spyOn(Editor.prototype, 'mount')
    try {
      const { container, rerender } = render(view(...docs))
      const boxes = await screen.findAllByRole('textbox', { name: 'Diary entry' })
      expect(boxes).toHaveLength(5)
      expect(mounts).toHaveBeenCalledTimes(5)
      expect(listDocuments).toHaveBeenCalledOnce()
      const user = userEvent.setup()
      await user.click(boxes[0])
      await user.keyboard('unsent')
      const updated = [{ ...entry('New'), id: 'new' }, ...docs]
      vi.mocked(listDocuments).mockResolvedValue(updated)
      await act(async () => rerender(view(...updated)))
      expect(container).toHaveTextContent('New')
      expect(boxes[0]).toHaveFocus()
      expect(boxes[0]).toHaveTextContent('unsent')
    } finally { mounts.mockRestore() }
  })

  it('prepares distant fields nearest first and makes a scroll target editable before pointer input', async () => {
    editorViewport()
    const docs = Array.from({ length: 12 }, (_, i) => ({ ...entry(`Note ${i}`), id: String(i) }))
    vi.mocked(listDocuments).mockResolvedValue(docs)
    let top = 0
    const bounds = vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (this: HTMLElement) {
      const index = Number(this.textContent?.match(/^Note (\d+)$/)?.[1] ?? 0)
      return new DOMRect(0, index * 1000 - top, 500, 100)
    })
    vi.useFakeTimers()
    try {
      const { container } = render(view(...docs))
      await act(async () => {})
      const rows = container.querySelectorAll('.diary-entry__editor')
      act(() => vi.advanceTimersToNextFrame())
      expect(rows[1].querySelector('[contenteditable=true]')).toBeInTheDocument()
      expect(rows[11].querySelector('[contenteditable=true]')).toBeNull()
      top = 11000
      act(() => container.querySelector('.diary-page')!.dispatchEvent(new Event('scroll')))
      expect(rows[11].querySelector('[contenteditable=true]')).toBeInTheDocument()
      act(() => vi.advanceTimersByTime(500))
      expect(container.querySelectorAll('[contenteditable=true]')).toHaveLength(12)
    } finally {
      bounds.mockRestore()
      vi.useRealTimers()
    }
  })

  it('starts editing on the first click or keyboard focus on a plain preview', async () => {
    editorViewport()
    const docs = Array.from({ length: 12 }, (_, i) => ({ ...entry(`Note ${i}`), id: String(i) }))
    vi.mocked(listDocuments).mockResolvedValue(docs)
    const user = userEvent.setup()
    const { container } = render(view(...docs))
    const fields = container.querySelectorAll<HTMLElement>('.diary-entry__editor')
    await user.click(screen.getByText('Note 10'))
    await waitFor(() => expect(fields[10].querySelector('[contenteditable=true]')).toHaveFocus())
    await user.keyboard(' extra')
    expect(fields[10]).toHaveTextContent('Note 10 extra')
    vi.mocked(updateDocument).mockResolvedValue({ ...docs[10], content: 'Note 10 extra' })
    act(() => fields[11].focus())
    await waitFor(() => expect(fields[11].querySelector('[contenteditable=true]')).toHaveFocus())
  })

  it('opens a mention on the first click after scrolling to a distant entry', async () => {
    const show = editorViewport()
    const docs = Array.from({ length: 8 }, (_, i) => ({ ...entry(i === 7 ? '[Launch plan](/workspace/document/plan-abc)' : `Note ${i}`), id: String(i) }))
    vi.mocked(listDocuments).mockResolvedValue(docs)
    function Location() { return <output>{useLocation().pathname}</output> }
    const { container } = render(<MentionShell data={mentionFixture()}>
      <DiaryView data={{ ...bootstrap(), documents: docs }}/><Location/>
    </MentionShell>)
    const last = container.querySelectorAll('.diary-entry')[7]
    expect(last).toHaveTextContent('Launch plan')
    expect(last.querySelector('[contenteditable=true]')).toBeNull()
    show([last])
    await waitFor(() => expect(last.querySelector('a[data-agent-entity="document"]')).toHaveTextContent('Launch plan'))
    await userEvent.setup().click(last.querySelector('a[data-agent-entity="document"]')!)
    expect(container.querySelector('output')).toHaveTextContent('/workspace/document/plan-abc')
  })

  it('does not start editors for plain entries that pass through during a fast scroll', async () => {
    const show = editorViewport()
    const docs = Array.from({ length: 24 }, (_, i) => ({ ...entry(`Note ${i}`), id: String(i) }))
    vi.mocked(listDocuments).mockResolvedValue(docs)
    const mounts = vi.spyOn(Editor.prototype, 'mount')
    try {
      const { container } = render(view(...docs))
      await act(async () => {})
      const rows = Array.from(container.querySelectorAll('.diary-entry'))
      vi.useFakeTimers()
      for (let i = 0; i < 20; i += 4) {
        show(rows.slice(i, i + 4))
        act(() => { vi.advanceTimersByTime(55) })
      }
      show(rows.slice(20))
      act(() => { vi.advanceTimersByTime(500) })
      expect(mounts).toHaveBeenCalledTimes(4)
      expect(rows[23].querySelector('[contenteditable]')).toHaveAccessibleName('Diary entry')
      expect(rows[0]).toHaveTextContent('Note 0')
    } finally {
      vi.useRealTimers()
      mounts.mockRestore()
    }
  })

  it('opens only nearby entries and protects the active draft through scrolling, refresh and conflict', async () => {
    const show = editorViewport()
    const docs = Array.from({ length: 65 }, (_, i) => ({ ...entry(`Notes **${i}**`), id: String(i), version: 1 }))
    vi.mocked(listDocuments).mockResolvedValue(docs)
    const user = userEvent.setup()
    const { container, rerender } = render(view(...docs))
    const rows = Array.from(container.querySelectorAll('.diary-entry'))
    show([rows[0]])
    const boxes = () => container.querySelectorAll('[contenteditable=true]')
    expect(boxes()).toHaveLength(1)
    expect(rows[64]).toHaveTextContent('Notes 64')
    expect(rows[64].querySelector('.diary-entry__editor strong')).toHaveTextContent('64')
    const first = boxes()[0]
    expect(first).toHaveAccessibleName('Diary entry')
    await user.click(first)
    await user.keyboard('unsent')
    show(rows.slice(1, 60))
    const remote = { ...docs[0], version: 2, content: 'Remote' }
    const updated = [remote, ...docs.slice(1)]
    vi.mocked(listDocuments).mockResolvedValue(updated)
    await act(async () => rerender(view(...updated)))
    expect(first).toHaveFocus()
    expect(first).toHaveTextContent('unsent')
    vi.mocked(updateDocument).mockRejectedValueOnce({ status: 409, current: remote })
    await user.click(screen.getByRole('heading', { name: 'My diary' }))
    await screen.findByText('Could not save')
    show(rows.slice(60))
    expect(boxes().length).toBeLessThanOrEqual(60)
    show([rows[0]])
    expect(first).toBeInTheDocument()
    expect(first).toHaveTextContent('unsent')
    expect(rows[0]).toHaveTextContent('Remote')
  })

  it('keeps locally edited text as a conflict when the entry disappears elsewhere', async () => {
    const own = { ...entry('Original'), id: 'removed', version: 1 }
    const untouched = { ...entry('Other'), id: 'unchanged' }
    vi.mocked(listDocuments).mockResolvedValue([own, untouched])
    const user = userEvent.setup()
    const { rerender } = render(view(own, untouched))
    const box = (await screen.findAllByRole('textbox'))[0]
    await user.click(box)
    await user.keyboard('unsent')
    vi.mocked(listDocuments).mockResolvedValue([])
    await act(async () => rerender(view()))
    expect(box).toBeInTheDocument()
    expect(box).toHaveTextContent('unsent')
    expect(screen.getByText('Could not save')).toBeInTheDocument()
    expect(screen.queryByText('Other')).toBeNull()
    await user.keyboard(' again')
    await user.tab()
    await act(async () => rerender(view(untouched)))
    expect(box).toHaveTextContent('unsent again')
    expect(screen.getByText('Could not save')).toBeVisible()
    expect(updateDocument).not.toHaveBeenCalled()
    expect(createDocument).not.toHaveBeenCalled()
  })

  it('restores a conflict only in its workspace and drops it at session end', async () => {
    const own = { ...entry('Original'), id: 'private-entry', version: 1 }
    const remote = { ...own, content: 'Remote', version: 2 }
    const page = (id: string) => <MentionShell data={mentionFixture()}>
      <DiaryPage data={{ ...bootstrap(), workspace: { ...bootstrap().workspace, id, urlKey: id }, documents: [own] }}/>
    </MentionShell>
    vi.mocked(listDocuments).mockResolvedValue([own])
    vi.mocked(updateDocument).mockRejectedValueOnce({ status: 409, current: remote })
    const user = userEvent.setup()
    const { rerender } = render(page('first'))
    await user.click(await screen.findByRole('textbox'))
    await user.keyboard('unsent')
    await user.tab()
    await screen.findByText('Could not save')
    await act(async () => rerender(page('other')))
    expect(screen.getByRole('textbox')).not.toHaveTextContent('unsent')
    vi.mocked(listDocuments).mockResolvedValue([remote])
    await act(async () => rerender(page('first')))
    expect(screen.getByRole('textbox')).toHaveTextContent('unsent')
    expect(screen.getByText('Could not save')).toBeInTheDocument()
    await act(async () => rerender(page('other')))
    clearSessionCaches()
    await act(async () => rerender(page('first')))
    expect(screen.getByRole('textbox')).not.toHaveTextContent('unsent')
  })

  const start = { ...entry(''), version: 1 }
  const remote = { ...entry('Remote'), version: 2 }
  const edit = async (box: HTMLElement, text: string) => {
    const user = userEvent.setup()
    await user.click(box)
    if (text) await user.keyboard(text)
    await user.tab()
  }
  const saveAgain = async (box: HTMLElement) => {
    vi.mocked(updateDocument).mockResolvedValueOnce({ ...entry('New Mine'), version: 3 })
    await edit(box, 'New ')
    expect(updateDocument).toHaveBeenLastCalledWith(start.id, expect.objectContaining({ content: 'New Mine', expectedVersion: 2 }), 'alpha')
    expect(screen.queryByText('Could not save')).toBeNull()
  }

  it('keeps a late conflict after leaving, then saves against the refreshed list', async () => {
    let reject!: (error: unknown) => void
    vi.mocked(listDocuments).mockResolvedValueOnce([start]).mockResolvedValue([remote])
    vi.mocked(updateDocument).mockReturnValueOnce(new Promise((_, fail) => { reject = fail }))
    const page = render(view(start))
    await edit(await screen.findByRole('textbox'), 'Mine')
    page.unmount()
    await act(async () => reject({ status: 409, current: remote }))
    render(view(remote))
    const box = await screen.findByRole('textbox')
    expect(box).toHaveTextContent('Mine')
    expect(screen.getByText('Could not save')).toBeVisible()
    await saveAgain(box)
  })

  it('shares the pending edit and the resolution, including after the other pane refocuses', async () => {
    vi.mocked(listDocuments).mockResolvedValue([start])
    vi.mocked(updateDocument).mockRejectedValueOnce({ status: 409, current: remote })
    const first = render(view(start))
    const second = render(view(start))
    const [a, b] = await screen.findAllByRole('textbox')
    await edit(a, 'Mine')
    expect.soft(b).toHaveTextContent('Mine')
    expect.soft(screen.queryAllByText('Could not save')).toHaveLength(2)
    await saveAgain(a)
    expect(b).toHaveTextContent('New Mine')
    await edit(b, '')
    expect(updateDocument).toHaveBeenCalledTimes(2)
    first.unmount()
    second.unmount()
    const saved = { ...entry('New Mine'), version: 3 }
    vi.mocked(listDocuments).mockResolvedValue([saved])
    render(view(saved))
    expect(await screen.findByRole('textbox')).toHaveTextContent('New Mine')
    expect(screen.queryByText('Could not save')).toBeNull()
  })

  it('keeps a conflict when the second pane closes and workspace caches are refreshed', async () => {
    vi.mocked(listDocuments).mockResolvedValue([start])
    vi.mocked(updateDocument).mockRejectedValueOnce({ status: 409, current: remote })
    const first = render(view(start))
    const second = render(view(start))
    await edit((await screen.findAllByRole('textbox'))[0], 'Mine')
    second.unmount()
    first.unmount()
    clearSessionCaches('u1', 'alpha')
    vi.mocked(listDocuments).mockResolvedValue([remote])
    render(view(remote))
    const box = await screen.findByRole('textbox')
    expect(box).toHaveTextContent('Mine')
    await saveAgain(box)
  })

  it('preserves unsent text through workspace invalidation and clears it at session end', async () => {
    vi.mocked(listDocuments).mockResolvedValue([start])
    const page = render(view(start))
    await userEvent.type(await screen.findByRole('textbox'), 'Mine')
    clearSessionCaches('u1', 'alpha')
    page.unmount()
    render(view(start))
    const box = await screen.findByRole('textbox')
    expect.soft(box).toHaveTextContent('Mine')
    await userEvent.type(box, 'More')
    act(() => clearSessionCaches('u1'))
    expect(screen.queryByText(/More/)).toBeNull()
  })

  it('discards the mounted draft and ignores a late save after confirmed loss of access', async () => {
    let reject!: (error: unknown) => void
    vi.mocked(listDocuments).mockResolvedValueOnce([start]).mockResolvedValue([remote])
    vi.mocked(updateDocument).mockReturnValueOnce(new Promise((_, fail) => { reject = fail }))
    const page = render(view(start))
    await edit(await screen.findByRole('textbox'), 'Mine')
    act(() => forgetDiaryDrafts('u1', 'other'))
    expect(screen.getByRole('textbox')).toHaveTextContent('Mine')
    act(() => forgetDiaryDrafts('u1', 'alpha'))
    expect(screen.queryByRole('textbox')).toBeNull()
    page.unmount()
    await act(async () => reject({ status: 409, current: remote }))
    render(view(remote))
    expect(await screen.findByRole('textbox')).toHaveTextContent('Remote')
    expect(screen.queryByText('Could not save')).toBeNull()
  })

  it.each(['list', 'response'])('ends the conflict on identical text from the %s and saves the next change', async source => {
    const matching = { ...entry('Mine'), version: 3 }
    vi.mocked(listDocuments).mockResolvedValueOnce([start]).mockResolvedValue([matching])
    vi.mocked(updateDocument).mockRejectedValueOnce({ status: 409, current: source === 'response' ? matching : remote })
    const { rerender } = render(view(start))
    const box = await screen.findByRole('textbox')
    await edit(box, 'Mine')
    if (source === 'list') await act(async () => rerender(view(matching)))
    expect.soft(screen.queryByText('Could not save')).toBeNull()
    vi.mocked(updateDocument).mockResolvedValueOnce({ ...entry('Next Mine'), version: 4 })
    await edit(box, 'Next ')
    expect(updateDocument).toHaveBeenLastCalledWith(start.id, expect.objectContaining({ content: 'Next Mine', expectedVersion: 3 }), 'alpha')
  })

  it('scopes an unkeyed view before another viewer sees or edits the same document ID', async () => {
    const other = { ...entry('Other'), creator: { ...bootstrap().viewer, id: 'u2' }, version: 7 }
    const account = () => <MentionShell data={mentionFixture()}><DiaryView data={{ ...bootstrap(), viewer: other.creator, documents: [other] }}/></MentionShell>
    vi.mocked(listDocuments).mockResolvedValueOnce([start]).mockResolvedValue([other])
    vi.mocked(updateDocument).mockRejectedValueOnce({ status: 409, current: remote })
    const page = render(view(start))
    await edit(await screen.findByRole('textbox'), 'Mine')
    await act(async () => page.rerender(account()))
    expect.soft(screen.getByRole('textbox')).toHaveTextContent('Other')
    page.unmount()
    render(account())
    const box = await screen.findByRole('textbox')
    expect(box).not.toHaveTextContent('Mine')
    vi.mocked(updateDocument).mockResolvedValueOnce({ ...other, version: 8, content: 'New Other' })
    await edit(box, 'New ')
    expect(updateDocument).toHaveBeenLastCalledWith(other.id, expect.objectContaining({ content: 'New Other', expectedVersion: 7 }), 'alpha')
  })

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
    await act(async () => { confirm({ ...entry('First'), version: 2 }) })
    expect(deleteDocument).toHaveBeenCalledWith('diary-1', 'alpha')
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

describe('Diary field preparation', () => {
  it.each(['plain', 'address'])('measures %s fields once per layout and resumes when shown', async kind => {
    editorViewport()
    stubEditorEnvironment()
    let visible = true
    let resize!: () => void
    vi.stubGlobal('ResizeObserver', class {
      callback: () => void
      constructor(callback: () => void) { this.callback = callback }
      observe(node: HTMLElement) { if (node.classList.contains('diary-page')) resize = this.callback }
      unobserve() {}
      disconnect() {}
    })
    const docs = Array.from({ length: 24 }, (_, i) => ({ ...entry(`Note ${i}${kind === 'address' ? ' https://example.org' : ''}`), id: String(i) }))
    vi.mocked(listDocuments).mockResolvedValue(docs)
    let reads = 0
    const bounds = vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (this: HTMLElement) {
      if (this.classList.contains('diary-entry__editor')) reads++
      const index = Number(this.textContent?.match(/^Note (\d+)/)?.[1] ?? 0)
      return new DOMRect(0, index * 1000, 500, visible ? 100 : 0)
    })
    vi.useFakeTimers()
    try {
      const { container } = render(view(...docs))
      await act(async () => {})
      const count = () => container.querySelectorAll('[contenteditable=true]').length
      expect(count()).toBe(1)
      act(() => vi.advanceTimersToNextFrame())
      reads = 0
      act(() => vi.advanceTimersByTime(80))
      expect(reads).toBe(0)
      visible = false
      act(() => resize())
      const paused = count()
      act(() => vi.advanceTimersByTime(80))
      expect(count()).toBe(paused)
      visible = true
      act(() => resize())
      act(() => vi.advanceTimersByTime(500))
      expect(count()).toBe(docs.length)
    } finally {
      bounds.mockRestore()
      vi.useRealTimers()
      act(() => clearSessionCaches())
      vi.unstubAllGlobals()
    }
  })
})
