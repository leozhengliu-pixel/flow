import { sameIssueReply } from './issue-explorer-model'
import { issueIndex } from './issue-index'
import type { Issue } from '@/types/flow'
import { boundedIssueSequence } from '@/lib/navigation-context'
import { nestIssueRows, nestedLinesByIssue } from './issue-grouping'

export type IssuePageBlock = { items: Issue[]; related?: Issue[]; nextCursor?: string; hasMore: boolean }

export function issuePageHierarchy(page: IssuePageBlock) {
  if (!page.related?.length) return page.items
  const cached = pageHierarchy.get(page)
  if (cached?.items === page.items && cached.related === page.related) return cached.issues
  const issues = [...page.items, ...page.related]
  pageHierarchy.set(page, { items: page.items, related: page.related, issues })
  return issues
}

const pageHierarchy = new WeakMap<IssuePageBlock, { items: Issue[]; related: Issue[]; issues: Issue[] }>()

function blockBytes(page: IssuePageBlock) {
  return JSON.stringify(page).length * 2 + (page.items.length + (page.related?.length ?? 0)) * 512
}

export function offsetIndex(starts: number[], index: number) {
  let lo = 0, hi = starts.length - 1
  while (lo < hi) { const middle = Math.ceil((lo + hi) / 2); if (starts[middle] <= index) lo = middle; else hi = middle - 1 }
  return lo
}

