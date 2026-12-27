import { beforeEach, describe, expect, it } from 'vitest'
import { makeBootstrap, makeIssue, viewer } from '@/test/fixtures'
import { invalidateLocalStoreResponse } from './local-store-db'
import { mergeWorkspaceDirectory } from '@/lib/issue-detail-cache'
import {
  carryNavigationHydration,
  clearNavigationCache,
  hydrateWorkspaceNavigation,
  isNavigationHydrated,
  markNavigationHydrated,
  readNavigationCache,
  readRememberedWorkspace,
  rememberWorkspace,
  toNavigationSnapshot,
  withoutSnapshotIssues,
  workspaceBootstrapPhase,
  writeNavigationCache,
} from './navigation-cache'

describe('navigation cache', () => {
  beforeEach(() => {
    localStorage.clear()
    clearNavigationCache()
  })

  it.each([viewer.id, 'next'])('clears the departing viewer only when the remembered viewer is %s', remembered => {
    writeNavigationCache(viewer.id, 'workspace', makeBootstrap())
    writeNavigationCache('next', 'workspace', makeBootstrap({ viewer: { ...viewer, id: 'next' } }))
    rememberWorkspace(remembered, 'workspace')
    clearNavigationCache(viewer.id)
    expect(readNavigationCache(viewer.id, 'workspace')).toBeUndefined()
    expect(readNavigationCache('next', 'workspace')?.viewer.id).toBe('next')
    expect(localStorage.getItem('flow:navigation:next:workspace')).not.toBeNull()
    expect(readRememberedWorkspace()?.viewerId).toBe(remembered === viewer.id ? undefined : 'next')
  })

  it('clears disk and memory on a 401 even with no workspace listener', async () => {
    rememberWorkspace(viewer.id, 'workspace')
    writeNavigationCache(viewer.id, 'workspace', makeBootstrap())
    await invalidateLocalStoreResponse('/api/auth/session', new Response(null, { status: 401 }), '')
    expect(localStorage.getItem('flow:navigation:user-1:workspace')).toBeNull()
    expect(readNavigationCache(viewer.id, 'workspace')).toBeUndefined()
    expect(readRememberedWorkspace()).toBeUndefined()
  })

  it('reuses authorized navigation for the same viewer and workspace', () => {
    const data = makeBootstrap({
      issues: [makeIssue({ description: 'Secret body', isSummary: false })],
    })
    writeNavigationCache(viewer.id, 'workspace', data)
    expect(readNavigationCache(viewer.id, 'workspace')?.workspace.urlKey).toBe('workspace')
    expect(readNavigationCache(viewer.id, 'workspace')?.issues[0]?.description).toBeUndefined()
    expect(readNavigationCache(viewer.id, 'workspace')?.issues[0]?.isSummary).toBe(true)
  })

  it('does not leak another account or workspace', () => {
    writeNavigationCache(viewer.id, 'workspace', makeBootstrap())
    expect(readNavigationCache('user-2', 'workspace')).toBeUndefined()
    expect(readNavigationCache(viewer.id, 'other')).toBeUndefined()
    writeNavigationCache('user-2', 'workspace', makeBootstrap({ viewer: { ...viewer, id: 'user-2' } }))
    expect(readNavigationCache(viewer.id, 'workspace')?.viewer.id).toBe(viewer.id)
  })

  it('rejects writes that do not match the authorized viewer and workspace', () => {
    writeNavigationCache('user-2', 'workspace', makeBootstrap())
    writeNavigationCache(viewer.id, 'other', makeBootstrap())
    expect(readNavigationCache('user-2', 'workspace')).toBeUndefined()
    expect(readNavigationCache(viewer.id, 'other')).toBeUndefined()
  })

  it('rejects tampered cache entries that point at another viewer', () => {
    writeNavigationCache(viewer.id, 'workspace', makeBootstrap())
    const raw = JSON.parse(localStorage.getItem('flow:navigation:user-1:workspace')!)
    raw.data.viewer = { ...raw.data.viewer, id: 'intruder' }
    localStorage.setItem('flow:navigation:user-1:workspace', JSON.stringify(raw))
    expect(readNavigationCache(viewer.id, 'workspace')).toBeUndefined()
  })

  it('keeps pending estimates out of navigation snapshots', () => {
    const issue = makeIssue({ estimate: 5, pendingEstimate: true })
    expect(toNavigationSnapshot(makeBootstrap({ issues: [issue] })).issues[0]).not.toHaveProperty('pendingEstimate')
    expect(issue.pendingEstimate).toBe(true)
  })

  it('strips bulky issue bodies from cached snapshots', () => {
    const snapshot = toNavigationSnapshot(makeBootstrap({
      issues: [makeIssue({ description: 'Keep out of cache', descriptionState: 'doc', isSummary: false })],
      comments: { 'issue-1': [] },
      activities: { 'issue-1': [] },
    }))
    expect(snapshot.issues[0]?.description).toBeUndefined()
    expect(snapshot.comments).toEqual({})
    expect(snapshot.activities).toEqual({})
  })

  it('keeps document directory navigation without persisting its live sync scope', () => {
    const data = makeBootstrap({
      sync: { schema: 2, surface: 'document-directory', authzEpoch: 'epoch', head: '1', capabilities: ['resource-windows'], collections: {}, revision: 1 },
    })
    writeNavigationCache(viewer.id, 'workspace', data)
    expect(readNavigationCache(viewer.id, 'workspace')).toMatchObject({ teams: data.teams, resourceDetailsOmitted: true, documents: [] })
    expect(readNavigationCache(viewer.id, 'workspace')?.sync).toBeUndefined()
  })

  it('hydrates cached navigation without replacing a full independently loaded issue', () => {
    const cached = toNavigationSnapshot(makeBootstrap({
      issues: [makeIssue({ description: 'Cached summary', isSummary: true })],
    }))
    const preview = makeIssue({ description: 'Authorized body', isSummary: false })
    const hydrated = hydrateWorkspaceNavigation({
      current: null,
      cached,
      requestedWorkspaceKey: 'workspace',
      viewerId: viewer.id,
      preview: { viewerId: viewer.id, key: 'workspace:TST-1', issue: preview },
    })
    expect(hydrated?.issues[0]).toMatchObject({ description: 'Authorized body', isSummary: false })
    expect(hydrateWorkspaceNavigation({
      current: makeBootstrap(),
      cached,
      requestedWorkspaceKey: 'workspace',
      viewerId: viewer.id,
    })?.issues[0]?.description).toBe('Issue body')
    expect(hydrateWorkspaceNavigation({
      current: null,
      cached,
      requestedWorkspaceKey: 'workspace',
      viewerId: viewer.id,
      preview: { viewerId: viewer.id, key: 'workspace:TST-1', issue: makeIssue({ isSummary: true }) },
    })?.issues[0]?.isSummary).toBe(true)
  })

  it('lets a fresh bootstrap replace every cached issue row, keeping only rows fetched from the server meanwhile', () => {
    const cached = toNavigationSnapshot(makeBootstrap({
      issueCollectionPaged: true,
      issues: [
        makeIssue({ id: 'deleted', identifier: 'TST-9', title: 'Deleted on the server' }),
        makeIssue({ id: 'renamed', identifier: 'TST-2', title: 'Old title' }),
      ],
    }))
    const hydrated = hydrateWorkspaceNavigation({ current: null, cached, requestedWorkspaceKey: 'workspace', viewerId: viewer.id })!
    // An issue page opened while the snapshot was on screen loaded its record from the server.
    const opened = makeIssue({ id: 'opened', identifier: 'TST-3', title: 'Opened meanwhile', isSummary: false })
    const shown = { ...hydrated, issues: [...hydrated.issues, opened] }
    const fresh = makeBootstrap({ issueCollectionPaged: true, issues: [makeIssue({ id: 'renamed', identifier: 'TST-2', title: 'New title', isSummary: true })] })
    // Without dropping the snapshot rows, a paged merge would keep the deleted issue.
    expect(mergeWorkspaceDirectory(shown, fresh).issues.map(issue => issue.id)).toContain('deleted')
    const merged = mergeWorkspaceDirectory(withoutSnapshotIssues(shown), fresh)
    expect(merged.issues.map(issue => [issue.id, issue.title]).sort()).toEqual([['opened', 'Opened meanwhile'], ['renamed', 'New title']])
    // Data that never came from a snapshot is untouched.
    const server = makeBootstrap()
    expect(withoutSnapshotIssues(server)).toBe(server)
    expect(withoutSnapshotIssues(null)).toBeNull()
  })

  it('keeps an in-flight bootstrap after cache hydration looks loaded', () => {
    expect(workspaceBootstrapPhase(undefined, 'workspace', undefined, 'user-1:workspace')).toBe('continue')
    expect(workspaceBootstrapPhase('workspace', 'workspace', 'user-1:workspace', 'user-1:workspace')).toBe('continue')
    expect(workspaceBootstrapPhase('workspace', 'workspace', undefined, 'user-1:workspace')).toBe('skip')
    expect(workspaceBootstrapPhase('workspace', 'other', 'user-1:workspace', 'user-1:other')).toBe('continue')
  })

  it('caches the merged workspace snapshot instead of the raw bootstrap payload', () => {
    const current = makeBootstrap({
      issueCollectionPaged: true,
      issues: [makeIssue({ id: 'issue-1', identifier: 'TST-1', description: 'Loaded body', isSummary: false, version: 4 })],
    })
    const incoming = makeBootstrap({
      issueCollectionPaged: true,
      issues: [makeIssue({ id: 'issue-1', identifier: 'TST-1', isSummary: true, version: 4 })],
    })
    const merged = mergeWorkspaceDirectory(current, incoming)
    writeNavigationCache(viewer.id, 'workspace', merged)
    expect(merged.issues[0]).toMatchObject({ id: 'issue-1', description: 'Loaded body', isSummary: false, version: 4 })
    expect(readNavigationCache(viewer.id, 'workspace')?.issues[0]).toMatchObject({ id: 'issue-1', isSummary: true })
    expect(readNavigationCache(viewer.id, 'workspace')?.issues[0]?.description).toBeUndefined()
  })

  it('never stores inbox rows that the server may have deleted', () => {
    const notification = { id: 'notification-1', recipientId: viewer.id, type: 'issueReminder' }
    const data = makeBootstrap({ notifications: [notification] as never })
    writeNavigationCache(viewer.id, 'workspace', data)
    expect(toNavigationSnapshot(data).notifications).toEqual([])
    expect(readNavigationCache(viewer.id, 'workspace')?.notifications).toEqual([])
  })

  it('drops notifications written by older builds when hydrating', () => {
    const cached = makeBootstrap({ notifications: [{ id: 'notification-old', recipientId: viewer.id }] as never })
    const hydrated = hydrateWorkspaceNavigation({ current: null, cached, requestedWorkspaceKey: 'workspace', viewerId: viewer.id })
    expect(hydrated?.notifications).toEqual([])
    expect(isNavigationHydrated(hydrated)).toBe(true)
  })

  it('does not persist a snapshot read from the cache over a server snapshot', () => {
    const hydrated = markNavigationHydrated(makeBootstrap())
    expect(isNavigationHydrated(hydrated)).toBe(true)
    writeNavigationCache(viewer.id, 'workspace', hydrated)
    expect(readNavigationCache(viewer.id, 'workspace')).toBeUndefined()

    const merged = carryNavigationHydration(hydrated, makeBootstrap({ workspace: { ...hydrated.workspace, name: 'Renamed' } }))
    expect(isNavigationHydrated(merged)).toBe(true)
    writeNavigationCache(viewer.id, 'workspace', merged)
    expect(readNavigationCache(viewer.id, 'workspace')).toBeUndefined()

    writeNavigationCache(viewer.id, 'workspace', makeBootstrap({ workspace: { ...hydrated.workspace, name: 'Server' } }))
    expect(readNavigationCache(viewer.id, 'workspace')?.workspace.name).toBe('Server')
  })
})
