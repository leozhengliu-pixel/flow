import { afterEach, describe, expect, it, vi } from 'vitest'
import { makeBootstrap } from '@/test/fixtures'
import * as store from './local-store-db'
import { connectLocalOutbox, queueDurableIssueEdit } from './local-store-outbox'
import { applyLocalIssueView } from './local-store-model'
import * as notices from './local-store-notice'
import * as resume from './local-store-resume'
import { createLocalStoreShadow } from './local-store-shadow'

describe('retained issues during a web update', () => {
  afterEach(() => {
    vi.useRealTimers()
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
  })

  function workspace() {
    vi.useFakeTimers()
    const data = makeBootstrap()
    const meta: store.LocalMeta = {
      viewerId: data.viewer.id, workspaceId: data.workspace.id, workspaceKey: data.workspace.urlKey,
      authzEpoch: '2', head: '17', schema: 2, build: 'fixture', baseline: 'saved',
      bootstrapAt: 0, lastAccessAt: 0, fullCollections: ['issue'], bytes: 0,
      resume: { schema: 2, revision: '4:18', eventCursor: '12', issueCount: 0, issueFingerprint: 0 },
    }
    const stamp = { revision: '4:19', eventCursor: '13' }
    const db = {
      valid: true, close() {}, shareSliceReads() {}, rememberHead() {},
      readMeta: async () => meta, readIssueChunk: async () => [],
      writeWithinBudget: async (_growth: number, write: (budget: number) => Promise<store.LocalMeta>) => write(1024),
      applyIssues: vi.fn(async () => ({ ...meta, head: '18', resume: { ...meta.resume!, ...stamp, issueCount: 1 } })),
    }
    vi.spyOn(store, 'hasLocalStore').mockReturnValue(true)
    vi.spyOn(store.LocalStoreDB, 'openRetained').mockResolvedValue(db as unknown as store.LocalStoreDB)
    vi.stubGlobal('fetch', async () => Response.json({
      ...stamp, authzEpoch: '2', head: '18', next: '18', hasMore: false, resyncRequired: false,
      transactions: [{
        seq: '18', txId: 'added', invalidations: [], removals: [],
        upserts: [{ key: { kind: 'issues', id: 'new' }, version: '1', projection: 'summary',
          data: { id: 'new', title: 'New issue', isSummary: true, team: { id: 'team' }, state: { id: 'state' } } }],
      }],
    }))
    const update = vi.fn()
    const reset = vi.fn()
    const shadow = createLocalStoreShadow(reset, update)
    return { data, meta, db, update, shadow, reset }
  }

  function list(owner = false) {
    const result = workspace()
    const { data, meta, shadow } = result
    vi.spyOn(resume, 'localStoreLoadedWorkspace').mockReturnValue({ checkpoint: meta, seeded: false })
    shadow.owner(meta.viewerId, meta.workspaceKey, owner)
    shadow.confirm(data)
    const notify = () => shadow.schedule(meta.viewerId, meta.workspaceKey)
    return { ...result, notify }
  }

  const removed = (archived = false) => {
    const record = { key: { kind: 'issues', id: 'new' }, version: '2' }
    return Response.json({
      authzEpoch: '2', head: '19', next: '19', hasMore: false, resyncRequired: false, revision: '4:20', eventCursor: '14',
      transactions: [{
        seq: '19', txId: 'gone', invalidations: [], removals: archived ? [] : [record],
        upserts: archived ? [{ ...record, projection: 'summary', data: { id: 'new', archivedAt: '2026-12-23' } }] : [],
      }],
    })
  }

  it.each([true, false])('reports a committed list cursor only after applying the checkpoint (owner %s)', async owner => {
    const { db, shadow, meta, notify } = list(owner)
    try {
      await vi.advanceTimersByTimeAsync(100)
      if (!owner) db.readMeta = async () => ({ ...meta, head: '18', resume: { ...meta.resume!, eventCursor: '13' } })
      Object.assign(db, { readIssueWorkspace: async () => ({ issues: [] }) })
      notify()
      expect(shadow.eventCursor(meta.baseline)).toBe('12')
      await vi.advanceTimersByTimeAsync(100)
      expect(shadow.eventCursor(meta.baseline)).toBe('13')
      expect(shadow.eventCursor('different')).toBeUndefined()
    } finally { shadow.stop() }
  })

  it.each(['ordinary', 'burst', 'forced', 'uncovered'])('shares the owner commit across ten retained lists (%s)', async mode => {
    const { meta, db, data, shadow } = workspace()
    const updates = Array.from({ length: 9 }, () => vi.fn())
    const followers = updates.map(update => createLocalStoreShadow(undefined, update))
    const tabs = [shadow, ...followers]
    const listeners = new Set<(notice: notices.LocalStoreNotice) => void>()
    vi.spyOn(notices, 'openLocalStoreNotices').mockImplementation((_scope, receive) => {
      listeners.add(receive)
      return { post: notice => listeners.forEach(listener => listener(notice)), close: () => { listeners.delete(receive) } }
    })
    vi.spyOn(resume, 'localStoreLoadedWorkspace').mockReturnValue({ checkpoint: meta, seeded: false })
    const eventCursor = mode === 'burst' ? '32' : '13'
    const final = { ...meta, head: '18', resume: { ...meta.resume!, revision: '4:19', eventCursor } }
    let disk = meta
    const original = fetch
    const reads = vi.fn(async () => mode === 'uncovered' ? removed() : disk === meta ? original('/') : Response.json({
      ...final.resume, authzEpoch: '2', head: '18', next: '18', transactions: [], hasMore: false, resyncRequired: false,
    }))
    vi.stubGlobal('fetch', reads)
    const notify = (seq: string, forced = false) => tabs.forEach(tab => tab.schedule(meta.viewerId, meta.workspaceKey, forced, seq))
    db.applyIssues.mockImplementation(async () => { disk = final; return final })
    let burst = false
    db.readMeta = async () => {
      if (burst) {
        burst = false
        for (let seq = 14; seq <= 32; seq++) notify(String(seq))
      }
      return disk
    }
    Object.assign(db, {
      readIssueWorkspace: async () => ({ issues: [] }),
      readCommittedIssues: async () => ({ meta: disk, changes: [] }),
    })
    try {
      for (const tab of tabs) {
        tab.owner(meta.viewerId, meta.workspaceKey, tab === shadow)
        tab.confirm(data)
      }
      await vi.advanceTimersByTimeAsync(100)
      if (mode === 'uncovered') {
        shadow.stop()
        notify('14', true)
        await vi.advanceTimersByTimeAsync(50)
        for (const update of updates) expect(update).toHaveBeenCalledExactlyOnceWith(meta, { changes: [{ kind: 'issue', id: 'new' }] })
        await vi.advanceTimersByTimeAsync(60_000)
        expect(reads).toHaveBeenCalledTimes(9)
        return
      }
      if (mode === 'forced') {
        shadow.schedule(meta.viewerId, meta.workspaceKey, true, '13')
        await vi.advanceTimersByTimeAsync(60)
        followers.forEach(tab => tab.schedule(meta.viewerId, meta.workspaceKey, true, '13'))
      } else {
        burst = mode === 'burst'
        if (burst) tabs.reverse()
        notify('13')
      }
      await vi.advanceTimersByTimeAsync(60_000)
      expect(tabs.map(tab => tab.eventCursor(meta.baseline))).toEqual(Array(10).fill(eventCursor))
      expect(reads).toHaveBeenCalledTimes(1)
    } finally { tabs.forEach(tab => tab.stop()) }
  })

  it('recovers an uncovered numbered event after the writer stops', async () => {
    const { shadow, meta, update } = list()
    try {
      shadow.schedule(meta.viewerId, meta.workspaceKey, false, '13')
      await vi.advanceTimersByTimeAsync(60_050)
      expect(update).toHaveBeenCalledTimes(1)
    } finally { shadow.stop() }
  })

  it('keeps a forced check without a position when an earlier event follows it', async () => {
    const { shadow, meta, update } = list()
    try {
      shadow.schedule(meta.viewerId, meta.workspaceKey, true)
      shadow.schedule(meta.viewerId, meta.workspaceKey, false, '12')
      await vi.advanceTimersByTimeAsync(50)
      expect(update).toHaveBeenCalledTimes(1)
    } finally { shadow.stop() }
  })

  it('still reconciles a withdrawal when the first server response is behind', async () => {
    const { shadow, meta, update } = list()
    try {
      shadow.schedule(meta.viewerId, meta.workspaceKey, true, '14')
      await vi.advanceTimersByTimeAsync(100)
      vi.stubGlobal('fetch', async () => removed())
      await vi.advanceTimersByTimeAsync(60_000)
      expect(update).toHaveBeenLastCalledWith(meta, { changes: [{ kind: 'issue', id: 'new' }] })
    } finally { shadow.stop() }
  })

  it('shows changes missed in the background on focus without a pending event', async () => {
    const { shadow, update } = list()
    try {
      window.dispatchEvent(new Event('focus'))
      await vi.advanceTimersByTimeAsync(100)
      expect(update).toHaveBeenCalledTimes(1)
      expect(applyLocalIssueView([], update.mock.calls[0][1].changes)[0].title).toBe('New issue')
    } finally { shadow.stop() }
  })

  it.each(['deleted', 'archived'])('drops the %s issue after the earlier wait ended', async reason => {
    const { shadow, update, notify } = list()
    try {
      notify()
      window.dispatchEvent(new Event('focus'))
      await vi.advanceTimersByTimeAsync(100)
      const issues = applyLocalIssueView([], update.mock.calls[0][1].changes)
      expect(issues).toHaveLength(1)
      vi.stubGlobal('fetch', async () => removed(reason === 'archived'))
      window.dispatchEvent(new Event('online'))
      await vi.advanceTimersByTimeAsync(100)
      expect(update).toHaveBeenCalledTimes(2)
      expect(applyLocalIssueView(issues, update.mock.calls[1][1].changes)).toEqual([])
    } finally { shadow.stop() }
  })

  it('discards an earlier read when an issue is unshared during verification', async () => {
    const { shadow, update, notify } = list()
    const old = fetch
    let finish!: () => void
    vi.stubGlobal('fetch', () => new Promise<Response>(resolve => { finish = () => resolve(old('/')) }))
    try {
      notify()
      window.dispatchEvent(new Event('focus'))
      await vi.advanceTimersByTimeAsync(100)
      vi.stubGlobal('fetch', async () => removed())
      notify()
      finish()
      await vi.advanceTimersByTimeAsync(150)
      expect(update.mock.calls.map(call => call[1].changes)).toEqual([[{ kind: 'issue', id: 'new' }]])
    } finally { shadow.stop() }
  })

  it('checks the later event when the owner only committed the first one', async () => {
    const { db, meta, shadow, notify, update } = list()
    try {
      notify()
      notify()
      db.readMeta = async () => ({ ...meta, head: '18' })
      Object.assign(db, { readIssueWorkspace: async () => ({ issues: [{ id: 'new' }] }) })
      vi.stubGlobal('fetch', async () => removed())
      await vi.advanceTimersByTimeAsync(60_100)
      expect(update.mock.calls.map(call => call[1])).toEqual([
        { issues: [{ id: 'new' }] }, { changes: [{ kind: 'issue', id: 'new' }] },
      ])
    } finally { shadow.stop() }
  })

  it('verifies an event that arrived while this tab was still the writer', async () => {
    const { shadow, meta, notify, update, db } = list(true)
    try {
      notify()
      shadow.owner(meta.viewerId, meta.workspaceKey, false)
      await vi.advanceTimersByTimeAsync(150)
      expect(update).toHaveBeenCalledTimes(1)
      expect(db.applyIssues).not.toHaveBeenCalled()
    } finally { shadow.stop() }
  })

  it('keeps the edit confirmation alive when a cached page reopens its database', async () => {
    const { db, meta, shadow, reset, update } = list(true)
    const { workspaceKey, authzEpoch } = meta
    vi.spyOn(store, 'retainedLocalAuthority').mockReturnValue({ workspaceKey, authzEpoch, token: 'saved' })
    vi.spyOn(resume, 'readLocalIssueManifest').mockResolvedValue({ ...meta, ...meta.resume!, outbox: true })
    const mock = {
      ...db, pendingEdits: async () => [], appendEdit: async () => true, editOutcome: async () => undefined,
      discard: vi.fn(),
    }
    Object.assign(db, mock)
    const outbox = connectLocalOutbox(meta, vi.fn(), vi.fn(), vi.fn())
    reset.mockImplementation(() => outbox.close())
    try {
      await vi.advanceTimersByTimeAsync(100)
      const edit = await queueDurableIssueEdit(meta, 'new', { expectedVersion: 1, title: 'Editing' })
      const failure = vi.fn()
      void edit!.acknowledged.catch(failure)
      window.dispatchEvent(new Event('pagehide'))
      db.valid = false
      shadow.owner(meta.viewerId, meta.workspaceKey, false)
      await vi.advanceTimersByTimeAsync(100)
      shadow.owner(meta.viewerId, meta.workspaceKey, true)
      vi.mocked(store.LocalStoreDB.openRetained).mockResolvedValue(mock as unknown as store.LocalStoreDB)
      window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true }))
      await vi.advanceTimersByTimeAsync(150)
      expect(failure).not.toHaveBeenCalled()
      expect(reset).not.toHaveBeenCalled()
      expect(update).toHaveBeenCalledTimes(1)
    } finally { outbox.close(); shadow.stop() }
  })

  it('advances the retained rows for an older Issues follower when Projects owns the store', async () => {
    const { data, meta, db, shadow } = workspace()
    try {
      shadow.owner(meta.viewerId, meta.workspaceKey, true)
      shadow.confirm(data)
      await vi.advanceTimersByTimeAsync(100)
      expect(db.applyIssues).toHaveBeenCalledExactlyOnceWith(meta, '18', expect.objectContaining({ eventCursor: '13' }),
        [expect.objectContaining({ id: 'new' })], 1024)
    } finally { shadow.stop() }
  })

  it('recovers a change in memory if the previous owner only checks authority', async () => {
    const { data, meta, db, update, shadow } = workspace()
    vi.spyOn(resume, 'localStoreLoadedWorkspace').mockReturnValue({ checkpoint: meta, seeded: false })
    try {
      shadow.owner(meta.viewerId, meta.workspaceKey, false)
      shadow.confirm(data)
      shadow.schedule(meta.viewerId, meta.workspaceKey)
      await vi.advanceTimersByTimeAsync(100)
      expect(update).not.toHaveBeenCalled()
      await vi.advanceTimersByTimeAsync(60_000)
      expect(update).toHaveBeenCalledWith(meta, { changes: [expect.objectContaining({ kind: 'issue', id: 'new' })] })
      expect(db.applyIssues).not.toHaveBeenCalled()
    } finally { shadow.stop() }
  })
})
