import { useCallback, useEffect, useRef, useState } from 'react'
import { COMMENT_ACTION_RESOLVED, COMMENT_ACTIONS_CHANGED, listCommentActions, refreshCommentActionsOnReconnect, resolveCommentAction, type CommentAction } from '@/lib/comment-actions'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { accessReadWindow } from '@/lib/inbox-unread'
import type { Comment } from '@/types/flow'
import { currentWorkspaceKey } from '@/lib/api-client'

export function useCommentActions(issueId: string | undefined, comments: Comment[], viewerId: string) {
  const scope = `${currentWorkspaceKey()}:${viewerId}:${issueId ?? ''}`
  const [actions, setActions] = useState<CommentAction[]>([])
  const [loadedScope, setLoadedScope] = useState('')
  const [busy, setBusy] = useState<Set<string>>(new Set())
  const [error, setError] = useState<string>()
  const pending = useRef(new Set<string>())
  const revision = useRef(0)
  const update = useRef<(rows: Comment[]) => void>(undefined)
  useEffect(() => {
    const edits = accessReadWindow(910, { quiet: 1100, maximum: 2500 }), listeners = new AbortController()
    let previous: Comment[] = []
    let active: AbortController | undefined
    let missed = false
    let watching: AbortController | undefined
    const resume = () => {
      if (active) return
      if (!missed) { watching?.abort(); watching = undefined; return }
      if (document.visibilityState === 'visible') return void load()
      if (watching || !issueId) return
      watching = new AbortController()
      window.addEventListener(ISSUE_QUERY_INVALIDATED, event => refreshCommentActionsOnReconnect(event), watching)
      document.addEventListener('visibilitychange', resume, watching)
    }
    const load = async (remote = false) => {
      if (remote && (active || document.visibilityState === 'hidden')) { missed = true; return resume() }
      missed = false
      if (!remote) edits.cancel()
      active?.abort()
      if (!issueId || !previous.length) { active = undefined; return resume() }
      const controller = new AbortController()
      active = controller
      const version = ++revision.current
      try {
        const next = await listCommentActions(issueId, controller.signal)
        if (!controller.signal.aborted) {
          setLoadedScope(scope)
          setActions(current => next.map(item => pending.current.has(item.id) || version !== revision.current && item.status === 'pending'
            ? current.find(action => action.id === item.id) ?? item : item))
        }
      } catch (error) {
        if (!controller.signal.aborted && document.visibilityState === 'hidden' && error instanceof DOMException && error.name === 'AbortError') missed = true
        if (!controller.signal.aborted && version === revision.current) {
          setLoadedScope(scope)
          setActions([])
        }
      }
      if (!controller.signal.aborted) { active = undefined; resume() }
    }
    update.current = rows => {
      const before = previous; previous = rows
      const intact = before.length <= rows.length && before.every((c, i) => c.id === rows[i].id && c.version === rows[i].version)
      if (intact && before.length === rows.length) return
      if (!intact || !before.length || rows.slice(before.length).some(c => !c.user.id || c.user.id === viewerId)) return void load()
      edits.changed(() => void load(true), document.visibilityState === 'hidden')
    }
    const changed = (event: Event) => { const id = (event as CustomEvent<string | null | undefined>).detail; if (id === undefined || id === null || id === issueId) void load() }
    window.addEventListener(COMMENT_ACTIONS_CHANGED, changed, listeners)
    return () => { active?.abort(); watching?.abort(); edits.cancel(); listeners.abort() }
  }, [issueId, viewerId, scope])
  useEffect(() => { update.current?.(comments) }, [comments, scope])
  const resolve = useCallback(async (action: CommentAction, status: 'accepted' | 'dismissed') => {
    if (!issueId || pending.current.has(action.id)) return
    const workspaceKey = currentWorkspaceKey()
    pending.current.add(action.id)
    revision.current++
    setBusy(new Set(pending.current))
    setError(undefined)
    setActions(current => current.map(item => item.id === action.id ? { ...item, status } : item))
    try {
      const result = await resolveCommentAction(issueId, action.id, status)
      revision.current++
      setActions(current => current.map(item => item.id === action.id ? result.suggestion : item))
      window.dispatchEvent(new CustomEvent(COMMENT_ACTION_RESOLVED, { detail: { issue: result.issue, workspaceKey, viewerId } }))
      if (currentWorkspaceKey() === workspaceKey) window.dispatchEvent(new CustomEvent('flow-issue-history-changed', { detail: issueId }))
    } catch {
      setActions(current => current.some(item => item.id === action.id) ? current.map(item => item.id === action.id ? action : item) : [...current, action])
      setError(action.id)
      window.dispatchEvent(new CustomEvent(COMMENT_ACTIONS_CHANGED, { detail: issueId }))
    } finally {
      pending.current.delete(action.id)
      setBusy(new Set(pending.current))
    }
  }, [issueId, viewerId])
  return { actions: loadedScope === scope ? actions.filter(action => action.issueId === issueId) : [], busy, error, resolve }
}

