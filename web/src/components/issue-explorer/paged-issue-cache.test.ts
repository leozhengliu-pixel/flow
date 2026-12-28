import { describe, expect, it, vi } from 'vitest'
import { currentIssueDisplay, noteIssueReply } from './issue-explorer-model'
import { makeBootstrap, makeIssue } from '@/test/fixtures'
import { PagedIssueCache } from './paged-issue-cache'

describe('bounded issue page cache', () => {
  it('keeps equal summaries on a page refresh and accepts same-version directory edits', () => {
    const cache = new PagedIssueCache()
    const items = Array.from({ length: 100 }, (_, i) => makeIssue({ id: String(i), version: 1 }))
    const first = cache.put('a', 0, { items, hasMore: false })
    const incoming = structuredClone(items)
    incoming[0].labels[0] = { ...incoming[0].labels[0], name: 'Renamed' }
    const mounted = new Set(items.map(issue => issue.id))
    const next = cache.put('a', 0, { items: incoming, hasMore: false }, undefined, undefined, [], undefined, mounted)
    expect(next.items[0].labels[0].name).toBe('Renamed')
    expect(next.items.filter((issue, i) => issue !== first.items[i])).toHaveLength(1)
  })

  it('respects the directory snapshot of a new reply even for identical issue data', () => {
    const cache = new PagedIssueCache()
    const data = makeBootstrap()
    const reply = () => structuredClone(makeIssue())
    const first = reply()
    noteIssueReply(first, data)
    const previous = cache.put('a', 0, { items: [first], hasMore: false }).items[0]
    const renamed = { ...data, users: data.users.map(user => ({ ...user, displayName: 'Renamed' })) }
    expect(currentIssueDisplay(previous, renamed).creator.displayName).toBe('Renamed')
    const second = reply()
    noteIssueReply(second, renamed)
    const refreshed = cache.put('a', 0, { items: [second], hasMore: false }, undefined, undefined, [], undefined, new Set([second.id])).items[0]
    expect(currentIssueDisplay(refreshed, renamed).creator.displayName).toBe(second.creator.displayName)
  })

  it('retains subscribers when loading and updating a list row', () => {
    const cache = new PagedIssueCache()
    const row = makeIssue({ isSummary: true, version: 1, subscriberIds: ['viewer'] })
    cache.put('a', 0, { items: [row], hasMore: false })
    expect(cache.records()[0].subscriberIds).toEqual(['viewer'])
    cache.update({ ...row, version: 2, subscriberIds: ['teammate'] })
    expect(cache.records()[0].subscriberIds).toEqual(['teammate'])
  })

  it.each([[0, 0, 0], [40, 2000, 0], [40, 2000, 1]])('bounds page insertion with %i pages, %i details and %i overlaps', (pages, count, overlaps) => {
    const cache = new PagedIssueCache()
    const reads = { cached: 0, detail: 0, incoming: 0 }
    const watch = (issue: ReturnType<typeof makeIssue>, kind: keyof typeof reads) => {
      const id = issue.id
      Object.defineProperty(issue, 'id', { enumerable: true, get() { reads[kind]++; return id } })
      return issue
    }
    const details = Array.from({ length: count }, (_, i) => watch(makeIssue({ id: 'detail-' + i }), 'detail'))
    const page = (index: number) => Array.from({ length: 100 }, (_, i) => makeIssue({ id: index + '-' + i, version: 1 }))
    for (let i = 0; i < pages; i++) cache.put('a', i, { items: page(i), hasMore: true }, undefined, undefined, details)
    expect(cache.retainedEntities).toBe(pages * 100)
    for (let i = 0; i < pages; i++) for (const issue of cache.peek('a', i)!.items) watch(issue, 'cached')
    const items = page(pages)
    if (overlaps) items[0] = makeIssue({ id: '1-99', version: 2 })
    for (const issue of items) watch(issue, 'incoming')
    reads.detail = 0
    const stringify = vi.spyOn(JSON, 'stringify')
    let serializations: number
    try {
      cache.put('a', pages, { items, hasMore: false }, undefined, undefined, details)
      serializations = stringify.mock.calls.filter(([value]) => value?.items).length
    } finally { stringify.mockRestore() }
    console.info('page insertion', { pages, overlaps, ...reads, serializations })
    expect(serializations).toBe(1 + overlaps)
    expect(reads.incoming).toBeLessThanOrEqual(400)
    expect(reads.detail).toBe(0)
    expect(reads.cached).toBeLessThanOrEqual(100 + overlaps * 600)
    if (overlaps) expect(cache.peek('a', 1)!.items[99].version).toBe(2)
  })

  it('removes every cached copy and accepts a later return at the same cursor', () => {
    const cache = new PagedIssueCache()
    const moved = makeIssue({ id: 'moved' }), other = makeIssue({ id: 'other' })
    cache.put('a', 0, { items: [moved], hasMore: true, nextCursor: 'next' })
    cache.put('a', 1, { items: [other], related: [moved], hasMore: false }, 'next')
    cache.put('b', 0, { items: [moved, other], hasMore: false })
    const bytes = cache.retainedBytes
    expect(cache.remove([moved.id, moved.id])).toEqual(new Map([['a', 1], ['b', 1]]))
    expect(cache.records(true).map(row => row.id)).toEqual([other.id])
    expect(cache.contains(moved.id)).toBe(false)
    expect(cache.retainedBytes).toBeLessThan(bytes)
    expect(cache.pageAt('a', 0)).toBe(1)
    expect(cache.cursors.get(cache.key('a', 1))).toBe('next')
    cache.put('a', 1, { items: [moved, other], hasMore: false }, 'next')
    expect(cache.sequence('a', other.id)).toEqual([moved.id, other.id])
    expect(cache.contains(moved.id)).toBe(true)
  })

  it('tracks relatives through page replacement, eviction and clearing', () => {
    const cache = new PagedIssueCache(2)
    const parent = makeIssue({ id: 'parent', version: 1 })
    const child = makeIssue({ id: 'child' })
    const details = [{ ...parent, version: 3 }]
    const first = cache.put('a', 0, { items: [child], related: [parent], hasMore: false }, undefined, undefined, details)
    expect(first.related?.[0].version).toBe(3)
    expect(cache.contains(parent.id)).toBe(true)
    cache.put('b', 0, { items: [parent], hasMore: false })
    cache.put('a', 0, { items: [], hasMore: false })
    expect(cache.contains(child.id)).toBe(false)
    expect(cache.contains(parent.id)).toBe(true)
    cache.put('c', 0, { items: [child], hasMore: false })
    expect(cache.contains(parent.id)).toBe(false)
    cache.put('b', 0, { items: [parent], hasMore: false }, undefined, undefined, [{ ...parent, version: 4 }])
    expect(cache.peek('b', 0)?.items[0].version).toBe(4)
    cache.clear()
    expect(cache.contains(parent.id)).toBe(false)
    expect(cache.contains(child.id)).toBe(false)
    expect(cache.retainedBytes).toBe(0)
  })

  it('navigates in group page order rather than LRU access order and stops at evicted gaps', () => {
    const cache = new PagedIssueCache(4)
    for (const [group, page, id] of [['a',0,'one'],['a',1,'two'],['a',2,'three'],['b',0,'other']] as const) cache.put(group,page,{items:[makeIssue({id})],hasMore:false})
    cache.get('a',0)
    expect(cache.sequence('a','two')).toEqual(['one','two','three'])
    cache.put('b',1,{items:[makeIssue({id:'another'})],hasMore:false})
    expect(cache.sequence('a','three')).toEqual(['three'])
    expect(cache.sequence('a','one')).toEqual(['one'])
  })
  it('locates variable-sized pages and excludes document bodies from cached list rows', () => {
    const cache = new PagedIssueCache(40, 6000)
    cache.put('a', 0, { items: [makeIssue({ description: 'x'.repeat(100000) }), makeIssue({ id: 'second' })], hasMore: true, nextCursor: 'next' })
    cache.put('a', 1, { items: [makeIssue({ id: 'third' })], hasMore: false }, 'next')
    expect(cache.pageAt('a', 2)).toBe(1)
    expect(cache.start('a', 1)).toBe(2)
    expect(cache.get('a', 1)?.items[0].isSummary).toBe(true)
    expect(cache.get('a', 1)?.items[0].description).toBe('')
    expect(cache.retainedBytes).toBeLessThanOrEqual(6000)
  })
  it('retains at most forty pages after traversing one million entities', () => {
    const cache = new PagedIssueCache()
    const row = makeIssue({ isSummary: true })
    for (let page = 0; page < 10000; page++) {
      const rows = Array.from({ length: 100 }, (_, offset) => ({ ...row, id: `row-${page * 100 + offset}` }))
      cache.put('started', page, { items: rows, hasMore: true, nextCursor: `cursor-${page + 1}` }, page ? `cursor-${page}` : undefined)
    }
    expect(cache.retainedEntities).toBe(4000)
    expect(cache.contains('row-0')).toBe(false)
    expect(cache.contains('row-999999')).toBe(true)
    expect(cache.get('started', 0)).toBeUndefined()
    expect(cache.hasCursor('started', 0)).toBe(true)
    expect(cache.cursors.get(cache.key('started', 400))).toBe('cursor-400')
    expect(cache.get('started', 9999)?.items.length).toBe(100)
  }, 20000)

  it('accounts for a batch of edits without serializing the whole page for each row', () => {
    const cache = new PagedIssueCache()
    const items = Array.from({ length: 100 }, (_, i) => makeIssue({ id: String(i), version: 1 }))
    const page = cache.put('a', 0, { items, related: [items[0]], hasMore: true, nextCursor: 'next' })
    const other = cache.put('b', 0, { items: [items[1]], related: [items[2]], hasMore: false })
    const stringify = vi.spyOn(JSON, 'stringify')
    try {
      for (const issue of items.slice(0, 30)) cache.update({ ...issue, title: 'Edited ' + issue.id, version: 2 })
      expect(stringify.mock.calls.filter(([value]) => value?.items).length).toBe(0)
    } finally { stringify.mockRestore() }
    const bytes = [page, other].reduce((sum, block) => sum + JSON.stringify(block).length * 2 +
      (block.items.length + (block.related?.length ?? 0)) * 512, 0)
    expect(cache.retainedBytes).toBe(bytes)
    expect(other.related?.[0].title).toBe('Edited 2')
    expect(page.items[0].title).toBe('Edited 0')
    expect(page.related?.[0].title).toBe('Edited 0')
    cache.truncateAfter('a', -1)
    expect(cache.retainedBytes).toBe(JSON.stringify(other).length * 2 + 2 * 512)
  })

  it('keeps newer rows and relatives when an older page arrives, including across groups', () => {
    const cache = new PagedIssueCache()
    const items = [makeIssue({ id: 'child', version: 3 })]
    const related = [makeIssue({ id: 'parent', version: 4 })]
    cache.put('a', 0, { items, related, hasMore: false })
    for (const issue of [...items, ...related]) cache.update({ ...issue, version: 5, title: 'Latest' })
    for (const group of ['a', 'b']) {
      cache.put(group, 0, { items, related, hasMore: true, nextCursor: 'next' })
      const page = cache.peek(group, 0)!
      expect(page.items[0]).toMatchObject({ version: 5, title: 'Latest' })
      expect(page.related?.[0]).toMatchObject({ version: 5, title: 'Latest' })
      expect(page.nextCursor).toBe('next')
    }
    cache.put('b', 0, { items: [makeIssue({ id: 'child', version: 6 })], hasMore: false })
    expect(cache.peek('b', 0)?.items[0].version).toBe(6)
    expect(cache.get('a', 0)?.items[0].version).toBe(6)
    expect(cache.records().find(row => row.id === 'child')?.version).toBe(6)
    cache.put('c', 0, { items: [makeIssue({ id: 'parent', version: 7 })], hasMore: false })
    expect(cache.peek('a', 0)?.related?.[0].version).toBe(7)
  })

  it('keeps a newer page row and related issue when a bulk reply arrives late', () => {
    const cache = new PagedIssueCache()
    const newer = makeIssue({ version: 5 })
    cache.put('a', 0, { items: [newer], hasMore: false })
    cache.put('b', 0, { items: [], related: [newer], hasMore: false })
    cache.update(makeIssue({ version: 4 }))
    expect(cache.get('a', 0)?.items[0].version).toBe(5)
    expect(cache.get('b', 0)?.related?.[0].version).toBe(5)
  })

  it('updates only cached entities and retains bookmarks when evicting old pages', () => {
    const cache = new PagedIssueCache(2)
    cache.put('a', 0, { items: [makeIssue({ id: 'one' })], hasMore: true, nextCursor: 'next' })
    cache.put('b', 0, { items: [makeIssue({ id: 'two' })], hasMore: false })
    const before = cache.get('a', 0)!.items
    cache.update(makeIssue({ id: 'one', title: 'Updated' }))
    expect(cache.get('a', 0)!.items).not.toBe(before)
    expect(cache.get('a', 0)!.items[0].title).toBe('Updated')
    cache.put('a', 1, { items: [makeIssue({ id: 'three' })], hasMore: false }, 'next')
    expect(cache.get('b', 0)).toBeUndefined()
    expect(cache.retainedEntities).toBe(2)
  })
  it('forgets the pages after a resized one but keeps the cursor to the next page', () => {
    const cache = new PagedIssueCache()
    cache.put('a', 0, { items: [makeIssue({ id: 'a0' })], hasMore: true, nextCursor: 'c1' })
    cache.put('a', 1, { items: [makeIssue({ id: 'a1' })], hasMore: true, nextCursor: 'c2' }, 'c1')
    cache.put('a', 2, { items: [makeIssue({ id: 'a2' })], hasMore: false }, 'c2')
    cache.put('b', 0, { items: [makeIssue({ id: 'b0' })], hasMore: false })
    cache.truncateAfter('a', 0)
    expect(cache.pageKeys().map(key => JSON.parse(key))).toEqual([['a', 0], ['b', 0]])
    expect(cache.hasCursor('a', 1)).toBe(true)
    expect(cache.contains('a2')).toBe(false)
    expect(cache.hasCursor('a', 2)).toBe(false)
    expect(cache.start('a', 2)).toBe(0)
  })
  it('recognises an issue that already stands on an earlier page of the same group', () => {
    const cache = new PagedIssueCache()
    const moved = makeIssue({ id: 'moved' })
    cache.put('a', 1, { items: [moved], hasMore: false })
    cache.put('b', 0, { items: [moved], hasMore: false })
    expect(cache.repeated('a', 1, 'moved')).toBe(false)
    cache.put('a', 0, { items: [moved, makeIssue({ id: 'other' })], hasMore: true })
    expect(cache.repeated('a', 1, 'moved')).toBe(true)
    expect(cache.repeated('a', 0, 'moved')).toBe(false)
    expect(cache.repeated('b', 0, 'moved')).toBe(false)
  })
  it('drops everything cached for groups that disappeared', () => {
    const cache = new PagedIssueCache()
    cache.put('a', 0, { items: [makeIssue({ id: 'a0' })], hasMore: false })
    cache.put('b', 0, { items: [makeIssue({ id: 'b0' })], hasMore: false })
    cache.retainGroups(new Set(['b']))
    expect(cache.contains('a0')).toBe(false)
    expect(cache.records().map(issue => issue.id)).toEqual(['b0'])
    expect(cache.retainedEntities).toBe(1)
  })
})

it.each(['changed', 'terminal'])('invalidates later bookmarks on a %s cursor with unchanged length', mode => {
  const cache = new PagedIssueCache()
  const items = [makeIssue()]
  cache.put('a', 0, { items, hasMore: true, nextCursor: 'first' })
  cache.put('a', 1, { items, hasMore: true, nextCursor: 'second' }, 'first')
  cache.put('a', 2, { items, hasMore: false }, 'second')
  const hasMore = mode === 'changed'
  cache.put('a', 0, { items, hasMore, nextCursor: hasMore ? 'new' : undefined })
  expect(cache.peek('a', 1)).toBeUndefined()
  expect(cache.peek('a', 2)).toBeUndefined()
  expect(cache.hasCursor('a', 1)).toBe(hasMore)
  expect(cache.hasCursor('a', 2)).toBe(false)
  expect(cache.pageAt('a', 2)).toBe(1)
})
