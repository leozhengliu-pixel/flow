import { afterEach, describe, expect, it, vi } from 'vitest'
import type { AccountBootstrap } from '@/types/flow'
import { LocalStoreDB, type LocalMeta } from './local-store-db'
import { LocalStoreReset } from './local-store-model'
import { catchUpLocalIssues, loadLocalWorkspace, LocalStoreFavoritesRefresh } from './local-store-resume'

const account = {
  viewer: { id: 'viewer-1' },
  workspaces: [{ workspace: { id: 'workspace-1', urlKey: 'acme' } }],
} as AccountBootstrap
const authority = { viewerId: 'viewer-1', workspaceId: 'workspace-1', authzEpoch: '2', head: '17' }
const manifestPath = '/api/sync/manifest?surface=local-store&mode=issues&workspaceId=workspace-1&counts=1'
const changesPath = '/api/sync/changes?surface=local-store&mode=issues&workspaceId=workspace-1&after=17&authzEpoch=2'
const oversized = () => Response.json({
  ...authority, schema: 2, capabilities: ['local-store-issues-v1'], revision: '4:19', eventCursor: '13', issueCount: 513,
})

describe('local issue startup budget', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  it('checks the manifest count before fetching any rows for an oversized workspace', async () => {
    vi.stubGlobal('indexedDB', {})
    vi.spyOn(LocalStoreDB, 'openRetained').mockResolvedValue(undefined)
    const open = vi.spyOn(LocalStoreDB, 'open')
    const fetch = vi.fn(async () => oversized())
    vi.stubGlobal('fetch', fetch)

    await expect(loadLocalWorkspace(account, 'acme')).resolves.toBeUndefined()
    expect(fetch).toHaveBeenCalledExactlyOnceWith(manifestPath, expect.objectContaining({ cache: 'no-store' }))
    expect(open).not.toHaveBeenCalled()
  })

  it('uses network pages when catching up a 512-row checkpoint adds a 513th issue', async () => {
    vi.stubGlobal('indexedDB', {})
    const meta: LocalMeta = {
      ...authority, schema: 2, build: 'fixture', workspaceKey: 'acme', baseline: 'saved',
      bootstrapAt: 0, lastAccessAt: 0, fullCollections: ['issue'], bytes: 0,
      resume: { schema: 2, revision: '4:18', eventCursor: '12', issueCount: 512, issueFingerprint: 0 },
    }
    const stamp = { revision: '4:19', eventCursor: '13' }
    const db = {
      valid: true,
      readIssueStartup: vi.fn(async () => ({ meta })),
      readIssueWorkspace: vi.fn(),
      rememberHead: vi.fn(),
      close: vi.fn(),
      writeWithinBudget: vi.fn(async (_growth: number, write: (budget: number) => Promise<LocalMeta>) => write(1024)),
      applyIssues: vi.fn(async () => ({ ...meta, head: '18', resume: { ...meta.resume!, ...stamp, issueCount: 513 } })),
    }
    vi.spyOn(LocalStoreDB, 'openRetained').mockResolvedValue(db as unknown as LocalStoreDB)
    const team = { id: 'team-1' }
    const state = { id: 'state-1' }
    const fetch = vi.fn(async (url: string) => url === changesPath ? Response.json({
      ...stamp, authzEpoch: '2', head: '18', next: '18', hasMore: false, resyncRequired: false,
      transactions: [{
        seq: '18', txId: 'added', invalidations: [], removals: [],
        upserts: [{ key: { kind: 'issues', id: 'issue-513' }, version: '1', projection: 'summary', data: { id: 'issue-513', title: 'Next issue', isSummary: true, team, state } }],
      }],
    }) : oversized())
    vi.stubGlobal('fetch', fetch)

    await expect(loadLocalWorkspace(account, 'acme')).resolves.toBeUndefined()
    expect(fetch.mock.calls.map(([url]) => url)).toEqual([changesPath, manifestPath])
    expect(db.applyIssues).toHaveBeenCalledExactlyOnceWith(meta, '18', stamp, [{
      kind: 'issue', id: 'issue-513', row: { id: 'issue-513', title: 'Next issue', _seq: '18', _v: '1', teamId: 'team-1', stateId: 'state-1', team, state },
    }], 1024)
    expect(db.readIssueWorkspace).not.toHaveBeenCalled()
    expect(db.close).toHaveBeenCalledOnce()
  })
})

describe('favorite invalidations in the local issue journal', () => {
  afterEach(() => vi.unstubAllGlobals())

  it.each([
    { name: 'fully accounts for the revision', keepView: true, page: {} },
    { name: 'shares a page with a Pulse delivery cursor', keepView: true, page: { invalidations: [['pulseDeliveryCursors'], ['favorites']] } },
    { name: 'also invalidates issues', keepView: false, page: { invalidations: [['favorites', 'issues']] } },
    { name: 'leaves another metadata change unexplained', keepView: false, page: { revision: '6:18' } },
    { name: 'advances the issue revision', keepView: false, page: { revision: '5:19' } },
    { name: 'ends before the journal head', keepView: false, page: { head: '19', hasMore: true } },
    { name: 'contains an invalid transaction', keepView: false, page: { seq: '17' } },
    { name: 'changes the access epoch', keepView: false, page: { authzEpoch: '3' } },
  ])('$name', async ({ keepView, page: { invalidations = [['favorites']], seq = '18', ...stamp } }) => {
    const meta: LocalMeta = {
      ...authority, schema: 2, build: 'fixture', workspaceKey: 'acme', baseline: 'saved',
      bootstrapAt: 0, lastAccessAt: 0, fullCollections: ['issue'], bytes: 0,
      resume: { schema: 2, revision: '4:18', eventCursor: '12', issueCount: 1, issueFingerprint: 0 },
    }
    const head = String(17 + invalidations.length)
    const revision = `${4 + invalidations.length}:18`
    vi.stubGlobal('fetch', vi.fn(async () => Response.json({
      authzEpoch: '2', head, next: head, revision, eventCursor: '13', hasMore: false, resyncRequired: false, ...stamp,
      transactions: invalidations.map((kinds, index) => ({
        seq: String(Number(seq) + index), txId: `change-${index}`, invalidations: kinds, upserts: [], removals: [],
      })),
    })))
    const writeWithinBudget = vi.fn()
    const result = await catchUpLocalIssues({ writeWithinBudget } as unknown as LocalStoreDB, meta).catch((error: unknown) => error)
    expect(result).toBeInstanceOf(LocalStoreReset)
    expect(result instanceof LocalStoreFavoritesRefresh).toBe(keepView)
    if (keepView) expect(result).toMatchObject({ head, revision })
    expect(writeWithinBudget).not.toHaveBeenCalled()
  })
})
