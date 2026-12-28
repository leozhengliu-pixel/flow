import { act, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { ApiError } from '@/lib/api-client'
import { makeBootstrap, viewer } from '@/test/fixtures'
import { fetchIssueHistory, updateComment } from '@/lib/api'
import { PagedActivityTimeline } from './paged-activity-timeline'

vi.mock('@/lib/api', () => ({fetchIssueHistory:vi.fn(),updateComment:vi.fn(),createComment:vi.fn(),deleteComment:vi.fn(),toggleCommentReaction:vi.fn()}))
vi.mock('./activity-timeline', () => ({ ActivityTimeline: ({comments,onEdit}: {comments:{id:string;body:string}[];onEdit:(id:string,body:string)=>Promise<void>}) => <div>{comments.map(comment=><button key={comment.id} onClick={()=>void onEdit(comment.id,'Edited history comment')}>{comment.body}</button>)}</div> }))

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

it.each(['refused', 'closed'])('keeps the cursor read scoped to the confirmed page when %s', async outcome => {
  const recent = { id: 'recent', version: 1, user: viewer, body: 'Newest', createdAt: '2026-09-09', reactions: {} }
  const older = { ...recent, id: 'old', body: 'Older' }
  let refuse!: (error: Error) => void
  const read = vi.mocked(fetchIssueHistory).mockReset().mockResolvedValueOnce({ comments: [older], activities: [] })
    .mockReturnValueOnce(new Promise((_, reject) => { refuse = reject }))
  const lost = vi.fn()
  const context = makeBootstrap()
  const view = () => <I18nProvider><PagedActivityTimeline issueId="issue-1" cursors={{ commentsCursor: 'older' }} context={context}
    comments={[recent]} events={[]} viewerId={viewer.id} onEdit={vi.fn()} onReply={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}
    onNewest={vi.fn()} onAccessLost={lost}/></I18nProvider>
  const { rerender } = render(view())
  await userEvent.click(screen.getByText('Older activity'))
  await screen.findByText('Older')
  rerender(view())
  expect(read).toHaveBeenCalledTimes(1)
  act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: context.workspace.urlKey, force: true, reconnect: true } })) })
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