// Keep entity payloads bounded; page cursors are small navigation bookmarks.
export class PagedIssueCache {
  private pages = new Map<string, IssuePageBlock>()
  private owners = new Map<string, Set<string>>()
  private sizes = new Map<string, number>()
  private bytes = 0
  private starts = new Map<string, number[]>()
  readonly cursors = new Map<string, string | undefined>()
  readonly capacity: number
  readonly maxBytes: number
  readonly signature: string
  constructor(capacity = 40, maxBytes = 16 * 1024 * 1024, signature = '') {
    this.capacity = capacity
    this.maxBytes = maxBytes
    this.signature = signature
  }
  key(group: string, page: number) { return JSON.stringify([group, page]) }
  readKey(group: string, page: number) { return JSON.stringify([group, page, this.cursors.get(this.key(group, page))]) }
  clear() { this.pages.clear(); this.owners.clear(); this.sizes.clear(); this.starts.clear(); this.cursors.clear(); this.bytes = 0 }
  contains(id: string) { return this.owners.has(id) }
  remove(ids: string[]) {
    const keys = new Set(ids.flatMap(id => [...this.owners.get(id) ?? []]))
    const removed = new Map<string, number>()
    for (const id of ids) this.owners.delete(id)
    const keep = (issue: Issue) => this.owners.has(issue.id)
    for (const key of keys) {
      const page = this.pages.get(key)!
      const before = page.items.length
      page.items = page.items.filter(keep)
      page.related = page.related?.filter(keep)
      const size = blockBytes(page)
      this.bytes += size - this.sizes.get(key)!
      this.sizes.set(key, size)
      const [group, index] = JSON.parse(key) as [string, number]
      const delta = before - page.items.length, starts = this.starts.get(group)!
      for (let i = index + 1; i < starts.length; i++) starts[i] -= delta
      removed.set(group, (removed.get(group) ?? 0) + delta)
    }
    return removed
  }
  private drop(key: string) {
    const block = this.pages.get(key)
    if (!block) return
    for (const { id } of issuePageHierarchy(block)) {
      const owners = this.owners.get(id)
      owners?.delete(key)
      if (!owners?.size) this.owners.delete(id)
    }
    this.bytes -= this.sizes.get(key) ?? 0
    this.sizes.delete(key)
    this.pages.delete(key)
  }
  start(group: string, page: number) { return this.starts.get(group)?.[page] ?? 0 }
  pageAt(group: string, index: number) { return offsetIndex(this.starts.get(group) ?? [0], index) }
  /** An issue that moved between two reads can stand on an earlier page of its group too. */
  repeated(group: string, page: number, id: string) {
    const owners = this.owners.get(id)
    if (!owners || owners.size < 2) return false
    for (const key of owners) {
      const [other, index] = JSON.parse(key) as [string, number]
      if (other === group && index < page && this.pages.get(key)!.items.some(issue => issue.id === id)) return true
    }
    return false
  }
  get(group: string, page: number) {
    const key = this.key(group, page), value = this.pages.get(key)
    if (value) { this.pages.delete(key); this.pages.set(key, value) }
    return value
  }
  /** A cached page without marking it as recently used. */
  peek(group: string, page: number) { return this.pages.get(this.key(group, page)) }
  put(group: string, page: number, value: IssuePageBlock, cursor?: string, removed?: ReadonlySet<string>, details: readonly Issue[] = [], staleKeys?: Set<string>, mountedIds?: ReadonlySet<string>) {
    if (removed?.size) {
      const keep = (issue: Issue) => !removed.has(issue.id)
      value = { ...value, items: value.items.filter(keep), related: value.related?.filter(keep) }
    }
    const key = this.key(group, page)
    const starts = this.starts.get(group) ?? [0]
    const next = this.key(group, page + 1)
    const end = starts[page] + value.items.length
    const resized = starts[page + 1] !== end
    starts[page + 1] = end
    this.starts.set(group, starts)
    const latest = new Map<string, Issue>()
    const affected = new Set<string>()
    const byId = details.length ? issueIndex(details) : undefined
    for (const issue of issuePageHierarchy(value)) {
      const id = issue.id
      const known = latest.get(id) ?? byId?.get(id)
      latest.set(id, known && (known.version ?? 0) > (issue.version ?? 0) ? known : issue)
      for (const owner of this.owners.get(id) ?? []) affected.add(owner)
    }
    for (const owner of affected) {
      for (const cached of issuePageHierarchy(this.pages.get(owner)!)) {
        const incoming = latest.get(cached.id)
        if (incoming && (cached.version ?? 0) > (incoming.version ?? 0)) latest.set(cached.id, cached)
      }
    }
    const row = (issue: Issue) => listIssue(latest.get(issue.id) ?? issue)
    const older = (issue: Issue) => (latest.get(issue.id)?.version ?? 0) > (issue.version ?? 0)
    const refresh = (issue: Issue) => {
      if (!older(issue)) return issue
      const next = row(issue)
      return { ...next, myActivityAt: next.myActivityAt ?? issue.myActivityAt }
    }
    for (const id of affected) {
      const block = this.pages.get(id)!
      if (id === key || !issuePageHierarchy(block).some(older)) continue
      block.items = block.items.map(refresh)
      block.related = block.related?.map(refresh)
      const size = blockBytes(block)
      this.bytes += size - (this.sizes.get(id) ?? 0)
      this.sizes.set(id, size)
    }
    // Only mounted rows can skip a render. Keep the incoming order and all related records.
    const previous = mountedIds?.size ? this.pages.get(key)?.items : undefined
    const items = value.items.map((issue, index) => {
      const next = row(issue)
      const old = previous?.[index]
      return old && mountedIds?.has(issue.id) && sameIssueReply(old, next) ? old : next
    })
    value = { ...value, items, related: value.related?.map(row) }
    const size = blockBytes(value)
    this.drop(key)
    this.sizes.set(key, size); this.bytes += size
    this.pages.set(key, value)
    for (const id of latest.keys()) {
      let owners = this.owners.get(id)
      if (!owners) this.owners.set(id, owners = new Set())
      owners.add(key)
    }
    this.cursors.set(key, cursor)
    if (this.cursors.has(next)) {
      const moved = this.cursors.get(next) !== value.nextCursor
      // Readers without revalidation probes cannot refresh an old page in place.
      if (resized || !value.hasMore || (moved && !staleKeys)) this.truncateAfter(group, page)
      else if (moved && this.pages.has(next)) staleKeys?.add(next)
    }
    if (value.hasMore) this.cursors.set(next, value.nextCursor)
    else this.cursors.delete(next)
    while (this.pages.size > this.capacity || this.bytes > this.maxBytes && this.pages.size > 1) {
      this.drop(this.pages.keys().next().value!)
    }
    return value
  }
  pageKeys() { return [...this.pages.keys()] }
  /** Forgets the pages after `page` of a group: their offsets or cursors have changed. The cursor to the next page stays. */
  truncateAfter(group: string, page: number) {
    for (const key of [...this.pages.keys()]) {
      const [owner, index] = JSON.parse(key) as [string, number]
      if (owner !== group || index <= page) continue
      this.drop(key)
    }
    for (const key of [...this.cursors.keys()]) {
      const [owner, index] = JSON.parse(key) as [string, number]
      if (owner === group && index > page + 1) this.cursors.delete(key)
    }
    const starts = this.starts.get(group)
    if (starts) starts.length = Math.min(starts.length, page + 2)
  }
  /** Drops everything cached for groups that no longer exist. */
  retainGroups(groups: ReadonlySet<string>) {
    for (const key of [...this.pages.keys()]) {
      if (groups.has((JSON.parse(key) as [string, number])[0])) continue
      this.drop(key)
    }
    for (const key of [...this.cursors.keys()]) if (!groups.has((JSON.parse(key) as [string, number])[0])) this.cursors.delete(key)
    for (const group of [...this.starts.keys()]) if (!groups.has(group)) this.starts.delete(group)
  }
  hasCursor(group: string, page: number) { return page === 0 || this.cursors.has(this.key(group, page)) }
  update(issue: Issue): Issue | undefined {
    issue = listIssue(issue)
    let previous: Issue | undefined
    const owners = this.owners.get(issue.id)
    if (!owners) return
    for (const [key, page] of this.pages) {
      if (!owners.has(key)) continue
      const index = page.items.findIndex(item => item.id === issue.id)
      const relativeIndex = page.related?.findIndex(item => item.id === issue.id) ?? -1
      // Replacing a row leaves the array length and page metadata unchanged.
      let delta = 0
      const replace = (before: Issue, after: Issue) => {
        delta += (JSON.stringify(after).length - JSON.stringify(before).length) * 2
        return after
      }
      if (index >= 0 && (!issue.version || (page.items[index].version ?? 0) <= issue.version)) {
        previous = page.items[index]
        page.items = page.items.map((item, i) => i === index ? replace(item, { ...issue, myActivityAt: issue.myActivityAt ?? item.myActivityAt }) : item)
      }
      if (relativeIndex >= 0 && page.related && (!issue.version || (page.related[relativeIndex].version ?? 0) <= issue.version)) {
        previous ??= page.related[relativeIndex]
        page.related = page.related.map((item, i) => i === relativeIndex ? replace(item, issue) : item)
      }
      this.sizes.set(key, this.sizes.get(key)! + delta)
      this.bytes += delta
    }
    while (this.bytes > this.maxBytes && this.pages.size > 1) this.drop(this.pages.keys().next().value!)
    return previous
  }
  get retainedEntities() { return [...this.pages.values()].reduce((sum, page) => sum + page.items.length, 0) }
  get retainedBytes() { return this.bytes }
  records(includeRelated = false) { return [...new Map([...this.pages.values()].flatMap(page => includeRelated ? issuePageHierarchy(page) : page.items).map(issue => [issue.id, issue])).values()] }
  sequence(group: string, selected: string) {
    const pages = [...this.pages.entries()].map(([key, block]) => ({ key: JSON.parse(key) as [string, number], block })).filter(page => page.key[0] === group).sort((a, b) => a.key[1] - b.key[1])
    const index = pages.findIndex(page => page.block.items.some(issue => issue.id === selected))
    if (index < 0) return [selected]
    let start = index, end = index
    while (start > 0 && pages[start - 1].key[1] + 1 === pages[start].key[1]) start--
    while (end + 1 < pages.length && pages[end].key[1] + 1 === pages[end + 1].key[1]) end++
    return boundedIssueSequence(pages.slice(start, end + 1).flatMap(page => page.block.items.map(issue => issue.id)), selected)
  }
}

/**
 * A nested query's page as list rows: each top-level item followed by its sub-issues (`descendants`, all levels),
 * parent before children in the page's order. Every page holds whole subtrees, so pages stay independent.
 */
export function nestedIssuePage<T extends { items: Issue[]; descendants?: Issue[] }>(page: T): T {
  if (!page.descendants?.length) return page
  const seen = new Set<string>()
  const rows = [...page.items, ...page.descendants].filter(issue => !seen.has(issue.id) && Boolean(seen.add(issue.id)))
  return { ...page, items: nestIssueRows(rows).rows, descendants: undefined }
}

const pageLines = new WeakMap<readonly Issue[], Map<string, readonly boolean[]>>()
/** The nesting guides of a nested page's rows (see `nestedIssuePage`). */
export function nestedPageLines(items: readonly Issue[]) {
  let lines = pageLines.get(items)
  if (!lines) { lines = nestedLinesByIssue(items); pageLines.set(items, lines) }
  return lines
}

function listIssue(issue: Issue): Issue {
  return { ...issue, isSummary: true, description: '', descriptionState: undefined, documentContent: undefined, reactions: {}, subscriberIds: [] }
}
