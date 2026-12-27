import { describe, expect, it } from 'vitest'
import { makeIssue } from '@/test/fixtures'
import { PagedIssueCache } from './paged-issue-cache'

describe('bounded issue page cache', () => {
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
    const rows = Array.from({ length: 100 }, (_, offset) => makeIssue({ id: `row-${offset}`, isSummary: true }))
    for (let page = 0; page < 10000; page++) {
      cache.put('started', page, { items: rows, hasMore: true, nextCursor: `cursor-${page + 1}` }, page ? `cursor-${page}` : undefined)
    }
    expect(cache.retainedEntities).toBe(4000)
    expect(cache.get('started', 0)).toBeUndefined()
    expect(cache.hasCursor('started', 0)).toBe(true)
    expect(cache.cursors.get(cache.key('started', 400))).toBe('cursor-400')
    expect(cache.get('started', 9999)?.items.length).toBe(100)
  }, 20000)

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
    expect(cache.hasCursor('a', 2)).toBe(false)
    expect(cache.start('a', 2)).toBe(0)
  })
  it('drops everything cached for groups that disappeared', () => {
    const cache = new PagedIssueCache()
    cache.put('a', 0, { items: [makeIssue({ id: 'a0' })], hasMore: false })
    cache.put('b', 0, { items: [makeIssue({ id: 'b0' })], hasMore: false })
    cache.retainGroups(new Set(['b']))
    expect(cache.records().map(issue => issue.id)).toEqual(['b0'])
    expect(cache.retainedEntities).toBe(1)
  })
})
