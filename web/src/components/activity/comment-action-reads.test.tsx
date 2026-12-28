import { act, fireEvent, render, screen } from '@testing-library/react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { I18nProvider } from '@/i18n/i18n'
import * as actions from '@/lib/comment-actions'
import { makeBootstrap, teammate, viewer } from '@/test/fixtures'
import { pasteText, stubEditorEnvironment } from '@/test/mention-host-harness'
import type { Comment } from '@/types/flow'
import { ActivityTimeline } from './activity-timeline'

const root: Comment = { id: 'root', version: 1, user: teammate, body: 'Original', reactions: {}, createdAt: '2026-09-01T00:00:00Z' }
const proposal: actions.CommentAction = { id: 'a', issueId: 'issue-1', commentId: root.id, targetUserId: viewer.id,
  status: 'pending', action: 'priority', arguments: { priority: 1 }, createdAt: root.createdAt }
const incoming = (n: number) => ({ ...root, id: String(n), body: `Incoming ${n}` })
const timeline = (comments: Comment[], parentId = proposal.issueId) =>
  <I18nProvider><ActivityTimeline events={[]} comments={comments} parentId={parentId} viewerId={viewer.id}
    onReply={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}/></I18nProvider>
const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })

beforeEach(() => {
  vi.useFakeTimers()
  vi.spyOn(actions, 'listCommentActions').mockResolvedValue([proposal])
})
afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals(); vi.useRealTimers() })

function pendingAccept() {
  let finish!: (result: Awaited<ReturnType<typeof actions.resolveCommentAction>>) => void
  vi.spyOn(actions, 'resolveCommentAction').mockImplementation(() => new Promise(resolve => { finish = resolve }))
  return () => act(async () => { finish({ issue: makeBootstrap().issues[0], suggestion: { ...proposal, status: 'accepted' } }) })
}

it('keeps an accept pending across a shared read and refreshes own and mixed edits immediately', async () => {
  const finish = pendingAccept()
  const view = render(timeline([root]))
  await advance(0)
  fireEvent.click(screen.getByRole('button', { name: 'Accept' }))
  const rows = [root, incoming(1), incoming(2)]
  view.rerender(timeline(rows.slice(0, 2)))
  view.rerender(timeline(rows))
  await advance(2500)
  expect(screen.getByText('Accepted')).toBeInTheDocument()
  const mine = { ...incoming(4), user: viewer }
  view.rerender(timeline([...rows, incoming(3)]))
  const reads = vi.mocked(actions.listCommentActions)
  reads.mockClear()
  view.rerender(timeline([...rows, incoming(3), mine]))
  expect(reads).toHaveBeenCalledOnce()
  view.rerender(timeline([{ ...root, version: 2 }, ...rows.slice(1), incoming(3), mine, incoming(5)]))
  expect(reads).toHaveBeenCalledTimes(2)
  await advance(0)
  await finish()
  await advance(5000)
  expect(reads).toHaveBeenCalledTimes(2)
  expect(screen.getByText('Accepted')).toBeInTheDocument()
})

it('shows the last suggestion when an accept finishes during its read', async () => {
  const finish = pendingAccept()
  const view = render(timeline([root]))
  await advance(0)
  fireEvent.click(screen.getByRole('button', { name: 'Accept' }))
  const reads = vi.mocked(actions.listCommentActions).mockImplementation(async () => {
    await new Promise(resolve => setTimeout(resolve, 500))
    return [proposal, { ...proposal, id: 'b', commentId: '1' }]
  })
  view.rerender(timeline([root, incoming(1)]))
  await advance(250)
  await finish()
  await advance(250)
  expect(screen.getByText('Accepted')).toBeInTheDocument()
  expect(document.getElementById('comment-1')).toHaveTextContent('Set priority to Urgent')
  await advance(5000)
  expect(reads).toHaveBeenCalledTimes(2)
})

