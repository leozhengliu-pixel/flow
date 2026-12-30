import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, renderHook } from '@testing-library/react'
import { useWorkspaceRealtime } from '@/hooks/use-workspace-realtime'
import { useScopedIssueRecords } from '@/hooks/use-scoped-issue-records'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { makeBootstrap } from '@/test/fixtures'
import { APPLIED_CURSOR_SCHEMA } from './realtime-cache-limits'
import { QUERY_WINDOW_STREAM_SCHEMA, SYNC_V2_STREAM_SCHEMA } from './sync-wire'
import * as store from './local-store-db'
import { queueDurableIssueEdit } from './local-store-outbox'
import { localStoreOwnerName } from './local-store-notice'
import { connectSharedRealtime as connectPrevious } from '@/test/previous-realtime/shared-realtime'
import { SyncClient } from './sync-client'
import { fetchBootstrap } from './api'
import { inboxUnread } from './inbox-unread'
import {
  connectSharedRealtime,
  realtimeChannelName,
  SHARED_REPLAY_WINDOW_MS,
  STALE_STREAM_MS,
  type ChannelLike,
  type LocksLike,
  type RealtimeMessage,
  type SharedRealtimeEnv,
  type StreamLike,
} from './shared-realtime'

class FakeStream implements StreamLike {
  static all: FakeStream[] = []
  onopen: StreamLike['onopen'] = null
  onerror: StreamLike['onerror'] = null
  onmessage: StreamLike['onmessage'] = null
  closed = false
  readonly url: string
  constructor(url: string) { this.url = url; FakeStream.all.push(this) }
  private keepaliveListener?: () => void
  close() { this.closed = true }
  addEventListener(type: 'keepalive', listener: () => void) { if (type === 'keepalive') this.keepaliveListener = listener }
  sendKeepalive() { this.keepaliveListener?.() }
  open() { this.onopen?.({}) }
  fail() { this.onerror?.({}) }
  emit(id: string, event: Record<string, unknown>) {
    this.onmessage?.({ data: JSON.stringify({ id, ...event, createdAt: '2026-01-01T00:00:00Z' }), lastEventId: id })
  }
  static live() { return FakeStream.all.filter(stream => !stream.closed) }
}

/** Exclusive, queueing Web Locks stand-in shared by every simulated tab. */
class FakeLocks implements LocksLike {
  private holders = new Map<string, { steal: () => void }>()
  private queues = new Map<string, Array<() => void>>()
  request(name: string, options: { signal?: AbortSignal; ifAvailable?: boolean }, callback: (lock: Lock | null) => Promise<void> | void) {
    return new Promise<void>((resolve, reject) => {
      const run = async () => {
        let release!: () => void
        const done = new Promise<void>(r => { release = r })
        this.holders.set(name, { steal: () => { reject(new DOMException('stolen', 'AbortError')); release() } })
        try { await Promise.race([Promise.resolve(callback({ name, mode: 'exclusive' })), done]) }
        finally { this.holders.delete(name); this.queues.get(name)?.shift()?.(); resolve() }
      }
      if (options.signal?.aborted) return reject(new DOMException('aborted', 'AbortError'))
      if (!this.holders.has(name)) { void run(); return }
      if (options.ifAvailable) { resolve(callback(null)); return }
      const queue = this.queues.get(name) ?? []
      const entry = () => void run()
      queue.push(entry)
      this.queues.set(name, queue)
      options.signal?.addEventListener('abort', () => {
        const index = queue.indexOf(entry)
        if (index >= 0) { queue.splice(index, 1); reject(new DOMException('aborted', 'AbortError')) }
      })
    })
  }
  steal(name: string) { this.holders.get(name)!.steal() }
  holderCount() { return this.holders.size }
}

class Bus {
  private channels = new Map<string, Set<FakeChannel>>()
  join(name: string, channel: FakeChannel) {
    const set = this.channels.get(name) ?? new Set()
    set.add(channel)
    this.channels.set(name, set)
  }
  leave(name: string, channel: FakeChannel) { this.channels.get(name)?.delete(channel) }
  post(name: string, from: FakeChannel, message: unknown) {
    const copy = structuredClone(message)
    for (const channel of this.channels.get(name) ?? []) {
      if (channel === from || channel.dead) continue
      queueMicrotask(() => { if (!channel.dead) channel.onmessage?.({ data: copy }) })
    }
  }
}

class FakeChannel implements ChannelLike {
  onmessage: ChannelLike['onmessage'] = null
  dead = false
  private readonly bus: Bus
  private readonly name: string
  constructor(bus: Bus, name: string) { this.bus = bus; this.name = name; bus.join(name, this) }
  postMessage(message: unknown) { if (!this.dead) this.bus.post(this.name, this, message) }
  close() { this.bus.leave(this.name, this) }
}

interface Tab {
  messages: RealtimeMessage[]
  status: boolean[]
  roles: string[]
  dispose: () => void
  /** Simulates a crash: no resign message, no further traffic, the lock is lost. */
  crash: () => void
}

