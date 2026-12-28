import type { ComponentProps } from 'react'
import { act, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { ApiError } from '@/lib/api-client'
import { makeBootstrap, viewer } from '@/test/fixtures'
import { createComment, deleteComment, fetchIssueHistory, type IssueHistoryPage, updateComment } from '@/lib/api'
import type { ActivityTimeline } from './activity-timeline'
import { PagedActivityTimeline } from './paged-activity-timeline'

vi.mock('@/lib/api', () => ({fetchIssueHistory:vi.fn(),updateComment:vi.fn(),createComment:vi.fn(),deleteComment:vi.fn(),toggleCommentReaction:vi.fn()}))
vi.mock('./activity-timeline', () => ({
  ActivityTimeline: ({ comments, onEdit, onDelete, onReply }: ComponentProps<typeof ActivityTimeline>) => <div>{comments.map(comment => <div key={comment.id}>
    <button onClick={() => void onEdit(comment.id, 'Edited history comment')}>{comment.body}</button>
    <button onClick={() => void onReply('Reply', undefined, comment.id)}>Reply to {comment.body}</button>
    <button onClick={() => void onDelete(comment.id)}>Delete {comment.body}</button>
  </div>)}</div>,
}))

it('loads older pages without accumulating history and edits the displayed page', async () => {
  const recent = {id:'recent',version:1,user:viewer,body:'Recent comment',createdAt:'2026-09-09',reactions:{}}
  const old = {...recent,id:'old',body:'Older comment'}
  vi.mocked(fetchIssueHistory).mockResolvedValueOnce({comments:[old],activities:[]})
    .mockResolvedValueOnce({comments:[recent],activities:[],commentsCursor:'older'})
  vi.mocked(updateComment).mockResolvedValue({...old,body:'Edited history comment',version:2})
  const onEdit=vi.fn()
  render(<I18nProvider><PagedActivityTimeline issueId="issue-1" cursors={{commentsCursor:'older'}} comments={[recent]} events={[]} viewerId={viewer.id} onEdit={onEdit} onReply={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}/></I18nProvider>)
  await userEvent.click(screen.getByRole('button',{name:'Older activity'}))
  await screen.findByText('Older comment')
  expect(screen.queryByText('Recent comment')).not.toBeInTheDocument()
  expect(fetchIssueHistory).toHaveBeenCalledWith('issue-1',expect.any(AbortSignal),{commentsCursor:'older',activitiesCursor:undefined})
  await userEvent.click(screen.getByText('Older comment'))
  await screen.findByText('Edited history comment')
  expect(updateComment).toHaveBeenCalledWith('issue-1','old','Edited history comment',undefined,1)
  expect(onEdit).not.toHaveBeenCalled()
  await userEvent.click(screen.getByRole('button',{name:'Newer activity'}))
  await waitFor(()=>expect(screen.getByText('Recent comment')).toBeInTheDocument())
  expect(screen.queryByText('Edited history comment')).not.toBeInTheDocument()
})

function historyView(initial: IssueHistoryPage['comments'] = [], lost = vi.fn()) {
  const context = makeBootstrap()
  const view = (comments = initial) => <I18nProvider><PagedActivityTimeline issueId="issue-1" cursors={{ commentsCursor: 'older' }} context={context}
    comments={comments} events={[]} viewerId={viewer.id} onEdit={vi.fn()} onReply={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}
    onNewest={vi.fn()} onAccessLost={lost}/></I18nProvider>
  const reconnect = () => act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: context.workspace.urlKey, force: true, reconnect: true } })) })
  return { view, reconnect }
}