it('cancels the previous issue’s queued read and ignores its late reply', async () => {
  const reads = vi.mocked(actions.listCommentActions)
  const view = render(timeline([root]))
  await advance(0)
  stubEditorEnvironment()
  fireEvent.click(screen.getByRole('button', { name: 'Reply' }))
  await advance(50)
  const draft = screen.getByRole('textbox')
  pasteText(draft, 'Unsent reply')
  reads.mockImplementationOnce(() => new Promise(resolve => setTimeout(() => resolve([proposal]), 500)))
  view.rerender(timeline([root, incoming(1)]))
  view.rerender(timeline([root, incoming(1), incoming(2)]))
  expect(draft).toBeInTheDocument()
  expect(draft).toHaveTextContent('Unsent reply')
  view.rerender(timeline([{ ...root, id: 'other-root' }], 'other'))
  expect(screen.queryByRole('textbox')).toBeNull()
  expect(reads.mock.calls[1][1]?.aborted).toBe(true)
  expect(reads.mock.calls.at(-1)?.[0]).toBe('other')
  expect(screen.queryByText('Set priority to Urgent')).toBeNull()
  await advance(5000)
  expect(reads.mock.calls.map(([id]) => id)).toEqual(['issue-1', 'issue-1', 'other'])
  expect(screen.queryByText('Set priority to Urgent')).toBeNull()
})

it('refreshes on visible return, reconnect and lost access without trailing reads', async () => {
  const visibility = vi.spyOn(document, 'visibilityState', 'get')
  const reads = vi.mocked(actions.listCommentActions)
  const view = render(timeline([root]))
  await advance(0)
  visibility.mockReturnValue('hidden')
  document.dispatchEvent(new Event('visibilitychange'))
  view.rerender(timeline([root, incoming(1)]))
  await advance(3000)
  expect(reads).toHaveBeenCalledOnce()
  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  expect(reads).toHaveBeenCalledTimes(2)
  window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: '', force: true, reconnect: true } }))
  expect(reads).toHaveBeenCalledTimes(3)
  view.rerender(timeline([root, incoming(1), incoming(2)]))
  view.rerender(timeline([root, incoming(1), incoming(2), incoming(3)]))
  await advance(0)
  expect(screen.getByText('Set priority to Urgent')).toBeInTheDocument()
  reads.mockClear().mockRejectedValue(new Error('forbidden'))
  window.dispatchEvent(new CustomEvent(actions.COMMENT_ACTIONS_CHANGED))
  expect(reads).toHaveBeenCalledOnce()
  await advance(0)
  expect(screen.queryByText('Set priority to Urgent')).toBeNull()
  await advance(5000)
  expect(reads).toHaveBeenCalledOnce()
})

it('reads on return only for new comments missed while hidden', async () => {
  const visibility = vi.spyOn(document, 'visibilityState', 'get')
  const change = (state: DocumentVisibilityState) => {
    visibility.mockReturnValue(state)
    document.dispatchEvent(new Event('visibilitychange'))
  }
  const view = render(timeline([root]))
  await advance(0)
  const reads = vi.mocked(actions.listCommentActions).mockClear()
  change('hidden')
  await advance(3000)
  change('visible')
  await advance(3000)
  expect.soft(reads).not.toHaveBeenCalled()
  reads.mockClear()
  change('hidden')
  view.rerender(timeline([root, incoming(1)]))
  view.rerender(timeline([root, incoming(1), incoming(2)]))
  expect(reads).not.toHaveBeenCalled()
  change('visible')
  expect(reads).toHaveBeenCalledOnce()
  await advance(5000)
  expect(reads).toHaveBeenCalledOnce()
})

it('shows the first four-second reply during twenty comments and catches up once after the last', async () => {
  let rows = [root]
  const view = render(timeline(rows))
  await advance(0)
  let aborted = 0
  const reads = vi.mocked(actions.listCommentActions).mockClear().mockImplementation(async (_, signal) => {
    const id = rows.at(-1)!.id
    await new Promise(resolve => setTimeout(resolve, 4000))
    if (signal?.aborted) aborted++
    return [{ ...proposal, id, commentId: id }]
  })
  for (let n = 1; n <= 20; n++) {
    if (n > 1) await advance(500)
    if (n === 9) expect.soft(document.getElementById('comment-1')).toHaveTextContent('Set priority to Urgent')
    rows = [...rows, incoming(n)]
    view.rerender(timeline(rows))
  }
  const during = reads.mock.calls.length
  await advance(8000)
  expect(document.getElementById('comment-20')).toHaveTextContent('Set priority to Urgent')
  const total = reads.mock.calls.length
  await advance(7500)
  expect(reads).toHaveBeenCalledTimes(total)
  expect(total - during).toBeLessThanOrEqual(1)
  expect(aborted).toBe(0)
})