describe('shared realtime stream', () => {
  let bus: Bus
  let locks: FakeLocks | undefined
  let cursors: Record<string, string | undefined>

  beforeEach(() => {
    vi.useFakeTimers()
    FakeStream.all = []
    bus = new Bus()
    locks = new FakeLocks()
    cursors = {}
  })
  afterEach(() => { vi.useRealTimers() })

  function openTab({ workspace = 'acme', workspaceId, user = 'user-1', useLocks = true, stored, localCursor, committedCursor, schema = APPLIED_CURSOR_SCHEMA }: { schema?: number; workspace?: string; workspaceId?: string; user?: string; useLocks?: boolean; stored?: string; localCursor?: string; committedCursor?: () => string } = {}): Tab {
    const messages: RealtimeMessage[] = []
    const status: boolean[] = []
    const roles: string[] = []
    const channels: FakeChannel[] = []
    const lockManager = useLocks ? locks : undefined
    const env: Partial<SharedRealtimeEnv> = {
      locks: lockManager,
      createChannel: name => { const channel = new FakeChannel(bus, name); channels.push(channel); return channel },
      createStream: url => new FakeStream(url),
    }
    const localStore = localCursor ? {
      name: localStoreOwnerName({ viewerId: user, workspaceId: workspaceId ?? workspace, workspaceKey: workspace }),
      issueView: schema === APPLIED_CURSOR_SCHEMA && stored !== undefined,
      cursor: async () => localCursor, onDisconnect() {},
    } : undefined
    const dispose = connectSharedRealtime({
      workspaceKey: workspace,
      workspaceId,
      userId: user,
      schema,
      url: cursor => `/api/realtime/events?workspace=${workspace}${schema === APPLIED_CURSOR_SCHEMA ? '' : '&sync=2'}${cursor ? `&since=${cursor}` : ''}`,
      cursor: () => committedCursor?.() ?? stored ?? cursors[workspace],
      onMessage: (message, acknowledge) => { messages.push(message); acknowledge() },
      onStatus: connected => status.push(connected),
      onRole: role => roles.push(role),
      localStore,
      env,
    })
    return {
      messages, status, roles, dispose,
      crash: () => {
        channels.forEach(channel => { channel.dead = true })
        // Chrome drops the lock and the sockets together with the tab.
        dispose()
      },
    }
  }

  const settle = async (ms = 0) => { await vi.advanceTimersByTimeAsync(ms) }
  const types = (tab: Tab) => tab.messages.map(message => JSON.parse(message.data).type as string)

  describe('resuming after recovery', () => {
    const since = (stream: FakeStream) => new URL(stream.url, 'http://localhost').searchParams.get('since')
    beforeEach(() => {
      vi.stubGlobal('EventSource', FakeStream)
      vi.stubGlobal('BroadcastChannel', class extends FakeChannel {
        constructor(name: string) { super(bus, name) }
      })
      vi.stubGlobal('navigator', { locks, sendBeacon: vi.fn() })
      vi.stubGlobal('fetch', async (url: string) => url === '/api/issue-records/bootstrap'
        ? Response.json(makeBootstrap(), { headers: { 'X-Flow-Change-Cursor': '150' } })
        : Response.json([]))
    })
    afterEach(() => vi.unstubAllGlobals())

    it.each([[false, 'old'], [false, 'fresh'], [true, 'old'], [true, 'fresh']] as const)('isolates project streams with retained store %s and %s tab first', async (retained, leader) => {
      const join = (epoch: string) => {
        const core = makeBootstrap()
        const client = new SyncClient({ schema: 2, core, workspaceId: core.workspace.id, viewerId: core.viewer.id,
          authzEpoch: epoch, head: '100', capabilities: ['sync-v2'], collections: {} }, core.workspace.urlKey)
        client.surface = 'projects-page'
        const snapshot = client.adapt()
        const view = renderHook(() => useWorkspaceRealtime({
          workspaceKey: core.workspace.urlKey, viewerId: core.viewer.id, route: '/projects', snapshot,
          syncV2: true, syncCursor: '100', localWorkspaceId: retained ? core.workspace.id : undefined,
          onRemoteSync: async () => {},
        }))
        return { view, client }
      }
      const firstTab = join(leader)
      const old = leader === 'old' ? firstTab : join('old')
      const fresh = leader === 'fresh' ? firstTab : join('fresh')
      const peer = join('fresh')
      try {
        await act(async () => settle())
        expect(FakeStream.live()).toHaveLength(2)
        expect(locks!.holderCount()).toBe(retained ? 3 : 2)
        const stream = (epoch: string) => FakeStream.live().find(item => new URL(item.url, 'http://localhost').searchParams.get('authzEpoch') === epoch)!
        await act(async () => {
          stream('old').open(); stream('fresh').open()
          stream('old').emit('reset', { type: 'workspace.resync_required' })
          stream('fresh').emit('opaque', { type: 'sync.delta', payload: { schema: 2, authzEpoch: 'old', transaction: { seq: '99' } } })
          await settle()
        })
        expect(old.client.disposed).toBe(true)
        expect(fresh.client.disposed).toBe(false)
        expect(peer.client.disposed).toBe(false)
        await act(async () => { stream('fresh').emit('reset', { type: 'workspace.resync_required' }); await settle() })
        expect(fresh.client.disposed).toBe(true)
        expect(peer.client.disposed).toBe(true)
      } finally {
        for (const tab of [old, fresh, peer]) tab.view.unmount()
      }
    })

    async function reloadWorkspace() {
      let cursor: string | undefined
      await fetchBootstrap('workspace', undefined, undefined, undefined, value => { cursor = value })
      return cursor
    }

    function workspaceReload(syncV2: boolean) {
      if (!syncV2) return reloadWorkspace
      const core = makeBootstrap()
      const client = new SyncClient({
        schema: 2, core, workspaceId: core.workspace.id, viewerId: core.viewer.id,
        authzEpoch: 'epoch', head: '100', capabilities: ['sync-v2'], collections: {},
      }, 'workspace', {
        batch: vi.fn(), page: vi.fn(),
        changes: async () => ({ next: '150', head: '150', authzEpoch: 'epoch', transactions: [], hasMore: false, resyncRequired: false }),
      })
      return async () => {
        await client.catchUp()
        return client.head
      }
    }

    const retained = { workspaceKey: 'acme', viewerId: 'viewer', localWorkspaceId: 'workspace', baselineCursor: '10', route: '/acme/issues' }

    it.each(['same', 'viewer', 'workspace', 'key', 'store removed'])('scopes the retained cursor on departure (%s)', async change => {
      const local = makeBootstrap({ issueCollectionPaged: false })
      const initialProps: { snapshot: typeof local; cursor?: string } = { snapshot: local, cursor: '7' }
      const view = renderHook(({ snapshot, cursor }) => useWorkspaceRealtime({
        workspaceKey: snapshot.workspace.urlKey, viewerId: snapshot.viewer.id, route: '/issues', snapshot,
        localWorkspaceId: !cursor && change === 'store removed' ? undefined : snapshot.workspace.id,
        baselineCursor: cursor, onRemoteSync: vi.fn(),
      }), { initialProps })
      try {
        view.rerender({ snapshot: local, cursor: '9' })
        expect(FakeStream.all).toHaveLength(1)
        const snapshot = {
          ...local, issueCollectionPaged: true,
          viewer: change === 'viewer' ? { ...local.viewer, id: 'other' } : local.viewer,
          workspace: { ...local.workspace, ...(change === 'workspace' && { id: 'new' }), ...(change === 'key' && { urlKey: 'other' }) },
        }
        view.rerender({ snapshot, cursor: undefined })
        await act(async () => settle())
        expect(FakeStream.live().map(since)).toEqual([change === 'same' ? '9' : null])
      } finally { view.unmount() }
    })

    it('opens the exact paged stream URL on first visit, promotion and reconnect', async () => {
      const snapshot = makeBootstrap()
      snapshot.workspace = { ...snapshot.workspace, urlKey: 'acme', id: 'first' }
      const options = { workspaceKey: 'acme', viewerId: snapshot.viewer.id, route: '/acme/issues', snapshot, onRemoteSync: vi.fn() }
      const first = renderHook(() => useWorkspaceRealtime(options))
      const url = '/api/realtime/events?workspace=acme&issues=paged&workspaceId=first'
      expect(FakeStream.all.map(stream => stream.url)).toEqual([url])
      let committed: string | undefined
      const second = renderHook(() => useWorkspaceRealtime({
        ...options, localWorkspaceId: 'first', baselineCursor: '7', committedCursor: () => committed,
      }))
      try {
        await act(async () => settle())
        expect(FakeStream.all).toHaveLength(1)
        first.unmount()
        await act(async () => settle())
        expect(FakeStream.live().map(stream => stream.url)).toEqual([url + '&since=7'])
        committed = '8'
        await act(async () => { FakeStream.live()[0].fail(); await settle(1000) })
        expect(FakeStream.live().map(stream => stream.url)).toEqual([url + '&since=8'])
      } finally { second.unmount() }
    })

    it('passes only domain positions to the list journal', async () => {
      const journal = vi.fn()
      const view = renderHook(() => useWorkspaceRealtime({ ...retained, onJournalActivity: journal, onRemoteSync: vi.fn() }))
      try {
        FakeStream.live()[0].emit('evt_a', { type: 'issue.updated', seq: 11 })
        FakeStream.live()[0].emit('evt_b', { type: 'issue.unshared', seq: '12' })
        expect(journal.mock.calls).toEqual([['viewer', 'acme', false, '11'], ['viewer', 'acme', true, '12']])
        FakeStream.live()[0].emit('evt_c', { type: 'project.updated', aggregateId: 'project-1', seq: 13, payload: { progressHistory: true } })
        expect(journal).toHaveBeenLastCalledWith('viewer', 'acme', false, '13', true)
      } finally { view.unmount() }
    })

    it('replays only changes after the committed list position following 5,000 applied events', async () => {
      let committed = 10
      const applied: string[] = []
      const view = renderHook(() => useWorkspaceRealtime({
        ...retained, committedCursor: () => String(committed),
        onRemoteSync: async event => { applied.push(event.type) },
      }))
      try {
        const stream = FakeStream.live()[0]
        expect(since(stream)).toBe('10')
        await act(async () => {
          stream.open()
          for (let seq = 11; seq <= 5010; seq++) {
            stream.emit(String(seq), { type: 'issue.updated', seq })
            if ((seq - 10) % 100 === 0) {
              await settle(200)
              committed = seq
            }
          }
          stream.emit('5011', { type: 'issue.updated', seq: 5011 })
          await settle(200)
          stream.fail()
          await settle(1000)
          const next = FakeStream.live()[0]
          next.open()
          const replayed = []
          for (let seq = Number(since(next)) + 1; seq <= 5011; seq++) {
            replayed.push(seq)
            next.emit(String(seq), { type: 'issue.updated', seq })
          }
          expect({ since: since(next), replayed: replayed.length }).toEqual({ since: '5010', replayed: 1 })
          await settle(200)
        })
        expect(applied).toHaveLength(5002)
        expect(new Set(applied)).toEqual(new Set(['issue.updated']))
      } finally { view.unmount() }
    })

    it('uses this list’s committed position on promotion and page restore', async () => {
      let committed = '10'
      const first = renderHook(() => useWorkspaceRealtime({ ...retained, onRemoteSync: vi.fn() }))
      const list = renderHook(() => useWorkspaceRealtime({ ...retained, committedCursor: () => committed, onRemoteSync: vi.fn() }))
      try {
        committed = '17'
        first.unmount()
        await act(async () => { await settle() })
        expect(FakeStream.live().map(since)).toEqual(['17'])
        await act(async () => {
          committed = '19'
          window.dispatchEvent(new Event('pagehide'))
          await settle()
          window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true }))
          await settle()
        })
        expect(FakeStream.live().map(since)).toEqual(['19'])
      } finally { first.unmount(); list.unmount() }
    })

    it.each(['', 'resync', 'workspace.resync_required'])('does not repeat a restart marker on document rejoin (%s)', async marker => {
      const counts = { issues: 0, projects: 0, document: 0 }
      const sync = (page: keyof typeof counts) => async ({ type }: { type: string }) => {
        if (type === 'resync' || type === 'workspace.resync_required') counts[page]++
      }
      const issues = renderHook(() => useWorkspaceRealtime({ ...retained, onRemoteSync: sync('issues') }))
      const snapshot = makeBootstrap({ sync: { schema: 2, surface: 'projects-page', head: '100', revision: 0, capabilities: ['sync-v2'], collections: {}, authzEpoch: 'epoch' } })
      const projects = renderHook(() => useWorkspaceRealtime({ ...retained, snapshot, syncV2: true, syncCursor: '100', onRemoteSync: sync('projects') }))
      const join = () => renderHook(() => useWorkspaceRealtime({ ...retained, resourceWindow: true, onRemoteSync: sync('document') }))
      let doc = join()
      try {
        await act(async () => {
          for (const stream of FakeStream.live()) stream.open()
          await settle(200)
          for (const stream of FakeStream.live()) stream.fail()
          await settle(1000)
          expect(FakeStream.live()).toHaveLength(2)
          for (const stream of FakeStream.live()) {
            stream.open()
            if (marker) stream.emit('resync_1', { type: marker })
          }
          await settle(200)
        })
        doc.unmount()
        doc = join()
        await act(async () => { await settle(200) })
        const expected = marker ? 1 : 0
        expect(counts).toEqual({ issues: expected, projects: expected, document: expected })
      } finally { doc.unmount(); projects.unmount(); issues.unmount() }
    })

    it('resumes retained Issues at the applied list, even after acknowledging a wakeup', async () => {
      const apply = vi.fn(async () => {})
      const view = renderHook(() => useWorkspaceRealtime({
        workspaceKey: 'acme', route: '/acme/issues', viewerId: 'viewer', localWorkspaceId: 'workspace',
        baselineCursor: '10', onRemoteSync: apply,
      }))
      try {
        await act(async () => {
          const stream = FakeStream.live()[0]
          stream.open()
          stream.emit('11', { type: 'issue.updated', seq: 11 })
          await settle(250)
          document.dispatchEvent(new Event('freeze'))
          await settle()
          document.dispatchEvent(new Event('resume'))
          await settle()
        })
        expect(apply).toHaveBeenCalled()
        expect(FakeStream.live().map(since)).toEqual(['10'])
      } finally { view.unmount() }
    })

    function projectsOutbox(beforeResponse?: (signal: AbortSignal) => Promise<void>, empty = false) {
      const scope = { viewerId: 'viewer', workspaceId: 'workspace', workspaceKey: 'acme' }
      const snapshot = makeBootstrap({ sync: { schema: 2, surface: 'projects-page', head: '100', revision: 0, capabilities: ['sync-v2'], collections: {}, authzEpoch: 'epoch' } })
      const edit = (id: string) => ({ id, issueId: 'issue', input: { title: id, expectedVersion: 1 }, createdAt: Date.now() })
      let pending = empty ? [] : [edit('first')]
      const db = {
        valid: true, close() {}, pendingEdits: async () => pending,
        appendEdit: async (row: ReturnType<typeof edit>) => { pending.push(row); return true },
        writeWithinBudget: async (_bytes: number, write: (budget: number) => Promise<boolean>) => write(1024),
        editOutcome: async () => undefined,
        markEditSent: async () => pending[0], clearSettledEdits: async () => {},
        settleEdit: vi.fn(async () => { pending.shift(); return true }),
      }
      const authority = vi.spyOn(store, 'retainedLocalAuthority').mockReturnValue({ workspaceKey: 'acme', authzEpoch: 'epoch', token: 'retained' })
      const open = vi.spyOn(store.LocalStoreDB, 'openRetained').mockResolvedValue(db as unknown as store.LocalStoreDB)
      const sent: string[] = []
      vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
        if (url.startsWith('/api/sync/manifest')) return Response.json({
          ...scope, schema: 2, authzEpoch: 'epoch', head: '100', eventCursor: '10', revision: '1:1',
          capabilities: ['local-store-issues-v1', 'local-store-outbox-v1'],
        })
        if (init.method === 'PATCH') {
          sent.push(new Headers(init.headers).get('X-Flow-Local-Mutation')!)
          await beforeResponse?.(init.signal!)
        }
        return Response.json([])
      })
      const tab = () => renderHook(() => useWorkspaceRealtime({
        ...scope, localWorkspaceId: scope.workspaceId, route: '/acme/projects', snapshot,
        syncV2: true, syncCursor: '100', onRemoteSync: async () => {},
      }))
      return {
        db, sent, tab, open, scope,
        anotherEdit() { pending.push(edit('second')) },
        restore() { open.mockRestore(); authority.mockRestore() },
      }
    }

    it('preserves a pending confirmation while the issue baseline refreshes', async () => {
      let finish!: () => void
      const { db, sent, scope, restore } = projectsOutbox(() => new Promise<void>(resolve => { finish = resolve }), true)
      const toast = vi.fn()
      const confirmed = vi.fn()
      const initialProps: { cursor?: string } = { cursor: '10' }
      const view = renderHook(({ cursor }) => useWorkspaceRealtime({
        ...retained, baselineCursor: cursor, onReplayError: toast, onRemoteSync: vi.fn(),
      }), { initialProps })
      try {
        const edit = await queueDurableIssueEdit(scope, 'issue', { title: 'Pending', expectedVersion: 1 })
        void edit!.acknowledged.then(confirmed, toast)
        await act(async () => { await settle(100) })
        expect(sent).toHaveLength(1)
        view.rerender({ cursor: undefined })
        await act(async () => { await settle(100) })
        view.rerender({ cursor: '11' })
        await act(async () => { await settle(100); finish(); await settle(2100) })
        expect({ errors: toast.mock.calls.length, sends: sent.length, confirmed: confirmed.mock.calls.length }).toEqual({ errors: 0, sends: 1, confirmed: 1 })
        expect(db.settleEdit).toHaveBeenCalledTimes(1)
      } finally { view.unmount(); restore() }
    })

    it('retries a stalled edit with its own ID and sends the next edit after resume', async () => {
      const { db, sent, tab, anotherEdit, restore } = projectsOutbox(async signal => {
        if (sent.length === 1) await new Promise<void>((_, reject) => {
          signal.addEventListener('abort', () => reject(signal.reason), { once: true })
        })
      })
      const view = tab()
      try {
        await act(async () => {
          await settle(100)
          document.dispatchEvent(new Event('freeze'))
          await settle(100)
          document.dispatchEvent(new Event('resume'))
          anotherEdit()
          await settle(34_000)
        })
        expect(sent).toEqual(['first', 'first', 'second'])
        expect(db.settleEdit).toHaveBeenCalledTimes(2)
      } finally { view.unmount(); restore() }
    })

    it.each(['freeze', 'pagehide'])('finishes a pending PATCH across %s without sending it again', async event => {
      let finish!: () => void
      let request!: AbortSignal
      const { db, sent, tab, open, restore } = projectsOutbox(signal => {
        request = signal
        return new Promise<void>(resolve => { finish = resolve })
      })
      const view = tab()
      try {
        await act(async () => { await settle(100) })
        expect(sent).toEqual(['first'])
        const reopened = { ...db, settleEdit: vi.fn(db.settleEdit) }
        await act(async () => {
          if (event === 'freeze') document.dispatchEvent(new Event('freeze'))
          else {
            db.valid = false
            open.mockResolvedValue(reopened as unknown as store.LocalStoreDB)
            window.dispatchEvent(new Event('pagehide'))
          }
          await settle()
        })
        expect(request.aborted).toBe(false)
        await act(async () => {
          if (event === 'freeze') document.dispatchEvent(new Event('resume'))
          else window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true }))
          finish()
          await settle(2500)
        })
        expect(sent).toEqual(['first'])
        expect(event === 'freeze' ? db.settleEdit : reopened.settleEdit).toHaveBeenCalledTimes(1)
      } finally { view.unmount(); restore() }
    })

    it('sends pending edits once with only Projects tabs, including after the writer closes', async () => {
      const { db, tab, sent, anotherEdit, restore } = projectsOutbox()
      const first = tab()
      const second = tab()
      try {
        await act(async () => { await settle(100) })
        expect(sent).toEqual(['first'])
        anotherEdit()
        first.unmount()
        await act(async () => { await settle(100) })
        expect(sent).toEqual(['first', 'second'])
        expect(db.settleEdit).toHaveBeenCalledTimes(2)
        expect(FakeStream.live().map(since)).toEqual(['100'])
      } finally {
        first.unmount()
        second.unmount()
        restore()
      }
    })

    it.each([
      { syncV2: false }, { syncV2: true },
      { syncV2: true, surface: 'projects-page' as const },
      { syncV2: true, surface: 'initiatives-page' as const },
    ])('replays a change after the first forced list read but before recovery finishes (%j)', async ({ syncV2, surface }) => {
      const snapshot = surface ? makeBootstrap({ sync: { schema: 2, surface, head: '100', revision: 0, capabilities: ['sync-v2'], collections: {}, authzEpoch: 'epoch' } }) : undefined
      const reload = workspaceReload(syncV2)
      const reads: string[] = []
      let list = '149'
      const read = () => { reads.push(list) }
      const apply = async (event: { type: string }) => {
        if (event.type === 'workspace.resync_required') {
          list = '150'
          return reload()
        }
        read()
      }
      const view = renderHook(() => useWorkspaceRealtime({
        workspaceKey: 'workspace', route: '/', snapshot, syncV2, syncCursor: 'opaque', baselineCursor: '100', onRemoteSync: apply,
      }))
      window.addEventListener(ISSUE_QUERY_INVALIDATED, read)
      try {
        await act(async () => {
          const first = FakeStream.live()[0]
          first.open()
          first.emit('connected_1', { type: 'connected', payload: syncV2 ? { schema: 2, cursor: '149' } : { cursor: 149 } })
          first.emit('resync_1', { type: 'workspace.resync_required' })
          first.fail()
          await settle(1000)
          const next = FakeStream.live()[0]
          next.open()
          if (since(next) === '149') next.emit('150', { type: syncV2 ? 'sync.delta' : 'issue.updated', seq: 150 })
          await settle(200)
        })
        expect(reads[0]).toBe('149')
        expect({ since: since(FakeStream.live()[0]), latest: reads.at(-1) }).toEqual({ since: '149', latest: '150' })
      } finally {
        window.removeEventListener(ISSUE_QUERY_INVALIDATED, read)
        view.unmount()
      }
    })

    it('discards a project reset with the old window and acknowledges changes on its replacement', async () => {
      const core = makeBootstrap()
      const windowClient = () => {
        const client = new SyncClient({
          schema: 2, core, workspaceId: core.workspace.id, viewerId: core.viewer.id,
          authzEpoch: 'epoch', head: '100', capabilities: ['sync-v2', 'query-windows-v1'], collections: {},
        }, 'workspace')
        client.surface = 'projects-page'
        return client
      }
      const previous = windowClient()
      const replacement = windowClient()
      const apply = vi.fn(async () => {})
      const view = renderHook((client: SyncClient) => useWorkspaceRealtime({
        workspaceKey: 'workspace', route: '/workspace/projects', snapshot: client.adapt(),
        syncV2: true, syncCursor: client.head, onRemoteSync: apply,
      }), { initialProps: previous })
      try {
        const first = FakeStream.live()[0]
        first.emit('connected_1', { type: 'connected', payload: { schema: 2, cursor: '100' } })
        first.emit('resync_1', { type: 'workspace.resync_required' })
        expect(previous.disposed).toBe(true)
        view.rerender(replacement)
        await act(async () => {
          await settle()
          expect(first.closed).toBe(true)
          const next = FakeStream.live()[0]
          next.emit('101', { type: 'sync.delta', seq: '101', payload: { authzEpoch: 'epoch' } })
          await settle(200)
          next.fail()
          await settle(1000)
        })
        expect(apply).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ type: 'sync.delta' }))
        expect(FakeStream.all.map(since)).toEqual(['100', '100', '101'])
      } finally {
        view.unmount()
        replacement.dispose()
      }
    })

    it('refreshes the open history and unread count when the issue journal covers a reset', async () => {
      const history = vi.fn()
      let applied = '100'
      const options = {
        viewerId: 'u', workspaceKey: 'workspace', localWorkspaceId: 'w', route: '/', issueId: 'issue-1',
        baselineCursor: '100', committedCursor: () => applied, onRemoteSync: async () => {},
      }
      vi.stubGlobal('fetch', async (path: string) => path === '/api/notifications?limit=1'
        ? Response.json({ notifications: [], unreadCount: 4 }) : Response.json([]))
      window.addEventListener('flow-issue-history-changed', history)
      const view = renderHook(() => useWorkspaceRealtime(options))
      try {
        await act(async () => {
          const stream = FakeStream.live()[0]
          stream.open()
          stream.emit('connected_1', { type: 'connected', payload: { cursor: 10200 } })
          stream.emit('resync_1', { type: 'workspace.resync_required' })
          await settle(200)
          applied = '10400'
          stream.fail()
          await settle(1000)
        })
        expect(FakeStream.all.map(since)).toEqual(['100', '10200'])
        expect(history).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ detail: 'issue-1' }))
        expect(inboxUnread.state.count).toBe(4)
      } finally {
        view.unmount()
        window.removeEventListener('flow-issue-history-changed', history)
      }
    })

    it('keeps the local unread count current after a reset, new notice, read and archive', async () => {
      let count = 4
      vi.stubGlobal('fetch', async (path: string) => path === '/api/notifications?limit=1'
        ? Response.json({ notifications: [], unreadCount: count }) : Response.json([]))
      const view = renderHook(() => useWorkspaceRealtime({
        viewerId: 'u', workspaceKey: 'workspace', localWorkspaceId: 'w', route: '/',
        baselineCursor: '100', committedCursor: () => '100', onRemoteSync: async () => {},
      }))
      try {
        const stream = FakeStream.live()[0]
        stream.open()
        stream.emit('connected_1', { type: 'connected', payload: { cursor: 100 } })
        for (const [type, total] of [['workspace.resync_required', 4], ['notification.created', 5], ['notification.read', 4], ['notification.archived', 3]] as const) {
          count = total
          await act(async () => {
            stream.emit(type, { type, actorId: 'u' })
            await settle(700)
          })
          expect(inboxUnread.state).toEqual({ workspaceKey: 'workspace', count: total })
        }
      } finally {
        view.unmount()
      }
    })

    it('keeps refreshing the local issue badge when the retained storage hint disappears', async () => {
      const snapshot = makeBootstrap({ issueCollectionPaged: false, inboxUnreadCount: 1 })
      const badge = vi.fn(() => Response.json({ notifications: [], unreadCount: 7 }))
      vi.stubGlobal('fetch', async (path: string) => path === '/api/notifications?limit=1' ? badge() : Response.json([]))
      const view = renderHook((retained: boolean) => useWorkspaceRealtime({
        workspaceKey: snapshot.workspace.urlKey, viewerId: snapshot.viewer.id, route: '/', snapshot,
        localWorkspaceId: retained ? snapshot.workspace.id : undefined, localBaseline: 'one',
        baselineCursor: '100', onRemoteSync: async () => {},
      }), { initialProps: true })
      try {
        await act(async () => { await settle() })
        expect(badge).toHaveBeenCalledTimes(1)
        view.rerender(false)
        await act(async () => { await settle() })
        expect(badge).toHaveBeenCalledTimes(1)
        badge.mockImplementation(() => Response.json({ notifications: [], unreadCount: 8 }))
        await act(async () => {
          FakeStream.live()[0].emit('notice', { type: 'notification.created' })
          await settle(500)
        })
        expect(inboxUnread.state.count).toBe(8)
        expect(view.result.current.localIssues).toBe(true)
        expect(badge).toHaveBeenCalledTimes(2)
      } finally {
        view.unmount()
      }
    })

    it('completes local recovery once when the unread count returns 503', async () => {
      const refresh = vi.fn(async () => {})
      let committed = '100'
      const badge = vi.fn(() => Response.json({ unreadCount: 6 })).mockImplementationOnce(() => Response.json({}, { status: 503 }))
      vi.stubGlobal('fetch', async (path: string) => path === '/api/notifications?limit=1' ? badge() : Response.json([]))
      const view = renderHook(() => useWorkspaceRealtime({
        viewerId: 'u', workspaceKey: 'workspace', localWorkspaceId: 'w', route: '/',
        baselineCursor: '100', committedCursor: () => committed, onRemoteSync: refresh,
      }))
      try {
        await act(async () => {
          const stream = FakeStream.live()[0]
          stream.open()
          stream.emit('connected_1', { type: 'connected', payload: { cursor: 10200 } })
          stream.emit('resync_1', { type: 'workspace.resync_required' })
          committed = '10200'
          await settle(5000)
          stream.fail()
          await settle(1000)
        })
        expect(refresh).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ type: 'workspace.resync_required' }))
        expect(badge).toHaveBeenCalledTimes(1)
        expect(inboxUnread.state.count).toBe(0)
        expect(FakeStream.all.map(since)).toEqual(['100', '10200'])
        await act(async () => { await settle(5000) })
        expect(badge).toHaveBeenCalledTimes(2)
        expect(inboxUnread.state.count).toBe(6)
        expect(refresh).toHaveBeenCalledTimes(1)
      } finally {
        view.unmount()
      }
    })

    it.each(['100', '10500'])('applies a late unread count only for the same local baseline (%s)', async nextBaseline => {
      const refresh = vi.fn(async () => {})
      let finish!: (response: Response) => void
      const pending = new Promise<Response>(resolve => { finish = resolve })
      vi.stubGlobal('fetch', async (path: string) => path === '/api/notifications?limit=1' ? pending : Response.json([]))
      const view = renderHook((baselineCursor: string) => useWorkspaceRealtime({
        viewerId: 'u', workspaceKey: 'workspace', localWorkspaceId: 'w', route: '/',
        baselineCursor, committedCursor: () => '10200', onRemoteSync: refresh,
      }), { initialProps: '100' })
      try {
        await act(async () => {
          const stream = FakeStream.live()[0]
          stream.open()
          stream.emit('connected_1', { type: 'connected', payload: { cursor: 10200 } })
          stream.emit('resync_1', { type: 'workspace.resync_required' })
          await settle(200)
        })
        const callsWhilePending = refresh.mock.calls.length
        view.rerender(nextBaseline)
        await act(async () => {
          finish(Response.json({ notifications: [], unreadCount: 4 }))
          await settle()
        })
        if (nextBaseline === '100') expect(inboxUnread.state.count).toBe(4)
        else expect(inboxUnread.state.count).toBe(0)
        expect(callsWhilePending).toBe(1)
      } finally {
        view.unmount()
      }
    })

    it.each([false, true])('resumes from live issue commits after a reset (promotion=%s)', async promote => {
      let applied = '100'
      const tab = () => openTab({ stored: '100', localCursor: '25000', committedCursor: () => applied })
      const leader = tab()
      const follower = promote ? tab() : undefined
      const stream = FakeStream.live()[0]
      stream.open()
      stream.emit('connected_1', { type: 'connected', payload: { cursor: 10200 } })
      stream.emit('resync_1', { type: 'workspace.resync_required' })
      applied = '10200'
      stream.emit('10201', { type: 'issue.updated', seq: 10201 })
      await settle()
      applied = '21200'
      stream.emit('21201', { type: 'issue.updated', seq: 21201 })
      await settle()
      if (promote) leader.dispose()
      else stream.fail()
      await settle(1000)
      const resumed = since(FakeStream.live()[0])
      follower?.dispose()
      leader.dispose()
      expect(resumed).toBe('21200')
    })

    it.each([false, true])('does not use a pre-restore journal to confirm a lower reset (promotion=%s)', async promote => {
      let applied = '5000'
      const tab = openTab({ stored: applied, localCursor: applied, committedCursor: () => applied })
      let followerCommit = '100'
      const follower = promote ? openTab({ stored: followerCommit, localCursor: applied, committedCursor: () => followerCommit }) : undefined
      followerCommit = applied
      const stream = FakeStream.live()[0]
      stream.open()
      stream.emit('connected_1', { type: 'connected', payload: { cursor: 10 } })
      stream.emit('resync_1', { type: 'workspace.resync_required' })
      await settle()
      if (promote) tab.dispose()
      else stream.fail()
      await settle(1000)
      applied = followerCommit = '10'
      FakeStream.live()[0].fail()
      await settle(2000)
      follower?.dispose()
      tab.dispose()
      expect(FakeStream.all.map(since)).toEqual(['5000', '5000', '10'])
    })

    it.each([
      { first: 'leader', closes: true },
      { first: 'follower', closes: true },
      { first: 'follower', closes: false },
    ] as const)('delivers each edit after restore, $first recovers first and server closes=$closes', async ({ first, closes }) => {
      const applied = { leader: '5000', follower: '5000' }
      const tab = (role: keyof typeof applied) => openTab({ stored: '5000', localCursor: '5000', committedCursor: () => applied[role] })
      const leader = tab('leader')
      const follower = tab('follower')
      try {
        const old = FakeStream.live()[0]
        old.open()
        old.emit('connected_1', { type: 'connected', payload: { cursor: 10 } })
        old.emit('resync_1', { type: 'workspace.resync_required' })
        await settle()
        applied[first] = '10'
        if (closes) {
          old.fail()
          await settle(1000)
          if (first === 'follower') {
            const retry = FakeStream.live()[0]
            expect(since(retry)).toBe('5000')
            retry.open()
            retry.emit('connected_2', { type: 'connected', payload: { cursor: 10 } })
            retry.emit('resync_2', { type: 'workspace.resync_required' })
            retry.fail()
            applied.leader = '10'
            await settle(2000)
          }
          const reopened = FakeStream.live()[0]
          expect(since(reopened)).toBe('10')
          reopened.open()
          reopened.emit('connected_3', { type: 'connected', payload: { cursor: 10 } })
          await settle()
        }
        const next = FakeStream.live()[0]
        applied.leader = applied.follower = '10'
        for (const seq of [11, 12, 13]) {
          next.emit(String(seq), { type: 'issue.updated', seq })
          await settle()
          applied.leader = applied.follower = String(seq)
        }
        for (const current of [leader, follower]) {
          expect(current.messages.map(message => JSON.parse(message.data).seq).filter(Boolean)).toEqual([11, 12, 13])
        }
        leader.dispose()
        await settle()
        expect(since(FakeStream.live()[0])).toBe('13')
      } finally {
        follower.dispose()
        leader.dispose()
      }
    })

    it.each([
      { head: 10500, applied: '10300', expected: '10300' },
      { head: 10500, applied: '10600', expected: '10500' },
      { head: 50, applied: '50', expected: '50' },
    ])('reconnects during a second reset to $head with this tab at $applied', async ({ head, applied, expected }) => {
      let committed = '100'
      const tab = openTab({ stored: committed, localCursor: '10600', committedCursor: () => committed })
      try {
        for (const cursor of [10200, head]) {
          const stream = FakeStream.live()[0]
          stream.open()
          stream.emit('connected_' + cursor, { type: 'connected', payload: { cursor } })
          stream.emit('resync_' + cursor, { type: 'workspace.resync_required' })
          if (cursor === head) committed = applied
          stream.fail()
          await settle(2000)
        }
        expect(FakeStream.all.map(since)).toEqual(['100', '100', expected])
      } finally {
        tab.dispose()
      }
    })

    it('never treats cached presence on join as the reset position', async () => {
      const leader = openTab({ stored: '100', localCursor: '100' })
      const stream = FakeStream.live()[0]
      stream.open()
      stream.emit('connected_1', { type: 'connected', payload: { cursor: 10200 } })
      await settle(SHARED_REPLAY_WINDOW_MS + 1)
      const follower = openTab({ stored: '25000', localCursor: '25000' })
      await settle()
      stream.emit('resync_1', { type: 'workspace.resync_required' })
      await settle()
      leader.dispose()
      await settle()
      const resumed = since(FakeStream.live()[0])
      follower.dispose()
      expect(resumed).toBe('25000')
    })

    it('uses the opening head after a gap partway through replay', async () => {
      const view = renderHook(() => useWorkspaceRealtime({
        workspaceKey: 'workspace', route: '/', baselineCursor: '100',
        onRemoteSync: async event => event.type === 'workspace.resync_required' ? '160' : undefined,
      }))
      await act(async () => {
        const stream = FakeStream.live()[0]
        stream.open()
        stream.emit('connected_1', { type: 'connected', payload: { cursor: 150 } })
        stream.emit('101', { type: 'issue.updated', seq: 101 })
        await settle(200)
        stream.emit('resync_1', { type: 'workspace.resync_required' })
        await settle(200)
        stream.fail()
        await settle(1000)
      })
      view.unmount()
      expect(FakeStream.all.map(since)).toEqual(['100', '150'])
    })

    it.each([false, true])('uses the reset head after replay crosses the greeting (syncV2=%s)', async syncV2 => {
      const schema = syncV2 ? { schema: 2 } : {}
      const view = renderHook(() => useWorkspaceRealtime({
        workspaceKey: 'workspace', route: '/', syncV2, syncCursor: '100', baselineCursor: '100',
        onRemoteSync: async event => event.type === 'workspace.resync_required' ? '1001' : undefined,
      }))
      try {
        await act(async () => {
          const stream = FakeStream.live()[0]
          stream.open()
          stream.emit('connected_1', { type: 'connected', payload: { cursor: '500', ...schema } })
          stream.emit('501', { type: syncV2 ? 'sync.delta' : 'issue.updated', seq: 501 })
          await settle(200)
          stream.emit('resync_1', { type: 'workspace.resync_required', payload: { cursor: '1000', ...schema } })
          await settle(200)
          stream.fail()
          await settle(1000)
        })
        expect(FakeStream.all.map(since)).toEqual(['100', '1000'])
      } finally {
        view.unmount()
      }
    })

    it('waits for this tab to apply the local journal before retrying from the greeting', async () => {
      const random = vi.spyOn(Math, 'random').mockReturnValue(1)
      let applied = '100'
      const tab = openTab({ stored: applied, localCursor: '10500', committedCursor: () => applied })
      try {
        for (const checkpoint of ['10199', '10500']) {
          const stream = FakeStream.live()[0]
          stream.open()
          stream.emit('connected_1', { type: 'connected', payload: { cursor: 10200 } })
          stream.emit('resync_1', { type: 'workspace.resync_required' })
          applied = checkpoint
          stream.fail()
          await settle(1000)
        }
        expect(FakeStream.all.map(since)).toEqual(['100', '100', '10200'])
        FakeStream.live()[0].fail()
        await settle(1000)
        expect(FakeStream.live()).toHaveLength(0)
        await settle(1000)
        expect(FakeStream.all.map(since)).toEqual(['100', '100', '10200', '10200'])
      } finally {
        tab.dispose()
        random.mockRestore()
      }
    })

    it('returns to committed issue positions once the reset reconnect answers', async () => {
      let committed = '100'
      const tab = openTab({ stored: committed, localCursor: '10500', committedCursor: () => committed })
      try {
        const first = FakeStream.live()[0]
        first.emit('connected_1', { type: 'connected', payload: { cursor: 10200 } })
        first.emit('resync_1', { type: 'workspace.resync_required' })
        committed = '10201'
        first.fail()
        await settle(1000)
        const next = FakeStream.live()[0]
        next.emit('connected_2', { type: 'connected', payload: { cursor: 10202 } })
        next.emit('10202', { type: 'issue.updated', seq: 10202 })
        next.fail()
        await settle(1000)
        expect(FakeStream.all.map(since)).toEqual(['100', '10200', '10201'])
      } finally {
        tab.dispose()
      }
    })

    it.each([
      { type: 'presence.updated', recovered: '20256', expected: '20000' },
      { type: 'issue.updated', recovered: '20256', expected: '20000' },
      { type: 'issue.updated', recovered: undefined, expected: '100' },
    ])('keeps the snapshot limit when $type folds a pending reset with recovery at $recovered', async ({ type, recovered, expected }) => {
      const view = renderHook(() => useWorkspaceRealtime({
        workspaceKey: 'workspace', route: '/', baselineCursor: '100',
        onRemoteSync: async event => event.type === 'resync' ? recovered : undefined,
      }))
      try {
        await act(async () => {
          const stream = FakeStream.live()[0]
          stream.open()
          stream.emit('connected_1', { type: 'connected', payload: { cursor: 20000 } })
          stream.emit('resync_1', { type: 'workspace.resync_required' })
          for (let seq = 20001; seq <= 20255; seq++) stream.emit(String(seq), { type: 'issue.updated', seq })
          stream.emit('20256', { type, seq: 20256 })
          await settle(200)
          stream.fail()
          await settle(1000)
        })
        expect(FakeStream.all.map(since)).toEqual(['100', expected])
      } finally {
        view.unmount()
      }
    })

    it('keeps local recovery pending when a burst folds into another reset', async () => {
      let applied = '100'
      const tab = openTab({ stored: applied, localCursor: '10500', committedCursor: () => applied })
      try {
        const stream = FakeStream.live()[0]
        stream.open()
        stream.emit('connected_1', { type: 'connected', payload: { cursor: 10200 } })
        stream.emit('resync_1', { type: 'workspace.resync_required' })
        for (let seq = 10201; seq <= 10456; seq++) stream.emit(String(seq), { type: 'issue.updated', seq })
        stream.fail()
        await settle(1000)
        expect(FakeStream.all.map(since)).toEqual(['100', '100'])
        applied = '10200'
        FakeStream.live()[0].fail()
        await settle(1000)
        expect(FakeStream.all.map(since)).toEqual(['100', '100', '10200'])
      } finally {
        tab.dispose()
      }
    })

    it.each(['100', '10500'])('promotes a local follower using its own progress at %s', async applied => {
      let committed = '100'
      const leader = openTab({ stored: '100', localCursor: '10500' })
      const follower = openTab({ stored: '100', localCursor: '10500', committedCursor: () => committed })
      const stream = FakeStream.live()[0]
      stream.open()
      stream.emit('connected_1', { type: 'connected', payload: { cursor: 10200 } })
      stream.emit('resync_1', { type: 'workspace.resync_required' })
      await settle()
      committed = applied
      leader.dispose()
      await settle()
      const promoted = since(FakeStream.live()[0])
      follower.dispose()
      expect(promoted).toBe(applied === '100' ? '100' : '10200')
    })

    it('queues live updates after a restored head while its snapshot is loading', async () => {
      const apply = vi.fn(async (event: { type: string }) => event.type === 'workspace.resync_required' ? '10' : undefined)
      const view = renderHook(() => useWorkspaceRealtime({ workspaceKey: 'workspace', route: '/', baselineCursor: '5000', onRemoteSync: apply }))
      await act(async () => {
        const stream = FakeStream.live()[0]
        stream.open()
        stream.emit('connected_1', { type: 'connected', payload: { cursor: 10 } })
        stream.emit('resync_1', { type: 'workspace.resync_required' })
        stream.emit('11', { type: 'issue.updated', seq: 11 })
        await settle(250)
        stream.fail()
        await settle(1000)
      })
      view.unmount()
      expect(apply.mock.calls.map(([event]) => event.type)).toEqual(['workspace.resync_required', 'issue.updated'])
      expect(FakeStream.all.map(since)).toEqual(['5000', '11'])
    })

    it('keeps the last delivered position on a mid-stream resync', async () => {
      const apply = async (event: { type: string }) => event.type === 'workspace.resync_required' ? reloadWorkspace() : undefined
      const view = renderHook(() => useWorkspaceRealtime({ workspaceKey: 'workspace', route: '/', baselineCursor: '100', onRemoteSync: apply }))
      await act(async () => {
        const first = FakeStream.live()[0]
        first.open()
        first.emit('connected_1', { type: 'connected', payload: { cursor: 120 } })
        first.emit('evt_149', { type: 'issue.updated', seq: 149 })
        await settle(200)
        first.emit('resync_1~node', { type: 'workspace.resync_required' })
        first.fail()
        await settle(1000)
      })
      view.unmount()
      expect(FakeStream.all.map(since)).toEqual(['100', '149'])
    })

    it('never borrows the greeting of a closed stream for a resync', async () => {
      const view = renderHook(() => useWorkspaceRealtime({ workspaceKey: 'workspace', route: '/', baselineCursor: '100', onRemoteSync: reloadWorkspace }))
      await act(async () => {
        const first = FakeStream.live()[0]
        first.open()
        first.emit('connected_1', { type: 'connected', payload: { cursor: 149 } })
        first.fail()
        await settle(1000)
        const next = FakeStream.live()[0]
        next.open()
        next.emit('resync_1', { type: 'workspace.resync_required' })
        next.fail()
        await settle(2000)
      })
      view.unmount()
      expect(FakeStream.all.map(since)).toEqual(['100', '100', '100'])
    })

    it.each([
      { syncV2: false, start: '100', head: 150 },
      { syncV2: false, start: '200', head: 150 },
      { syncV2: false, start: '200', head: 140 },
      { syncV2: true, start: 'opaque', head: '150' },
    ])('recovers once per tab across three reconnects from $start to $head (syncV2=$syncV2)', async ({ syncV2, start, head }) => {
      const tab = () => {
        const core = makeBootstrap()
        const reload = vi.fn(workspaceReload(syncV2))
        const { unmount } = renderHook(() => useWorkspaceRealtime({
          workspaceKey: 'workspace', viewerId: core.viewer.id, route: '/', syncV2,
          syncCursor: syncV2 ? start : undefined, baselineCursor: syncV2 ? undefined : start, onRemoteSync: reload,
        }))
        return { unmount, reload }
      }
      const leader = tab(), follower = tab()
      await act(async () => { await settle() })
      for (let attempt = 0; attempt < 4; attempt++) {
        const stream = FakeStream.live()[0]
        expect(stream.url.includes('sync=2')).toBe(syncV2)
        await act(async () => {
          stream.open()
          stream.emit('connected_1', { type: 'connected', payload: { cursor: head, ...(syncV2 && { schema: 2 }) } })
          if (since(stream) !== String(head)) {
            stream.emit('resync_1', { type: 'workspace.resync_required' })
            if (syncV2) stream.fail()
          }
          await settle(200)
          if (attempt < 3 && !stream.closed) stream.fail()
          if (attempt < 3) await settle(4000)
        })
      }
      const connections = FakeStream.all.map(since)
      await act(async () => { leader.unmount(); await settle() })
      const promoted = since(FakeStream.live()[0])
      follower.unmount()
      expect({ connections, promoted, leader: leader.reload.mock.calls.length, follower: follower.reload.mock.calls.length })
        .toEqual({ connections: [start, String(head), String(head), String(head)], promoted: String(head), leader: 1, follower: 1 })
    })

    it('handles a failed list read the same after a resync and an ordinary event', async () => {
      const data = makeBootstrap({ issueCollectionPaged: true })
      const failedRead = async (type: string) => {
        let offline = false
        vi.stubGlobal('fetch', async (url: string) => {
          if (!url.startsWith('/api/issue-records?')) return Response.json([])
          return offline ? Response.json({ error: 'offline' }, { status: 500 }) : Response.json({ items: data.issues })
        })
        const view = renderHook(() => {
          useWorkspaceRealtime({
            workspaceKey: 'workspace', route: '/', baselineCursor: '100',
            onRemoteSync: async event => event.type === 'workspace.resync_required' ? '150' : undefined,
          })
          return useScopedIssueRecords(data, {})
        })
        try {
          await act(async () => { await settle() })
          expect(view.result.current.issues).toEqual(data.issues)
          offline = true
          await act(async () => {
            const stream = FakeStream.live()[0]
            stream.open()
            stream.emit('connected_1', { type: 'connected', payload: { cursor: 150 } })
            stream.emit('evt_150', { type, ...(type === 'issue.deleted' && { seq: 150 }) })
            stream.fail()
            await settle(500)
          })
          if (type === 'workspace.resync_required') await act(async () => { await settle(2000) })
          expect(view.result.current).toMatchObject({ loading: false, issues: [], error: 'offline' })
          await act(async () => { await settle(500) })
          const next = FakeStream.live()[0]
          offline = false
          await act(async () => {
            next.open()
            next.emit('evt_151', { type: 'issue.deleted', seq: 151 })
            await settle(500)
          })
          expect(view.result.current).toMatchObject({ loading: false, issues: data.issues, error: undefined })
          return since(next)
        } finally { view.unmount() }
      }
      expect(await failedRead('issue.deleted')).toBe('150')
      expect(await failedRead('workspace.resync_required')).toBe('150')
    })

    it('keeps the old position when the bootstrap has no cursor', async () => {
      vi.stubGlobal('fetch', async () => Response.json(makeBootstrap()))
      const view = renderHook(() => useWorkspaceRealtime({ workspaceKey: 'workspace', route: '/', baselineCursor: '100', onRemoteSync: reloadWorkspace }))
      await act(async () => {
        const first = FakeStream.live()[0]
        first.open()
        first.emit('connected_1', { type: 'connected', payload: { cursor: 150 } })
        first.emit('resync_1', { type: 'workspace.resync_required' })
        await settle(200)
        first.fail()
        await settle(1000)
      })
      view.unmount()
      expect(FakeStream.all.map(since)).toEqual(['100', '100'])
    })

    it('replays a change between the loaded snapshot and reconnect even with a newer greeting', async () => {
      const apply = vi.fn(async (event: { type: string }) => event.type === 'workspace.resync_required' ? reloadWorkspace() : undefined)
      const view = renderHook(() => useWorkspaceRealtime({ workspaceKey: 'workspace', route: '/', baselineCursor: '100', onRemoteSync: apply }))
      await act(async () => {
        const first = FakeStream.live()[0]
        first.open()
        first.emit('connected_1', { type: 'connected', payload: { cursor: 152 } })
        first.emit('resync_1', { type: 'workspace.resync_required' })
        await settle(200)
        first.fail()
        await settle(1000)
        const next = FakeStream.live()[0]
        next.open()
        next.emit('connected_2', { type: 'connected', payload: { cursor: 153 } })
        if (Number(since(next)) < 153) next.emit('153', { type: 'issue.updated', seq: 153 })
        await settle(200)
      })
      view.unmount()
      expect(FakeStream.all.map(since)).toEqual(['100', '150'])
      expect(apply.mock.calls.map(([event]) => event.type)).toEqual(['workspace.resync_required', 'issue.updated'])
    })

    it('keeps the applied position until the failed reload succeeds', async () => {
      const reload = vi.fn().mockRejectedValueOnce(new Error('offline')).mockResolvedValue('150')
      const view = renderHook(() => useWorkspaceRealtime({ workspaceKey: 'workspace', route: '/', baselineCursor: '100', onRemoteSync: reload }))
      await act(async () => {
        const first = FakeStream.live()[0]
        first.open()
        first.emit('connected_1', { type: 'connected', payload: { cursor: 150 } })
        first.emit('resync_1', { type: 'workspace.resync_required' })
        first.fail()
        await settle(1000)
        expect(reload).toHaveBeenCalledTimes(1)
        await settle(200)
        FakeStream.live()[0].fail()
        await settle(2000)
      })
      view.unmount()
      expect(reload).toHaveBeenCalledTimes(2)
      expect(FakeStream.all.map(since)).toEqual(['100', '100', '150'])
    })

    it('spaces out retries of a restored journal until this tab catches up', async () => {
      const random = vi.spyOn(Math, 'random').mockReturnValue(1)
      let applied = '5000'
      const tab = openTab({ stored: applied, localCursor: applied, committedCursor: () => applied })
      try {
        for (const seconds of [1, 2, 4, 8, 16, 32, 64, 128, 256, 300, 300]) {
          const stream = FakeStream.live()[0]
          expect(since(stream)).toBe('5000')
          stream.open()
          stream.emit('connected_1', { type: 'connected', payload: { cursor: 10 } })
          stream.emit('resync_1', { type: 'workspace.resync_required' })
          stream.fail()
          await settle(seconds * 1000 - 1)
          expect(FakeStream.live()).toHaveLength(0)
          await settle(1)
        }
        applied = '10'
        FakeStream.live()[0].fail()
        await settle(1000)
        expect(FakeStream.live().map(since)).toEqual(['10'])
      } finally {
        tab.dispose()
        random.mockRestore()
      }
    })

    it('ends a long restore pause when the snapshot arrives after disconnect', async () => {
      const random = vi.spyOn(Math, 'random').mockReturnValue(1)
      let recovered: string | undefined
      const view = renderHook(() => useWorkspaceRealtime({
        workspaceKey: 'workspace', route: '/', baselineCursor: '5000', onRemoteSync: async () => recovered,
      }))
      try {
        await act(async () => {
          for (const seconds of [1, 2, 4, 8, 16, 32]) {
            const stream = FakeStream.live()[0]
            stream.open()
            stream.emit('connected_1', { type: 'connected', payload: { cursor: 10 } })
            stream.emit('resync_1', { type: 'workspace.resync_required' })
            stream.fail()
            if (seconds === 32) {
              recovered = '11'
              await settle(1200)
              break
            }
            await settle(seconds * 1000)
          }
        })
        expect(FakeStream.live().map(since)).toEqual(['10'])
      } finally {
        view.unmount()
        random.mockRestore()
      }
    })

    it('backs off when each stream only sends a resync and closes', async () => {
      // The longest waits: each one is spread over its second half.
      const random = vi.spyOn(Math, 'random').mockReturnValue(1)
      const tab = openTab({ stored: 'opaque' })
      const attempts: number[] = []
      for (let second = 0; second <= 7; second++) {
        const stream = FakeStream.live()[0]
        if (stream) {
          attempts.push(second)
          stream.open()
          stream.emit('connected_1', { type: 'connected', payload: { schema: 2, cursor: '150' } })
          stream.emit('resync_1', { type: 'workspace.resync_required' })
          stream.fail()
        }
        await settle(1000)
      }
      expect(attempts).toEqual([0, 1, 3, 7])
      tab.dispose()
      random.mockRestore()
    })
  })

  it('a single tab opens one stream with the stored cursor and behaves like before', async () => {
    cursors.acme = 'evt_5'
    const tab = openTab()
    await settle()
    expect(FakeStream.live()).toHaveLength(1)
    expect(FakeStream.all[0].url).toBe('/api/realtime/events?workspace=acme&since=evt_5')
    expect(tab.roles).toEqual(['leader'])
    FakeStream.all[0].open()
    FakeStream.all[0].emit('connected_1', { type: 'connected' })
    FakeStream.all[0].emit('evt_6', { type: 'issue.updated', aggregateId: 'i1' })
    expect(tab.status.at(-1)).toBe(true)
    expect(types(tab)).toEqual(['connected', 'issue.updated'])
    expect(tab.messages[1].lastEventId).toBe('evt_6')
    tab.dispose()
    expect(FakeStream.live()).toHaveLength(0)
  })

  it('elects one leader across eight tabs and keeps exactly one stream', async () => {
    const tabs = Array.from({ length: 8 }, () => openTab())
    await settle(50)
    expect(FakeStream.live()).toHaveLength(1)
    expect(tabs.filter(tab => tab.roles.includes('leader'))).toHaveLength(1)
    expect(locks!.holderCount()).toBe(1)
    tabs.forEach(tab => tab.dispose())
    await settle()
    expect(FakeStream.live()).toHaveLength(0)
  })

  describe('Issues and Projects in the same workspace', () => {
    const issues = { stored: '10', localCursor: '10' }
    const projects = { schema: QUERY_WINDOW_STREAM_SCHEMA, stored: '100', localCursor: '10' }
    const owners = (tabs: Tab[]) => tabs.filter(tab => tab.roles.at(-1) === 'leader')
    const deliveries = (tab: Tab) => tab.messages.map(message => JSON.parse(message.data))
      .filter(event => event.seq).map(event => `${event.type}:${event.seq}`)

    it.each([true, false])('delivers changes only on their own counter (retained=%s)', async retained => {
      const localCursor = retained ? '10' : undefined
      const first = openTab({ ...issues, localCursor })
      const second = openTab({ ...projects, localCursor })
      try {
        await settle()
        const streams = FakeStream.live()
        for (const stream of streams) stream.open()
        streams[0].emit('11', { type: 'issue.updated', seq: 11 })
        streams[0].emit('12', { type: 'project.updated', seq: 12 })
        streams[0].emit('101', { type: 'comment.created', seq: 101 })
        streams[1]?.emit('101', { type: 'sync.delta', seq: 101 })
        await settle()
        expect(deliveries(first)).toEqual(['issue.updated:11', 'project.updated:12', 'comment.created:101'])
        expect({ streams: streams.length, projects: deliveries(second) }).toEqual({ streams: 2, projects: ['sync.delta:101'] })
      } finally { first.dispose(); second.dispose() }
    })

    it.each([QUERY_WINDOW_STREAM_SCHEMA, SYNC_V2_STREAM_SCHEMA])('promotes a journal follower at its applied position (schema %i)', async schema => {
      const first = openTab({ ...projects, schema })
      const second = openTab({ ...projects, schema })
      try {
        await settle()
        expect(owners([first, second])).toEqual([first])
        FakeStream.live()[0].emit('101', { type: 'sync.delta', seq: 101 })
        await settle()
        first.dispose()
        await settle()
        expect(owners([first, second])).toEqual([second])
        expect(FakeStream.live().map(stream => stream.url)).toEqual(['/api/realtime/events?workspace=acme&sync=2&since=101'])
      } finally { first.dispose(); second.dispose() }
    })

    const name = localStoreOwnerName({ viewerId: 'user-1', workspaceId: 'acme', workspaceKey: 'acme' })

    it('keeps receiving journal changes while the previous version owns the store', async () => {
      const old = new FakeChannel(bus, name)
      let release!: () => void
      const held = locks!.request(name, {}, () => new Promise<void>(resolve => { release = resolve }))
      const tab = openTab(projects)
      try {
        await settle()
        expect(owners([tab])).toHaveLength(0)
        old.postMessage({ k: 'msg', from: 'previous', data: JSON.stringify({ type: 'comment.created', seq: 101 }), lastEventId: '101' })
        FakeStream.live()[0]?.emit('101', { type: 'sync.delta', seq: 101 })
        await settle()
        expect(deliveries(tab)).toEqual(['sync.delta:101'])
        release()
        await held
        await settle()
        expect(owners([tab])).toEqual([tab])
        expect(FakeStream.all).toHaveLength(1)
      } finally { release(); old.close(); tab.dispose() }
    })

    it('waits behind an existing older leader while all three counters run', async () => {
      const roles: string[] = []
      const deliveries: RealtimeMessage[] = []
      const close = connectPrevious({
        workspaceKey: 'acme', userId: 'user-1', cursor: () => '10',
        localStore: { name, cursor: async () => '10', onDisconnect() {} },
        url: since => '/events?since=' + since, onStatus() {}, onRole: role => roles.push(role),
        onMessage(message, ack) { deliveries.push(message); ack() },
        env: { locks, createChannel: key => new FakeChannel(bus, key), createStream: url => new FakeStream(url) },
      })
      await settle()
      FakeStream.live()[0].open()
      const tabs = [projects, issues, { ...projects, schema: SYNC_V2_STREAM_SCHEMA }]
        .map(options => openTab({ ...options, workspaceId: 'acme' }))
      try {
        await settle(65_000)
        expect(FakeStream.live()).toHaveLength(4)
        expect(roles).toEqual(['leader'])
        expect(deliveries).toEqual([])
        expect(owners(tabs)).toHaveLength(0)
        close()
        await settle()
        expect(FakeStream.live()).toHaveLength(3)
        expect(owners(tabs)).toEqual([tabs[1]])
      } finally { close(); tabs.forEach(tab => tab.dispose()) }
    })

    it('keeps the current writer when an earlier stream continues sending data', async () => {
      const row = openTab(issues)
      const list = openTab(projects)
      const old = new FakeChannel(bus, name)
      try {
        await settle()
        for (const k of ['status', 'msg', 'msg', 'msg']) {
          old.postMessage({ k, from: 'previous', data: '{}', lastEventId: '' })
          await settle()
        }
        expect([...row.roles, ...list.roles].filter(role => role === 'leader')).toHaveLength(1)
        expect(owners([row, list])).toEqual([row])
      } finally { old.close(); row.dispose(); list.dispose() }
    })

    it('announces an issue view only after its asynchronous lock request is queued', async () => {
      const list = openTab(projects)
      await settle()
      const request = locks!.request.bind(locks!)
      let delay = true
      vi.spyOn(locks!, 'request').mockImplementation((key, options, callback) => {
        if (delay && key === name && options.ifAvailable) {
          delay = false
          return request(key, options, lock => new Promise<void>(resolve => {
            setTimeout(() => resolve(callback(lock)), 100)
          }))
        }
        return request(key, options, callback)
      })
      const row = openTab(issues)
      try {
        await settle(200)
        expect(owners([row, list])).toEqual([row])
        expect(list.roles.filter(role => role === 'leader')).toHaveLength(1)
      } finally { row.dispose(); list.dispose() }
    })

    it('waits for an older tab to lead or for its three-second grace period', async () => {
      const first = openTab(projects)
      const second = openTab(projects)
      const old = new FakeChannel(bus, name)
      const messages: unknown[] = []
      old.onmessage = ({ data }) => messages.push(data)
      try {
        old.postMessage({ k: 'hello', from: 'previous' })
        await settle(2999)
        expect(owners([first, second])).toHaveLength(0)
        expect(locks!.holderCount()).toBe(1)
        await settle(1)
        expect(owners([first, second])).toHaveLength(1)
        FakeStream.live()[0].emit('101', { type: 'sync.delta', seq: 101 })
        await settle(30_000)
        expect(messages).toEqual([])
      } finally { first.dispose(); second.dispose(); old.close() }
    })

    async function previousTab(page: string, mixed: boolean, replay = '') {
      const resource = page === 'document' || page === 'members'
      const journal = page === 'projects'
      const tabs = mixed ? [openTab(projects), openTab(projects)] : []
      const core = makeBootstrap()
      const client = new SyncClient({
        schema: 2, core, workspaceId: core.workspace.id, viewerId: core.viewer.id,
        authzEpoch: 'epoch', head: '11', capabilities: ['resource-windows'], collections: {},
      }, core.workspace.urlKey)
      const reset = vi.spyOn(client, 'requestReset')
      const clear = vi.fn()
      client.subscribe(() => { if (client.disposed) clear(null) })
      const roles: string[] = []
      const resync: string[] = []
      const streams: FakeStream[] = []
      const close = connectPrevious({
        workspaceKey: 'acme', userId: 'user-1', schema: journal ? SYNC_V2_STREAM_SCHEMA : APPLIED_CURSOR_SCHEMA,
        localStore: { name, cursor: async () => '10', onDisconnect() {} },
        cursor: () => journal ? '100' : resource || page === 'issues' ? '11' : undefined,
        url: since => '/events?since=' + since, onStatus() {}, onRole: role => roles.push(role),
        onMessage(message, ack) {
          const { type } = JSON.parse(message.data)
          if (type === 'resync' || type === 'workspace.resync_required') resync.push(type)
          // The resource-window handler checks a joining follower's baseline
          // and requests a reset on an ordinary resync or replayed issue.
          if (resource && !message.followerBaseline && type !== 'connected') client.requestReset()
          ack()
        },
        env: {
          locks, createChannel: key => new FakeChannel(bus, key),
          createStream(url) { const stream = new FakeStream(url); streams.push(stream); return stream },
        },
      })
      try {
        await settle()
        const stream = streams[0]
        stream?.open()
        if (replay && stream?.url.endsWith('since=10')) stream.emit('11', { type: replay, seq: 11 })
        await settle(65_000)
        expect(resync).toEqual(replay === 'workspace.resync_required' && mixed ? [replay] : [])
        expect(streams).toHaveLength(1)
        expect(roles.at(-1)).toBe('leader')
        expect(owners(tabs)).toHaveLength(0)
        close()
        await settle()
        if (mixed) expect(owners(tabs)).toHaveLength(1)
        return { resets: reset.mock.calls.length, clears: clear.mock.calls.length }
      } finally {
        close()
        client.dispose()
        tabs.forEach(tab => tab.dispose())
        await settle()
      }
    }

    it.each(['document', 'members', 'project detail', 'projects', 'issues', 'inbox'])('keeps an older %s tab quiet through handoff', async page => {
      const alone = await previousTab(page, false)
      expect(alone).toEqual({ resets: 0, clears: 0 })
      expect(await previousTab(page, true)).toEqual(alone)
    })

    it.each(['issue.updated', 'workspace.resync_required'])('allows one reset for %s replayed on promotion', async replay => {
      for (const page of ['document', 'members']) {
        expect(await previousTab(page, false, replay)).toEqual({ resets: 0, clears: 0 })
        expect(await previousTab(page, true, replay)).toEqual({ resets: 1, clears: 1 })
      }
    })

    it('releases both locks when frozen and rejoins without advancing the stopped tab', async () => {
      const listen = vi.spyOn(document, 'addEventListener')
      const first = openTab(projects)
      const lifecycle = (type: string) => {
        const handler = listen.mock.calls.find(call => call[0] === type)?.[1]
        if (typeof handler === 'function') handler.call(document, new Event(type))
      }
      const second = openTab(projects)
      try {
        await settle()
        const stream = FakeStream.live()[0]
        stream.emit('101', { type: 'sync.delta', seq: 101 })
        await settle()
        lifecycle('freeze')
        await settle()
        expect(stream.closed).toBe(true)
        expect(owners([first, second])).toEqual([second])
        const next = FakeStream.live()[0]
        expect(next.url).toContain('since=101')
        next.emit('102', { type: 'sync.delta', seq: 102 })
        await settle()
        expect(deliveries(first)).toEqual(['sync.delta:101'])
        lifecycle('resume')
        await settle()
        expect(owners([first, second])).toEqual([second])
        expect(FakeStream.live()).toEqual([next])
        expect(deliveries(first)).toEqual(['sync.delta:101', 'sync.delta:102'])
      } finally { listen.mockRestore(); first.dispose(); second.dispose() }
    })

    it('retries when the winning claimant freezes before sending its first heartbeat', async () => {
      const tab = openTab({ ...projects, useLocks: false })
      const rival = new FakeChannel(bus, realtimeChannelName('acme', 'user-1', projects.schema))
      try {
        await settle(310)
        rival.postMessage({ k: 'claim', from: '000' })
        rival.close()
        await settle(4500)
        expect(FakeStream.live()).toHaveLength(1)
      } finally { tab.dispose() }
    })

    it('releases both roles after lock theft and queues for promotion again', async () => {
      const first = openTab(projects)
      const second = openTab(projects)
      try {
        await settle()
        const stream = FakeStream.live()[0]
        locks!.steal(realtimeChannelName('acme', 'user-1', projects.schema))
        locks!.steal(localStoreOwnerName({ viewerId: 'user-1', workspaceId: 'acme', workspaceKey: 'acme' }))
        await settle()
        expect(stream.closed).toBe(true)
        await settle(1000)
        expect(FakeStream.live()).toHaveLength(1)
        expect(owners([first, second])).toEqual([second])
        second.dispose()
        await settle(1000)
        expect(FakeStream.live()).toHaveLength(1)
        expect(owners([first])).toEqual([first])
      } finally { first.dispose(); second.dispose() }
    })

    it('keeps one local writer when Web Locks are unavailable', async () => {
      const list = openTab({ ...projects, useLocks: false })
      await settle(1000)
      expect(owners([list])).toEqual([list])
      const row = openTab({ ...issues, useLocks: false })
      const peer = openTab({ ...projects, useLocks: false })
      try {
        await settle(2000)
        expect(owners([list, row, peer])).toEqual([row])
        expect(FakeStream.live()).toHaveLength(2)
        row.dispose()
        await settle(2000)
        expect(owners([list, row, peer])).toHaveLength(1)
        expect(FakeStream.live()).toHaveLength(1)
      } finally { list.dispose(); row.dispose(); peer.dispose() }
    })

    it('yields a storage lease only once when an Issues tab joins two Projects tabs', async () => {
      const first = openTab({ ...projects, useLocks: false })
      const second = openTab({ ...projects, useLocks: false })
      await settle(1000)
      const row = openTab({ ...issues, useLocks: false })
      const tabs = [first, second, row]
      try {
        // Let the two projected tabs check a released lease before Issues.
        for (let i = 0; i < 10; i++) {
          await settle(200)
          window.dispatchEvent(new StorageEvent('storage', { key: name + ':lease' }))
        }
        expect(tabs.flatMap(tab => tab.roles).filter(role => role === 'leader')).toHaveLength(2)
        expect(owners(tabs)).toEqual([row])
      } finally { tabs.forEach(tab => tab.dispose()) }
    })

    it('drops queued requests on sign-out and restores only the current workspace on page show', async () => {
      const first = openTab(projects)
      const waiting = openTab(projects)
      await settle()
      waiting.dispose()
      first.dispose()
      const next = openTab({ ...projects, workspace: 'other' })
      try {
        await settle()
        expect(locks!.holderCount()).toBe(2)
        FakeStream.live()[0].emit('101', { type: 'sync.delta', seq: 101 })
        window.dispatchEvent(new Event('pagehide'))
        await settle()
        expect(locks!.holderCount()).toBe(0)
        expect(FakeStream.live()).toHaveLength(0)
        window.dispatchEvent(new Event('pageshow'))
        await settle()
        expect(owners([first, waiting, next])).toEqual([next])
        expect(FakeStream.live().map(stream => stream.url)).toEqual(['/api/realtime/events?workspace=other&sync=2&since=101'])
      } finally { next.dispose() }
    })

    it('shares two connections and one local writer across five tabs of each kind', async () => {
      const lists = Array.from({ length: 5 }, () => openTab(projects))
      const rows = Array.from({ length: 5 }, () => openTab(issues))
      const tabs = [...lists, ...rows]
      try {
        await settle()
        expect(FakeStream.live()).toHaveLength(2)
        expect(owners(tabs)).toHaveLength(1)
        expect(owners(rows)).toHaveLength(1)
        const [journal, domain] = FakeStream.live()
        journal.emit('101', { type: 'sync.delta', seq: 101 })
        domain.emit('11', { type: 'issue.updated', seq: 11 })
        await settle()
        for (const tab of lists) expect(deliveries(tab)).toEqual(['sync.delta:101'])
        for (const tab of rows) expect(deliveries(tab)).toEqual(['issue.updated:11'])
        rows.forEach(tab => tab.dispose())
        await settle()
        expect(owners(lists)).toHaveLength(1)
        expect(FakeStream.live()).toEqual([journal])
      } finally { tabs.forEach(tab => tab.dispose()) }
    })
  })

  it('opens without a cursor when only a different tab has a checkpoint', async () => {
    const tab = openTab({ localCursor: '9' })
    try {
      await settle()
      expect(FakeStream.live()[0].url).not.toContain('since=')
      FakeStream.live()[0].open()
      expect(types(tab)).toEqual(['resync'])
    } finally { tab.dispose() }
  })

  it('keeps the follower’s own baseline on promotion even with a newer store cursor', async () => {
    const owner = openTab({ stored: '8', localCursor: '9' })
    const follower = openTab({ stored: '7', localCursor: '9' })
    await settle()
    expect(owner.roles).toEqual(['leader'])
    expect(follower.roles).toEqual(['follower'])
    expect(FakeStream.live().map(stream => stream.url)).toEqual(['/api/realtime/events?workspace=acme&since=8'])
    owner.dispose()
    await settle()
    expect(follower.roles).toEqual(['follower', 'leader'])
    expect(FakeStream.live().map(stream => stream.url)).toEqual(['/api/realtime/events?workspace=acme&since=7'])
    follower.dispose()
  })

  it('fans every event out to all tabs, including the leader, with identical payloads', async () => {
    const tabs = Array.from({ length: 4 }, () => openTab())
    await settle()
    const stream = FakeStream.live()[0]
    stream.open()
    stream.emit('evt_1', { type: 'issue.updated', aggregateId: 'i1', clientId: 'tab-a' })
    stream.emit('evt_2', { type: 'comment.created', aggregateId: 'i1' })
    await settle()
    for (const tab of tabs) {
      expect(types(tab)).toEqual(['resync', 'issue.updated', 'comment.created'])
      expect(tab.messages.map(message => message.lastEventId)).toEqual(['', 'evt_1', 'evt_2'])
      expect(JSON.parse(tab.messages[1].data).clientId).toBe('tab-a')
      expect(tab.status.at(-1)).toBe(true)
    }
    tabs.forEach(tab => tab.dispose())
  })

  it('keeps the last roster off a new tab while the stream is disconnected', async () => {
    const first = openTab()
    await settle()
    const stream = FakeStream.live()[0]
    stream.open()
    stream.emit('connected_9', { type: 'connected', payload: { presence: [{ clientId: 'a' }] } })
    stream.fail()
    const late = openTab()
    await settle()
    expect(late.status.at(-1)).toBe(false)
    expect(late.messages.map(message => message.lastEventId)).not.toContain('connected_9')
    late.dispose()
    first.dispose()
  })

  it('a late tab joins as a follower and receives presence, status and recent events', async () => {
    const first = openTab()
    await settle()
    const stream = FakeStream.live()[0]
    stream.open()
    stream.emit('connected_9', { type: 'connected', payload: { presence: [{ clientId: 'a' }] } })
    stream.emit('evt_1', { type: 'issue.updated', aggregateId: 'i1' })
    stream.emit('presence_1', { type: 'presence.updated', payload: { presence: [{ clientId: 'a' }, { clientId: 'b' }] } })
    await settle(10_000)
    stream.emit('evt_2', { type: 'issue.updated', aggregateId: 'i2' })
    await settle()

    const late = openTab()
    await settle()
    expect(FakeStream.live()).toHaveLength(1)
    expect(late.roles).toEqual([])
    expect(late.status.at(-1)).toBe(true)
    const ids = late.messages.map(message => message.lastEventId)
    expect(types(late)).toEqual(['resync', 'presence.updated', 'issue.updated', 'issue.updated'])
    expect(ids).toEqual(['', 'presence_1', 'evt_1', 'evt_2'])
    expect(late.messages.map(message => message.followerBaseline)).toEqual([true, undefined, undefined, undefined])
    expect(first.messages.some(message => message.followerBaseline)).toBe(false)
    // The existing leader and followers do not receive the replay twice.
    expect(first.messages.filter(message => message.lastEventId === 'evt_1')).toHaveLength(1)

    // A new tab recovers its baseline and receives only the live roster.
    await settle(SHARED_REPLAY_WINDOW_MS + 1)
    const later = openTab()
    await settle()
    expect(later.messages.map(message => message.lastEventId)).toEqual(['', 'presence_1'])
    ;[first, late, later].forEach(tab => tab.dispose())
  })

  it('promotes a follower within two seconds when the leader closes and resumes from the shared cursor', async () => {
    const leader = openTab()
    await settle()
    const follower = openTab()
    const other = openTab()
    await settle()
    const stream = FakeStream.live()[0]
    stream.open()
    stream.emit('evt_1', { type: 'issue.updated', aggregateId: 'i1' })
    stream.emit('connected_x', { type: 'connected' })
    await settle()

    leader.dispose()
    await settle(100)
    const live = FakeStream.live()
    expect(live).toHaveLength(1)
    expect(live[0]).not.toBe(stream)
    // The handshake id is not a resume point; the last real event id is.
    expect(live[0].url).toContain('since=evt_1')
    expect(follower.roles.concat(other.roles).filter(role => role === 'leader')).toHaveLength(1)
    // Subscribers see a disconnect until the new leader is open.
    expect(follower.status.at(-1)).toBe(false)
    live[0].open()
    await settle()
    expect(follower.status.at(-1)).toBe(true)
    expect(other.status.at(-1)).toBe(true)

    live[0].emit('evt_2', { type: 'issue.updated', aggregateId: 'i1' })
    await settle()
    expect(follower.messages.at(-1)?.lastEventId).toBe('evt_2')
    expect(other.messages.at(-1)?.lastEventId).toBe('evt_2')
    ;[follower, other].forEach(tab => tab.dispose())
  })

  it('failover with no resumable cursor asks every tab to resync', async () => {
    const leader = openTab()
    await settle()
    const follower = openTab()
    const other = openTab()
    await settle()
    FakeStream.live()[0].open()
    FakeStream.live()[0].emit('connected_1', { type: 'connected' })
    await settle()
    leader.crash()
    await settle(100)
    FakeStream.live()[0].open()
    await settle()
    const resyncCounts = [follower, other].map(tab => types(tab).filter(type => type === 'resync').length)
    expect(resyncCounts).toEqual([2, 2])
    expect(FakeStream.live()).toHaveLength(1)
    ;[follower, other].forEach(tab => tab.dispose())
  })

  it('does not resync on failover when the leader never delivered anything to followers', async () => {
    const leader = openTab()
    await settle()
    const follower = openTab()
    await settle()
    leader.dispose()
    await settle(100)
    expect(types(follower)).toEqual([])
    follower.dispose()
  })

  it('a quiet stream is reconnected once for all tabs, and the resync the server answers with reaches every tab', async () => {
    const tabs = Array.from({ length: 3 }, () => openTab())
    await settle()
    const first = FakeStream.live()[0]
    first.open()
    first.emit('evt_1', { type: 'issue.updated', aggregateId: 'i1' })
    first.sendKeepalive()
    await settle()
    // The server went away behind a proxy that keeps the connection: no error, no keepalives.
    await settle(STALE_STREAM_MS + 5_000)
    expect(first.closed).toBe(true)
    for (const tab of tabs) expect(tab.status.at(-1)).toBe(false)
    await settle(1_000)
    // Only the leader opened a new stream, once, from the shared cursor; followers hold no timer of their own.
    expect(FakeStream.all).toHaveLength(2)
    const second = FakeStream.live()[0]
    expect(second.url).toContain('since=evt_1')
    second.open()
    // The restarted server no longer has the cursor in its replay window.
    second.emit('resync_1', { type: 'workspace.resync_required' })
    // A healthy stream keeps sending keepalives and stays open. (One that goes
    // quiet before its first is reconnected too: see the keepalive tests below.)
    for (let i = 0; i < 6; i++) { await settle(15_000); second.sendKeepalive() }
    for (const tab of tabs) {
      expect(tab.status.at(-1)).toBe(true)
      expect(types(tab).filter(type => type === 'workspace.resync_required')).toHaveLength(1)
    }
    expect(FakeStream.all).toHaveLength(2)
    tabs.forEach(tab => tab.dispose())
  })

  it('spreads the reconnects of clients that lost their streams together', async () => {
    const waits: number[] = []
    for (const random of [0, 0.5, 0.999]) {
      const spy = vi.spyOn(Math, 'random').mockReturnValue(random)
      const dispose = connectSharedRealtime({
        workspaceKey: 'acme', userId: 'u',
        url: () => '/api/realtime/events?workspace=acme',
        onMessage: () => undefined, onStatus: () => undefined,
        env: { locks: undefined, createChannel: () => undefined, createStream: url => new FakeStream(url) },
      })
      for (const longest of [1_000, 2_000, 4_000, 8_000, 15_000, 15_000]) {
        FakeStream.live()[0].fail()
        let waited = 0
        for (; !FakeStream.live().length; waited += 50) await settle(50)
        expect(waited).toBeGreaterThanOrEqual(longest / 2)
        expect(waited).toBeLessThanOrEqual(longest)
        if (longest === 1_000) waits.push(waited)
      }
      dispose()
      spy.mockRestore()
    }
    expect(waits).toEqual([500, 750, 1_000])
  })

  it('a leader reconnects itself with the latest cursor and backs off', async () => {
    // The shortest possible second wait ends exactly at the one-second check.
    const random = vi.spyOn(Math, 'random').mockReturnValue(0.5)
    const tab = openTab()
    await settle()
    const stream = FakeStream.live()[0]
    stream.open()
    stream.emit('evt_3', { type: 'issue.updated', aggregateId: 'i1' })
    stream.emit('connected_2', { type: 'connected' })
    stream.fail()
    expect(stream.closed).toBe(true)
    expect(tab.status.at(-1)).toBe(false)
    await settle(1_000)
    const second = FakeStream.live()[0]
    expect(second.url).toContain('since=evt_3')
    second.fail()
    await settle(1_000)
    expect(FakeStream.live()).toHaveLength(0)
    await settle(1_000)
    expect(FakeStream.live()).toHaveLength(1)
    tab.dispose()
    random.mockRestore()
  })

  it.each([true, false])('separates tabs by workspace ID at the same address (locks %s)', async useLocks => {
    const a = openTab({ workspaceId: 'first', useLocks })
    const b = openTab({ workspaceId: 'second', useLocks })
    await settle(1000)
    expect(FakeStream.live()).toHaveLength(2)
    FakeStream.live()[0].open()
    FakeStream.live()[0].emit('evt_1', { type: 'issue.created' })
    await settle()
    expect([types(a), types(b)].filter(list => list.includes('issue.created'))).toHaveLength(1)
    a.dispose()
    b.dispose()
  })

  it('keeps separate streams for different workspaces and different users', async () => {
    const a = openTab({ workspace: 'acme' })
    const b = openTab({ workspace: 'globex' })
    const c = openTab({ workspace: 'acme', user: 'user-2' })
    await settle(50)
    expect(FakeStream.live()).toHaveLength(3)
    FakeStream.live()[0].open()
    FakeStream.live()[0].emit('evt_1', { type: 'issue.updated' })
    await settle()
    expect([a, b, c].map(types)).toEqual([['resync', 'issue.updated'], [], []])
    ;[a, b, c].forEach(tab => tab.dispose())
  })

  it('a workspace switch releases the old stream and the old lock', async () => {
    const first = openTab({ workspace: 'acme' })
    await settle()
    const peer = openTab({ workspace: 'acme' })
    await settle()
    first.dispose()
    const switched = openTab({ workspace: 'globex' })
    await settle(100)
    // peer took over acme, the switching tab leads globex.
    expect(FakeStream.live().map(stream => stream.url).sort()).toEqual([
      '/api/realtime/events?workspace=acme',
      '/api/realtime/events?workspace=globex',
    ])
    peer.dispose()
    switched.dispose()
    await settle()
    expect(FakeStream.live()).toHaveLength(0)
    expect(locks!.holderCount()).toBe(0)
  })

  it('a tab disposed while still waiting for the lock never opens a stream', async () => {
    const leader = openTab()
    await settle()
    const waiting = openTab()
    await settle()
    waiting.dispose()
    leader.dispose()
    await settle(100)
    expect(FakeStream.live()).toHaveLength(0)
  })

  it('without BroadcastChannel it keeps a private stream like a lone tab', async () => {
    const events: RealtimeMessage[] = []
    const dispose = connectSharedRealtime({
      workspaceKey: 'acme', userId: 'u',
      url: () => '/api/realtime/events?workspace=acme',
      onMessage: message => events.push(message), onStatus: () => undefined,
      env: { locks: undefined, createChannel: () => undefined, createStream: url => new FakeStream(url) },
    })
    expect(FakeStream.live()).toHaveLength(1)
    FakeStream.live()[0].emit('evt_1', { type: 'issue.updated' })
    expect(events.map(message => JSON.parse(message.data).type)).toEqual(['resync', 'issue.updated'])
    dispose()
    expect(FakeStream.live()).toHaveLength(0)
  })

  it('reconnects with its cursor when a stream that sent keepalives goes quiet', async () => {
    class KeepaliveStream extends FakeStream {
      keepalive?: () => void
      addEventListener(type: 'keepalive', listener: () => void) { if (type === 'keepalive') this.keepalive = listener }
    }
    const status: boolean[] = []
    const dispose = connectSharedRealtime({
      workspaceKey: 'acme', userId: 'u',
      url: cursor => `/api/realtime/events?workspace=acme${cursor ? `&since=${cursor}` : ''}`,
      onMessage: (_message, acknowledge) => acknowledge(), onStatus: connected => status.push(connected),
      env: { locks: undefined, createChannel: () => undefined, createStream: url => new KeepaliveStream(url) },
    })
    const first = FakeStream.live()[0] as KeepaliveStream
    first.open()
    first.emit('evt_1', { type: 'issue.updated' })
    // Keepalives every 15 seconds keep it open.
    for (let i = 0; i < 6; i++) { await vi.advanceTimersByTimeAsync(15_000); first.keepalive?.() }
    expect(first.closed).toBe(false)
    // Then silence: closed after STALE_STREAM_MS and reopened from the cursor.
    await vi.advanceTimersByTimeAsync(STALE_STREAM_MS + 6_000)
    expect(first.closed).toBe(true)
    expect(status.at(-1)).toBe(false)
    await vi.advanceTimersByTimeAsync(1_000)
    const live = FakeStream.live()
    expect(live).toHaveLength(1)
    expect(live[0].url).toBe('/api/realtime/events?workspace=acme&since=evt_1')
    // The reconnected stream goes quiet before its first keepalive (the API
    // went away again behind a proxy that kept the connection): still reopened.
    const second = live[0] as KeepaliveStream
    second.open()
    second.emit('evt_2', { type: 'issue.updated' })
    await vi.advanceTimersByTimeAsync(STALE_STREAM_MS + 6_000)
    expect(second.closed).toBe(true)
    await vi.advanceTimersByTimeAsync(2_000)
    expect(FakeStream.live().map(stream => stream.url)).toEqual(['/api/realtime/events?workspace=acme&since=evt_2'])
    dispose()
  })

  it.each(['opening', 'open', 'connected'])('replaces a silent %s stream once for all tabs before the first keepalive', async phase => {
    const tabs = [openTab(), openTab()]
    await settle()
    const first = FakeStream.live()[0]
    if (phase === 'open') first.open()
    if (phase === 'connected') {
      first.open()
      first.emit('connected_1', { type: 'connected' })
    }
    await settle(phase === 'connected' ? STALE_STREAM_MS : 90_000)
    expect(first.closed).toBe(false)
    await settle(6_000)
    expect(first.closed).toBe(true)
    expect(FakeStream.all).toHaveLength(2)
    expect(FakeStream.live()).toHaveLength(1)
    FakeStream.live()[0].open()
    await settle()
    for (const tab of tabs) {
      expect(tab.status.at(-1)).toBe(true)
      tab.dispose()
    }
  })

  it('resets a failed opening delay after a successful open', async () => {
    const random = vi.spyOn(Math, 'random').mockReturnValue(1)
    const tab = openTab({ stored: '42' })
    try {
      await settle()
      FakeStream.live()[0].fail()
      await settle(1000)
      FakeStream.live()[0].open()
      FakeStream.live()[0].fail()
      await settle(1000)
      expect(FakeStream.live()).toHaveLength(1)
    } finally { tab.dispose(); random.mockRestore() }
  })

  it('resumes immediately once after a clock jump with the applied cursor', async () => {
    const tab = openTab({ stored: '42' })
    await settle()
    const first = FakeStream.live()[0]
    first.open()
    first.emit('43', { type: 'issue.updated' })
    await settle()
    vi.setSystemTime(Date.now() + 120_000)
    await settle(5000)
    expect(FakeStream.live()[0]?.url).toContain('since=43')
    FakeStream.live()[0].open()
    await settle(2000)
    expect(FakeStream.all).toHaveLength(2)
    expect(types(tab)).not.toContain('resync')
    tab.dispose()
  })

  it('keeps an active stream open without named keepalive events', async () => {
    const dispose = connectSharedRealtime({
      workspaceKey: 'acme', userId: 'u',
      url: () => '/api/realtime/events?workspace=acme',
      onMessage: () => undefined, onStatus: () => undefined,
      env: { locks: undefined, createChannel: () => undefined, createStream: url => new FakeStream(url) },
    })
    FakeStream.live()[0].open()
    for (let i = 0; i < 30; i++) {
      await vi.advanceTimersByTimeAsync(15_000)
      FakeStream.all[0].emit(String(i + 1), { type: 'issue.updated' })
    }
    expect(FakeStream.all).toHaveLength(1)
    expect(FakeStream.all[0].closed).toBe(false)
    dispose()
  })

  describe('heartbeat election (no Web Locks)', () => {
    it('elects a single leader and fans out events', async () => {
      const tabs = Array.from({ length: 5 }, () => openTab({ useLocks: false }))
      await settle(1_000)
      expect(FakeStream.live()).toHaveLength(1)
      FakeStream.live()[0].open()
      FakeStream.live()[0].emit('evt_1', { type: 'issue.updated' })
      await settle()
      tabs.forEach(tab => expect(tab.messages.map(message => message.lastEventId)).toEqual(['', 'evt_1']))
      tabs.forEach(tab => tab.dispose())
    })

    it('fails over within about two seconds when the leader crashes', async () => {
      const tabs = Array.from({ length: 3 }, () => openTab({ useLocks: false }))
      await settle(1_000)
      const stream = FakeStream.live()[0]
      stream.open()
      stream.emit('evt_1', { type: 'issue.updated' })
      await settle()
      const leader = tabs.find(tab => tab.roles.includes('leader'))!
      leader.crash()
      expect(FakeStream.live()).toHaveLength(0)
      await settle(2_600)
      const live = FakeStream.live()
      expect(live).toHaveLength(1)
      expect(live[0].url).toContain('since=evt_1')
      tabs.filter(tab => tab !== leader).forEach(tab => tab.dispose())
    })

    it('a gracefully closing leader hands over without waiting for the heartbeat timeout', async () => {
      const tabs = Array.from({ length: 3 }, () => openTab({ useLocks: false }))
      await settle(1_000)
      const leader = tabs.find(tab => tab.roles.includes('leader'))!
      leader.dispose()
      await settle(500)
      expect(FakeStream.live()).toHaveLength(1)
      tabs.filter(tab => tab !== leader).forEach(tab => tab.dispose())
    })
  })
})
