import { listProjectRecords, type ProjectQueryInput, type ProjectQueryPage } from '@/lib/api'
import { ApiError } from '@/lib/api-client'
import { cacheStringBytes } from '@/lib/realtime-cache-limits'
import type { Project } from '@/types/flow'
import { releaseQueryWindowBytes, retainQueryWindowBytes } from '@/lib/query-window-budget'
import type { ServerWindowQuery } from '@/lib/query-window-api'

export const PROJECT_WINDOW_MAX_BYTES = 8 * 1024 * 1024
export const PROJECT_WINDOW_PAGE_SIZE = 100

export type ProjectWindowQuery = Omit<ProjectQueryInput, 'cursor' | 'limit' | 'includeTotal'> & { window?: ServerWindowQuery }
export type ProjectWindowPage = ProjectQueryPage & { index: number; offset: number; completeness: 'partial' | 'complete' }
type ReadPage = (query: ProjectQueryInput & { window?: ServerWindowQuery }, signal: AbortSignal, workspace: string, opening: boolean) => Promise<ProjectQueryPage>
type Lifecycle = { commit: (page: ProjectQueryPage) => void; evict: (page: ProjectQueryPage) => void }

/** Page bodies are evictable; the much smaller cursor trail keeps backward navigation possible. */
export class ProjectQueryWindow {
  private controller = new AbortController()
  private pages = new Map<number, ProjectWindowPage>()
  private cursors = new Map<number, string | undefined>([[0, undefined]])
  private offsets = new Map<number, number>([[0, 0]])
  private queryKey = ''
  private selectionKey = ''
  private clock?: { now: string; localMonth: string }
  private generation = 0
  private closed = false
  private refreshing = false
  private bytes = 0
  private selected = new Map<string, Pick<Project, 'id' | 'name'>>()
  readonly workspace: string
  private readonly readPage: ReadPage
  private readonly maxBytes: number
  private readonly lifecycle?: Lifecycle

  constructor(workspace: string, readPage: ReadPage = listProjectRecords, maxBytes = PROJECT_WINDOW_MAX_BYTES, lifecycle?: Lifecycle) {
    this.workspace = workspace
    this.readPage = readPage
    this.maxBytes = maxBytes
    this.lifecycle = lifecycle
  }

  get retainedBytes() { return this.bytes + cacheStringBytes(JSON.stringify([...this.cursors])) + cacheStringBytes(JSON.stringify([...this.offsets])) + this.cursors.size * 128 + cacheStringBytes(JSON.stringify([...this.selected])) + this.selected.size * 64 }
  get retainedProjects() { return [...this.pages.values()].reduce((sum, page) => sum + page.items.length, 0) }
  get selectedProjects() { return [...this.selected.values()] }

  cancel() { this.controller.abort(); this.generation++ }

  select(ids: string[], projects: Pick<Project, 'id' | 'name'>[]) {
    const wanted = new Set(ids)
    const selected = new Map([...this.selected].filter(([id]) => wanted.has(id)))
    for (const project of projects) if (wanted.has(project.id)) selected.set(project.id, { id: project.id, name: project.name })
    // Selection is IDs and labels only, never an implicit full-directory model.
    if (cacheStringBytes(JSON.stringify([...selected])) + selected.size * 64 > this.maxBytes / 2) throw new Error('Project selection exceeds its byte budget')
    const previous = this.selected
    this.selected = selected
    if (!this.retain()) { this.selected = previous; throw new Error('Project selection exceeds the shared directory budget') }
  }

