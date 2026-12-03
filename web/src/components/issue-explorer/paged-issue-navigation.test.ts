import { expect, it, vi } from 'vitest'
import { listIssueRecords } from '@/lib/api'
import { issueNavigationPage, stepIssueNavigation } from '@/lib/paged-issue-navigation'
import { PagedIssueCache } from './paged-issue-cache'
import { openPagedIssueNavigation } from './paged-issue-navigation'
import type { Issue } from '@/types/flow'

vi.mock('@/lib/api', () => ({ listIssueRecords: vi.fn() }))

it('continues to an unloaded page and group and walks back into the preceding group', async () => {
  const issue = (id: string) => ({ id }) as Issue
  const cache = new PagedIssueCache()
  const first = issue('first')
  cache.put('backlog', 0, { items: [first], hasMore: true, nextCursor: 'p2' })
  vi.mocked(listIssueRecords).mockImplementation(async query => ({
    items: [issue(query?.groupValue === 'done' ? 'third' : 'second')], hasMore: false, total: -1,
  }))
  const cursor = openPagedIssueNavigation({
    issue: first, cache, group: 'backlog', workspaceKey: 'space', limit: 1,
    groups: [{ value: 'backlog', count: 2, loaded: 1 }, { value: 'done', count: 1, loaded: 0 }],
    queryFor: groupValue => ({ groupValue, direction: 'asc' }),
  })!
  const signal = new AbortController().signal
  const firstPage = issueNavigationPage(cursor, 'space', 'first')!
  expect(firstPage.total).toBe(3)
  expect(issueNavigationPage(cursor, 'other-space', 'first')).toBeUndefined()
  const second = (await stepIssueNavigation(firstPage, cursor, 'next', signal))!
  expect(second.id).toBe('second')
  expect(listIssueRecords).toHaveBeenLastCalledWith(expect.objectContaining({ groupValue: 'backlog', cursor: 'p2' }), signal, 'space')
  const third = (await stepIssueNavigation(issueNavigationPage(second.cursor, 'space', second.id)!, second.cursor, 'next', signal))!
  expect(third.id).toBe('third')
  const back = await stepIssueNavigation(issueNavigationPage(third.cursor, 'space', third.id)!, third.cursor, 'previous', signal)
  expect(back?.id).toBe('second')
  expect(listIssueRecords).toHaveBeenLastCalledWith(expect.objectContaining({ groupValue: 'backlog', direction: 'desc' }), signal, 'space')
})

it('keeps the position when reversing across short pages', async () => {
  const issue = (id: string) => ({ id }) as Issue
  const cache = new PagedIssueCache()
  const current = issue('g')
  cache.put('done', 0, { items: [current], hasMore: false })
  const pages = {
    tail: { ids: ['f'], next: 'middle' },
    middle: { ids: ['e', 'd'], next: 'head' },
    head: { ids: ['c', 'b', 'a'], next: undefined },
  }
  vi.mocked(listIssueRecords).mockImplementation(async query => {
    const page = pages[(query?.cursor ?? 'tail') as keyof typeof pages]
    return { items: page.ids.map(issue), nextCursor: page.next, hasMore: Boolean(page.next), total: -1 }
  })
  let cursor = openPagedIssueNavigation({
    issue: current, cache, group: 'done', workspaceKey: 'space', limit: 3,
    groups: [{ value: 'backlog', count: 6, loaded: 0 }, { value: 'done', count: 1, loaded: 1 }],
    queryFor: groupValue => ({ groupValue, direction: 'asc' }),
  })!
  let page = issueNavigationPage(cursor, 'space', 'g')!
  const signal = new AbortController().signal
  for (const id of ['f', 'e', 'd', 'c']) {
    const previous = (await stepIssueNavigation(page, cursor, 'previous', signal))!
    expect(previous.id).toBe(id)
    cursor = previous.cursor
    page = issueNavigationPage(cursor, 'space', id)!
  }
  const next = (await stepIssueNavigation(page, cursor, 'next', signal))!
  expect(next.id).toBe('d')
  expect(issueNavigationPage(next.cursor, 'space', 'd')!.start + next.cursor.index).toBe(3)
})
