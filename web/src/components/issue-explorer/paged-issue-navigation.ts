import { listIssueRecords, type IssueQueryInput } from '@/lib/api'
import { keepIssueNavigationPage, type IssueNavigationPage } from '@/lib/paged-issue-navigation'
import type { Issue } from '@/types/flow'
import { nestedIssuePage, type IssuePageBlock, type PagedIssueCache } from './paged-issue-cache'

/** Carries the visible group order with an open issue and loads a neighbor page on demand. */
export function openPagedIssueNavigation({ issue, group, groups, cache, workspaceKey, queryFor, limit }: {
  issue: Issue
  group: string
  groups: { value: string; count: number; loaded: number }[]
  cache: PagedIssueCache
  workspaceKey: string
  queryFor: (group: string) => IssueQueryInput
  limit: number
}) {
  const groupIndex = groups.findIndex(item => item.value === group)
  if (groupIndex < 0) return
  const entry = cache.pageKeys().map(key => JSON.parse(key) as [string, number]).find(([value, index]) => value === group && cache.peek(value, index)?.items.some(item => item.id === issue.id))
  if (!entry) return
  const block = cache.peek(...entry)!
  const totals = groups.map(group => Math.max(group.count, group.loaded))
  const total = totals.reduce((sum, count) => sum + count, 0)
  const reverseCursors = new Map<string, string | undefined>()
  const reverseOffsets = new Map<string, number>()

  async function read(groupIndex: number, pageIndex: number, reverse: boolean, signal: AbortSignal) {
    const group = groups[groupIndex].value
    const key = cache.key(group, pageIndex)
    const bookmarks = reverse ? reverseCursors : cache.cursors
    const cached = !reverse && cache.peek(group, pageIndex)
    if (cached) return frame(groupIndex, pageIndex, cached, false, cache.start(group, pageIndex))
    const query = queryFor(group)
    const direction = reverse ? (query.direction === 'desc' ? 'asc' : 'desc') : query.direction
    const page = await listIssueRecords({ ...query, cursor: bookmarks.get(key), direction, limit, includeTotal: false }, signal, workspaceKey)
    if (signal.aborted || !page.items.length) return
    if (reverse) {
      // The reverse query reverses both the root order and child order. Build
      // the original preorder before returning the last row of this page.
      const reversed = { ...page, items: [...page.items].reverse(), descendants: page.descendants?.slice().reverse() }
      const projected = query.nested ? nestedIssuePage(reversed) : reversed
      const distance = reverseOffsets.get(key) ?? 0
      if (page.nextCursor) {
        const nextKey = cache.key(group, pageIndex + 1)
        reverseCursors.set(nextKey, page.nextCursor)
        reverseOffsets.set(nextKey, distance + projected.items.length)
      }
      return frame(groupIndex, pageIndex, projected, true, distance)
    }
    const projected = query.nested ? nestedIssuePage(page) : page
    cache.put(group, pageIndex, projected, bookmarks.get(key))
    return frame(groupIndex, pageIndex, projected, false, cache.start(group, pageIndex))
  }

  function frame(groupIndex: number, pageIndex: number, page: IssuePageBlock, reverse: boolean, distance: number): IssueNavigationPage {
    const rowCount = totals[groupIndex]
    const groupStart = totals.slice(0, groupIndex).reduce((sum, count) => sum + count, 0)
    const earlierGroup = groupIndex > 0 ? (signal: AbortSignal) => read(groupIndex - 1, 0, true, signal) : undefined
    const laterGroup = groupIndex + 1 < groups.length ? (signal: AbortSignal) => read(groupIndex + 1, 0, false, signal) : undefined
    return {
      ids: page.items.map(item => item.id), workspaceKey,
      start: groupStart + (reverse ? Math.max(0, rowCount - distance - page.items.length) : distance), total,
      previous: reverse
        ? page.hasMore ? signal => read(groupIndex, pageIndex + 1, true, signal) : earlierGroup
        : pageIndex > 0 ? signal => read(groupIndex, pageIndex - 1, false, signal) : earlierGroup,
      next: reverse
        ? pageIndex > 0 ? signal => read(groupIndex, pageIndex - 1, true, signal) : laterGroup
        : page.hasMore ? signal => read(groupIndex, pageIndex + 1, false, signal) : laterGroup,
    }
  }

  const current = frame(groupIndex, entry[1], block, false, cache.start(...entry))
  return keepIssueNavigationPage(current, current.ids.indexOf(issue.id))
}