it('retries an unanswered read on return but lets a completed read stand', async () => {
  const visibility = vi.spyOn(document, 'visibilityState', 'get')
  const reads = vi.mocked(actions.listCommentActions).mockImplementationOnce(async () => {
    await new Promise(resolve => setTimeout(resolve, 500))
    throw new DOMException('Aborted', 'AbortError')
  })
  render(timeline([root]))
  visibility.mockReturnValue('hidden')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance(500)
  expect(reads).toHaveBeenCalledOnce()
  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance(0)
  expect(reads).toHaveBeenCalledTimes(2)
  expect(screen.getByText('Set priority to Urgent')).toBeInTheDocument()
})

it('lets an explicit change replace a slow read and its queued follow-up immediately', async () => {
  const view = render(timeline([root]))
  await advance(0)
  const reads = vi.mocked(actions.listCommentActions).mockClear()
  reads.mockImplementationOnce(() => new Promise(resolve => setTimeout(() => resolve([]), 4000)))
  view.rerender(timeline([root, incoming(1)]))
  view.rerender(timeline([root, incoming(1), incoming(2)]))
  await advance(2500)
  expect(reads).toHaveBeenCalledOnce()
  window.dispatchEvent(new CustomEvent(actions.COMMENT_ACTIONS_CHANGED, { detail: proposal.issueId }))
  expect(reads).toHaveBeenCalledTimes(2)
  expect(reads.mock.calls[0][1]?.aborted).toBe(true)
  await advance(5000)
  expect(reads).toHaveBeenCalledTimes(2)
  expect(screen.getByText('Set priority to Urgent')).toBeInTheDocument()
})

it('releases hidden read listeners when the suggestion read settles', async () => {
  const visibility = vi.spyOn(document, 'visibilityState', 'get')
  const onWindow = vi.spyOn(window, 'addEventListener'), onDocument = vi.spyOn(document, 'addEventListener')
  const offWindow = vi.spyOn(window, 'removeEventListener'), offDocument = vi.spyOn(document, 'removeEventListener')
  const live = () => [...onWindow.mock.calls, ...onDocument.mock.calls].filter(([type, fn, options]) =>
    (type === ISSUE_QUERY_INVALIDATED || type === 'visibilitychange')
    && !(typeof options === 'object' && options.signal?.aborted)
    && ![...offWindow.mock.calls, ...offDocument.mock.calls].some(([name, listener]) => name === type && listener === fn))
  const view = render(timeline([root]))
  await advance(0)
  expect(live()).toHaveLength(0)
  visibility.mockReturnValue('hidden')
  view.rerender(timeline([root, incoming(1)]))
  expect(live().map(([type]) => type)).toEqual([ISSUE_QUERY_INVALIDATED, 'visibilitychange'])
  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance(0)
  expect(live()).toHaveLength(0)
})

it('refreshes once from the workspace on reconnect both idle and during a pending read', async () => {
  const reads = vi.mocked(actions.listCommentActions)
  window.addEventListener(ISSUE_QUERY_INVALIDATED, actions.refreshCommentActionsOnReconnect)
  try {
    render(timeline([root]))
    await advance(0)
    const reconnect = (workspaceKey: string) => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey, reconnect: true } }))
    reconnect('other')
    expect(reads).toHaveBeenCalledOnce()
    reconnect('')
    expect(reads).toHaveBeenCalledTimes(2)
    reconnect('')
    expect(reads).toHaveBeenCalledTimes(3)
    await advance(0)
  } finally { window.removeEventListener(ISSUE_QUERY_INVALIDATED, actions.refreshCommentActionsOnReconnect) }
})
