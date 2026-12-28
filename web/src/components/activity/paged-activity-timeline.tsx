import { useEffect, useRef, useState, type ComponentProps } from 'react'
import { ChevronDown, ChevronUp } from 'lucide-react'
import { createComment, deleteComment, type IssueHistoryPage, toggleCommentReaction, updateComment } from '@/lib/api'
import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from '@/components/issue-explorer/paged-issue-invalidation'
import { useStableCallback } from '@/hooks/use-latest-ref'
import { ApiError } from '@/lib/api-client'
import { loadLocalIssueHistory, localSliceScope } from '@/lib/local-store-slices'
import { useI18n } from '@/i18n/i18n'
import { ActivityTimeline } from './activity-timeline'

type Cursor = { commentsCursor?: string; activitiesCursor?: string }
type Page = IssueHistoryPage

function refreshedPage(result: Page, newest: Page['comments'], before: Page, current: Page) {
  // A reply posted after the older cursor can be on the newest page while its parent stays here.
  const comments = new Map(result.comments.map(comment => [comment.id, comment]))
  for (const reply of newest) {
    if (reply.parentId && comments.has(reply.parentId) && !comments.has(reply.id) && !reply.id.startsWith('optimistic-')) {
      comments.set(reply.id, reply)
    }
  }
  if (current !== before) {
    // Writes replace only the affected comments. Keep those changes and apply the read everywhere else.
    const previous = new Map(before.comments.map(comment => [comment.id, comment]))
    for (const comment of current.comments) {
      if (previous.get(comment.id) !== comment) comments.set(comment.id, comment)
      previous.delete(comment.id)
    }
    // IDs left over were deleted during the read, along with their replies.
    for (const comment of comments.values()) {
      if (previous.has(comment.id) || (comment.parentId && previous.has(comment.parentId))) comments.delete(comment.id)
    }
  }
  return { ...result, comments: [...comments.values()] }
}

export function PagedActivityTimeline({ issueId, cursors, onNewest, onAccessLost, ...props }: ComponentProps<typeof ActivityTimeline> & { issueId: string; cursors?: Cursor; onNewest?: () => void; onAccessLost?: (id: string) => void }) {
  const { t } = useI18n()
  const [page, setPage] = useState<Page>()
  const [request, setRequest] = useState<Cursor>()
  const [previous, setPrevious] = useState<(Cursor | undefined)[]>([])
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')
  const active = useRef<AbortController | undefined>(undefined)
  const [seenIssueId, setSeenIssueId] = useState(issueId)
  if (seenIssueId !== issueId) { setSeenIssueId(issueId); setPage(undefined); setRequest(undefined); setPrevious([]); setLoading(false) }
  const reconnect = useRef(false)
  const workspace = props.context?.workspace.urlKey
  useEffect(() => {
    const invalidate = (event: Event) => {
      const detail = (event as CustomEvent<IssueQueryInvalidation>).detail
      if (!request || !detail?.reconnect || detail.workspaceKey !== workspace) return
      active.current?.abort()
      setLoading(false)
      reconnect.current = true
    }
    window.addEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
    return () => {
      window.removeEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
      reconnect.current = false
      active.current?.abort()
    }
  }, [issueId, request, workspace, props.viewerId])
  const next = page ?? cursors
  const changed = () => window.dispatchEvent(new CustomEvent('flow-issue-history-changed', { detail: issueId }))
  const edit: typeof props.onEdit = async (id, body, bodyData) => {
    if (!page) return props.onEdit(id, body, bodyData)
    const saved = await updateComment(issueId, id, body, bodyData, page.comments.find(comment => comment.id === id)?.version)
    setPage(current => current ? { ...current, comments: current.comments.map(comment => comment.id === id ? saved : comment) } : current); changed()
  }
  const remove: typeof props.onDelete = async id => {
    if (!page) return props.onDelete(id)
    await deleteComment(issueId, id)
    setPage(current => current ? { ...current, comments: current.comments.filter(comment => comment.id !== id && comment.parentId !== id) } : current); changed()
  }
  const reply: typeof props.onReply = async (body, bodyData, parentId, creationKey) => {
    if (!page) return props.onReply(body, bodyData, parentId, creationKey)
    const saved = await createComment(issueId, body, bodyData, parentId, creationKey)
    setPage(current => current && !current.comments.some(comment => comment.id === saved.id)
      ? { ...current, comments: [...current.comments, saved] } : current)
    changed()
  }
  const react: typeof props.onReaction = async (id, emoji) => {
    if (!page) return props.onReaction(id, emoji)
    const saved = await toggleCommentReaction(issueId, id, emoji)
    setPage(current => current ? { ...current, comments: current.comments.map(comment => comment.id === id ? saved : comment) } : current); changed()
  }
  const load = useStableCallback(async (target: Cursor | undefined, direction: 'older' | 'newer' | 'refresh') => {
    if (loading) return
    reconnect.current = false
    active.current?.abort()
    // The newest page and its write handlers belong to the live reader.
    if (!target && onNewest) { setPrevious([]); setRequest(undefined); setPage(undefined); setError(''); return onNewest() }
    setLoading(direction !== 'refresh'); setError('')
    const controller = new AbortController(); active.current = controller
    try {
      const scope = props.context && localSliceScope({ viewer: { id: props.viewerId }, workspace: props.context.workspace })
      const result = await loadLocalIssueHistory(issueId, scope, controller.signal, target, direction === 'refresh')
      if (controller.signal.aborted) return
      if (direction === 'refresh') return setPage(current => page && current ? refreshedPage(result, props.comments, page, current) : current)
      setPrevious(current => direction === 'older' ? [...current, request] : current.slice(0, -1))
      setRequest(target); setPage(result)
    } catch (error) {
      if (controller.signal.aborted) return
      if (onAccessLost && error instanceof ApiError && [403, 404].includes(error.status)) return onAccessLost(issueId)
      setError(error instanceof Error ? error.message : String(error))
    } finally { if (!controller.signal.aborted) setLoading(false) }
  })
  // The live reader publishes fresh cursors after confirming access and reading the newest page.
  useEffect(() => {
    if (reconnect.current && cursors && request) void load(request, 'refresh')
  }, [cursors, load, request])
  return <>
    {(next?.commentsCursor || next?.activitiesCursor || previous.length > 0) && <nav aria-label={t('Activity pagination')}>
      <button className="show-older-activity" disabled={loading || !next?.commentsCursor && !next?.activitiesCursor} onClick={() => void load({ commentsCursor: next?.commentsCursor, activitiesCursor: next?.activitiesCursor }, 'older')}><ChevronUp size={12}/>{t('Older activity')}</button>
      {previous.length > 0 && <button className="show-older-activity" disabled={loading} onClick={() => void load(previous[previous.length - 1], 'newer')}><ChevronDown size={12}/>{t('Newer activity')}</button>}
    </nav>}
    {loading && onAccessLost && <div className="issue-history-state" role="status">{t('Loading activity...')}</div>}
    {error && <p role="alert">{error}</p>}
    <ActivityTimeline {...props} onEdit={edit} onDelete={remove} onReply={reply} onReaction={react} comments={page?.comments ?? props.comments} events={page?.activities ?? props.events}/>
  </>
}