it.each(['refused', 'closed'])('keeps the cursor read scoped to the confirmed page when %s', async outcome => {
  const recent = { id: 'recent', version: 1, user: viewer, body: 'Newest', createdAt: '2026-09-09', reactions: {} }
  const older = { ...recent, id: 'old', body: 'Older' }
  let refuse!: (error: Error) => void
  const read = vi.mocked(fetchIssueHistory).mockReset().mockResolvedValueOnce({ comments: [older], activities: [] })
    .mockReturnValueOnce(new Promise((_, reject) => { refuse = reject }))
  const lost = vi.fn()
  const { view, reconnect } = historyView([recent], lost)
  const { rerender } = render(view())
  await userEvent.click(screen.getByText('Older activity'))
  await screen.findByText('Older')
  rerender(view())
  expect(read).toHaveBeenCalledTimes(1)
  reconnect()
  expect(read).toHaveBeenCalledTimes(1)
  rerender(view())
  expect(read).toHaveBeenCalledTimes(2)
  expect(screen.queryByRole('status')).toBeNull()
  if (outcome === 'closed') {
    await userEvent.click(screen.getByText('Newer activity'))
    expect(read.mock.calls[1][1]?.aborted).toBe(true)
    expect(screen.getByText('Newest')).toBeVisible()
  }
  await act(async () => { refuse(new ApiError('Unavailable', 403)) })
  if (outcome === 'closed') expect(lost).not.toHaveBeenCalled()
  else expect(lost).toHaveBeenCalledWith('issue-1')
})

it.each(['edit', 'delete'])('refreshes other comments when a local %s finishes during reconnect', async action => {
  const mine = { id: 'one', body: 'Before', version: 1, user: viewer, createdAt: '2026-09-09', reactions: {} }
  const other = { ...mine, id: 'two', body: 'Old' }
  const updated = { ...other, body: 'Updated', version: 2 }
  let finish!: (page: IssueHistoryPage) => void
  const read = vi.mocked(fetchIssueHistory).mockReset().mockResolvedValueOnce({ comments: [mine, other], activities: [] })
    .mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
  const save = vi.mocked(updateComment).mockReset()
  vi.mocked(deleteComment).mockResolvedValue(undefined)
  const { view, reconnect } = historyView()
  const { rerender } = render(view())
  await userEvent.click(screen.getByText('Older activity'))
  await screen.findByText('Old')
  reconnect()
  rerender(view())
  expect(read).toHaveBeenCalledTimes(2)
  if (action === 'edit') {
    save.mockResolvedValueOnce({ ...mine, body: 'Mine', version: 2 })
    await userEvent.click(screen.getByText('Before'))
    await screen.findByText('Mine')
  } else {
    await userEvent.click(screen.getByText('Delete Before'))
    expect(screen.queryByText('Before')).toBeNull()
  }
  const reply = { ...mine, id: 'reply', parentId: mine.id, body: 'New reply' }
  await act(async () => { finish({ comments: [mine, updated, reply], activities: [] }) })
  expect(screen.queryByText('Before')).toBeNull()
  if (action === 'edit') {
    expect(screen.getByText('Mine')).toBeVisible()
    expect(screen.getByText('New reply')).toBeVisible()
  } else expect(screen.queryByText('New reply')).toBeNull()
  save.mockResolvedValueOnce({ ...updated, body: 'Next edit', version: 3 })
  await userEvent.click(screen.getByText('Updated'))
  expect(save).toHaveBeenLastCalledWith('issue-1', other.id, 'Edited history comment', undefined, 2)
  expect(await screen.findByText('Next edit')).toBeVisible()
})

it('shows one reply when reconnect confirms it before the send finishes', async () => {
  const parent = { id: 'parent', body: 'Parent', version: 1, user: viewer, createdAt: '2026-09-09', reactions: {} }
  const reply = { ...parent, id: 'saved', parentId: parent.id, body: 'Reply' }
  let finish!: (post: typeof reply) => void
  vi.mocked(createComment).mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
  const read = vi.mocked(fetchIssueHistory).mockReset().mockResolvedValue({ comments: [parent], activities: [] })
  const { view, reconnect } = historyView()
  const { rerender } = render(view([]))
  await userEvent.click(screen.getByText('Older activity'))
  await userEvent.click(await screen.findByText('Reply to Parent'))
  reconnect()
  rerender(view([reply]))
  expect(await screen.findByText('Reply')).toBeVisible()
  expect(read).toHaveBeenCalledTimes(2)
  await act(async () => { finish(reply) })
  expect(screen.getAllByText('Reply')).toHaveLength(1)
})