  async read(query: ProjectWindowQuery, index = 0, target = index, opening = false): Promise<ProjectWindowPage> {
    if (this.closed) throw new DOMException('Window disposed', 'AbortError')
    const key = JSON.stringify(query)
    const selectionKey = JSON.stringify([query.q, query.teamId, query.archived, query.filter])
    if (selectionKey !== this.selectionKey) { this.selected.clear(); this.selectionKey = selectionKey }
    if (key !== this.queryKey) {
      this.invalidate()
      this.queryKey = key
    }
    if (!this.cursors.has(index)) throw new Error('Unknown project page')
    this.cancel()
    const cached = !this.refreshing && this.pages.get(index)
    if (cached) {
      this.pages.delete(index); this.pages.set(index, cached)
      return cached
    }
    const controller = this.controller = new AbortController()
    const generation = ++this.generation
    if (!this.clock) { const now = new Date(); this.clock = { now: now.toISOString(), localMonth: `${now.getFullYear()}-${String(now.getMonth() + 1).padStart(2, '0')}` } }
    const request = { ...query, ...(query.window ? { window: { ...this.clock, ...query.window } } : {}), cursor: this.cursors.get(index), limit: PROJECT_WINDOW_PAGE_SIZE, includeTotal: true }
    const page = await this.readPage(request, controller.signal, this.workspace, opening)
    if (this.closed || controller.signal.aborted || generation !== this.generation) throw new DOMException('Window superseded', 'AbortError')
    if (!Array.isArray(page.items) || page.items.length > PROJECT_WINDOW_PAGE_SIZE || !Number.isSafeInteger(page.total) || page.total < 0 || typeof page.hasMore !== 'boolean' || page.hasMore && (!page.nextCursor || page.nextCursor === this.cursors.get(index))) throw new ApiError('Project directory does not support query windows', 501)
    const result: ProjectWindowPage = { ...page, index, offset: this.offsets.get(index)!, completeness: page.hasMore ? 'partial' : 'complete' }
    const size = cacheStringBytes(JSON.stringify(result))
    if (size > this.maxBytes / 2 || new TextEncoder().encode(JSON.stringify(page)).byteLength > 256 * 1024) throw new ApiError('Project page exceeds its byte budget', 501)
    if (page.hasMore) { this.cursors.set(index + 1, page.nextCursor); this.offsets.set(index + 1, result.offset + page.items.length) }
    else for (const cursor of this.cursors.keys()) if (cursor > index) { this.cursors.delete(cursor); this.offsets.delete(cursor) }
    // Cursor recovery may cross several pages before reaching the one on screen.
    if (index < target && page.hasMore) {
      if (this.retainedBytes > this.maxBytes || !this.retain()) { this.invalidate(); throw new ApiError('Project window exceeds its byte budget', 501) }
      return result
    }
    const replaced = this.refreshing ? [...this.pages.values()] : []
    if (this.refreshing) {
      this.pages.clear()
      this.bytes = 0
      this.refreshing = false
    }
    this.pages.set(index, result)
    this.bytes += size
    while (this.pages.size > 4 || this.bytes > this.maxBytes / 2) {
      const oldest = this.pages.keys().next().value!
      const evicted = this.pages.get(oldest)!
      this.bytes -= cacheStringBytes(JSON.stringify(evicted))
      this.pages.delete(oldest)
      replaced.push(evicted)
    }
    try {
      if (this.retainedBytes > this.maxBytes || !this.retain()) {
        this.pages.delete(index)
        this.invalidate()
        throw new ApiError('Project window exceeds its byte budget', 501)
      }
      this.lifecycle?.commit(page)
    } finally {
      for (const previous of replaced) this.lifecycle?.evict(previous)
    }
    return result
  }

  async readThrough(query: ProjectWindowQuery, index: number, signal: AbortSignal, opening = false): Promise<ProjectWindowPage> {
    let start = index
    while (start > 0 && !this.cursors.has(start)) start--
    for (let next = start; ; next++) {
      signal.throwIfAborted()
      const page = await this.read(query, next, index, opening)
      if (next === index || !page.hasMore) return page
    }
  }

  refresh() {
    this.cancel()
    // Bypass cached pages but keep their records pinned until commit.
    this.refreshing = true
  }

  restartCursors() {
    this.refresh()
    this.clock = undefined
    this.cursors = new Map([[0, undefined]])
    this.offsets = new Map([[0, 0]])
    this.retain()
  }

  invalidate() {
    for (const page of this.pages.values()) this.lifecycle?.evict(page)
    this.pages.clear()
    this.bytes = 0
    this.restartCursors()
  }

  private retain() {
    if (!this.pages.size && !this.selected.size && this.cursors.size === 1) { releaseQueryWindowBytes(this); return true }
    return retainQueryWindowBytes(this, this.retainedBytes)
  }

  dispose() { this.invalidate(); this.selected.clear(); releaseQueryWindowBytes(this); this.closed = true }
}
