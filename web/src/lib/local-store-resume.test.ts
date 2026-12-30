import { afterEach, describe, expect, it, vi } from 'vitest'
import type { AccountBootstrap } from '@/types/flow'
import { LocalStoreDB, type LocalMeta } from './local-store-db'
import { LocalStoreReset } from './local-store-model'
import { catchUpLocalIssues, keepsIssueViewThrough, loadLocalWorkspace, LocalStoreViewRefresh } from './local-store-resume'

const account = {
  viewer: { id: 'viewer-1' },
  workspaces: [{ workspace: { id: 'workspace-1', urlKey: 'acme' } }],
} as AccountBootstrap
const authority = { viewerId: 'viewer-1', workspaceId: 'workspace-1', authzEpoch: '2', head: '17' }
const manifestPath = '/api/sync/manifest?surface=local-store&mode=issues&workspaceId=workspace-1&counts=1&onStale=reset'
const changesPath = '/api/sync/changes?surface=local-store&mode=issues&workspaceId=workspace-1&after=17&authzEpoch=2'
const oversized = () => Response.json({
  ...authority, schema: 2, capabilities: ['local-store-issues-v1'], revision: '4:19', eventCursor: '13', issueCount: 513,
})

describe('local issue startup budget', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  it('reacquires a raced startup count before deciding whether to load issue pages', async () => {
    vi.stubGlobal('indexedDB', {})
    vi.spyOn(LocalStoreDB, 'openRetained').mockResolvedValue(undefined)
    const fetch = vi.fn(async (_url: string) => oversized())
      .mockResolvedValueOnce(Response.json({ resyncRequired: true }))
    vi.stubGlobal('fetch', fetch)

    await expect(loadLocalWorkspace(account, 'acme')).resolves.toBeUndefined()
    expect(fetch.mock.calls.map(([url]) => url)).toEqual([manifestPath, manifestPath])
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
    { name: 'shares a page with a document write', keepView: true, page: { invalidations: [['documents'], ['favorites']] } },
    { name: 'also invalidates issues', keepView: false, page: { invalidations: [['favorites', 'issues']] } },
    { name: 'leaves another metadata change unexplained', keepView: false, page: { revision: '6:18' } },
    // A project or label write advances both parts once. Twice is a write the page does not show.
    { name: 'advances the issue revision once per transaction', keepView: true, page: { revision: '5:19' } },
    { name: 'advances the issue revision more than once per transaction', keepView: false, page: { revision: '5:20' } },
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
    expect(result instanceof LocalStoreViewRefresh).toBe(keepView)
    if (keepView) expect(result).toMatchObject({ head, revision: stamp.revision ?? revision })
    expect(writeWithinBudget).not.toHaveBeenCalled()
  })
})

describe('directory invalidations in the local issue journal', () => {
  afterEach(() => vi.unstubAllGlobals())

  const meta: LocalMeta = {
    ...authority, schema: 2, build: 'fixture', workspaceKey: 'acme', baseline: 'saved',
    bootstrapAt: 0, lastAccessAt: 0, fullCollections: ['issue'], bytes: 0,
    resume: { schema: 2, revision: '4:18', eventCursor: '12', issueCount: 1, issueFingerprint: 0 },
  }
  const team = { id: 'team-1' }
  const state = { id: 'state-1' }
  type Tx = { invalidations?: string[]; upserts?: unknown[]; removals?: unknown[] }
  const issueUpsert = { key: { kind: 'issues', id: 'issue-1' }, version: '3', projection: 'summary', data: { id: 'issue-1', title: 'Renamed', isSummary: true, team, state } }
  const issueRemoval = { key: { kind: 'issues', id: 'issue-1' }, version: '3' }
  // Project and label writes advance both parts of the revision once per transaction.
  const read = async (transactions: Tx[], stamp: Record<string, unknown> = {}) => {
    const head = String(17 + transactions.length)
    vi.stubGlobal('fetch', vi.fn(async () => Response.json({
      authzEpoch: '2', head, next: head, revision: `${4 + transactions.length}:${18 + transactions.length}`, eventCursor: '13', hasMore: false, resyncRequired: false, ...stamp,
      transactions: transactions.map(({ invalidations = [], upserts = [], removals = [] }, index) => ({
        seq: String(18 + index), txId: `change-${index}`, invalidations, upserts, removals,
      })),
    })))
    const writeWithinBudget = vi.fn()
    const result = await catchUpLocalIssues({ writeWithinBudget } as unknown as LocalStoreDB, meta).catch((error: unknown) => error)
    expect(writeWithinBudget).not.toHaveBeenCalled()
    return result
  }

  it.each([
    ['a project', [{ invalidations: ['projects'] }]],
    ['a label', [{ invalidations: ['labels'] }]],
    ['a cycle', [{ invalidations: ['cycles'] }]],
    ['the viewer settings', [{ invalidations: ['userSettings'] }]],
    ['a saved view, a customer and a label group', [{ invalidations: ['savedViews'] }, { invalidations: ['customers'] }, { invalidations: ['labelGroups'] }]],
    ['a document plus a project in one write', [{ invalidations: ['documents', 'projects'] }]],
    ['a project next to an issue edit', [{ invalidations: ['projects'] }, { upserts: [issueUpsert] }]],
  ])('keeps the mounted list for %s', async (_name, transactions) => {
    const result = await read(transactions)
    expect(result).toBeInstanceOf(LocalStoreViewRefresh)
    expect(result).toMatchObject({ reason: 'journal-invalidated', head: String(17 + transactions.length), revision: `${4 + transactions.length}:${18 + transactions.length}` })
  })

  it.each([
    // The server hides which issue a private-team move or a deletion touched.
    ['a write that also invalidates issues', [{ invalidations: ['labels', 'issues'] }], {}],
    ['an unknown set of collections', [{ invalidations: ['*'] }], {}],
    ['an authorization record', [{ invalidations: ['@authz'] }], {}],
    ['an SLA rule change', [{ invalidations: ['slaRules'] }], {}],
    ['an SLA clock change', [{ invalidations: ['issueSlas'] }], {}],
    ['a team membership', [{ invalidations: ['teamMembers'] }], {}],
    ['a workspace membership', [{ invalidations: ['members'] }], {}],
    ['team access settings', [{ invalidations: ['teamSettings'] }], {}],
    // A team rename also writes the workspace root, as the journal emits it on all three databases.
    ['a team rename', [{ invalidations: ['@core', 'teams'] }], {}],
    ['a collection added later', [{ invalidations: ['futureCollection'] }], {}],
    ['a project write next to an unknown collection', [{ invalidations: ['projects', 'futureCollection'] }], {}],
    ['a removed issue on the same page', [{ invalidations: ['projects'] }, { removals: [issueRemoval] }], {}],
    ['a page before the journal head', [{ invalidations: ['projects'] }], { head: '20', hasMore: true }],
    ['a directory revision the page does not explain', [{ invalidations: ['projects'] }], { revision: '6:19' }],
  ])('resets the list for %s', async (_name, transactions, stamp) => {
    const result = await read(transactions, stamp)
    expect(result).toBeInstanceOf(LocalStoreReset)
    expect(result).not.toBeInstanceOf(LocalStoreViewRefresh)
  })

  it('resets the list when the authorization epoch changed', async () => {
    const result = await read([{ invalidations: ['projects'] }], { authzEpoch: '3' })
    expect(result).toMatchObject({ reason: 'authority-changed' })
    expect(result).not.toBeInstanceOf(LocalStoreViewRefresh)
  })

  it('keeps the view only while the manifest shows the same epoch, head and revision', () => {
    const refresh = new LocalStoreViewRefresh('18', '5:19')
    expect(keepsIssueViewThrough(refresh, meta, { authzEpoch: '2', head: '18', revision: '5:19' })).toBe(true)
    // Access changed after the journal read: reset the list.
    expect(keepsIssueViewThrough(refresh, meta, { authzEpoch: '3', head: '18', revision: '5:19' })).toBe(false)
    // A later write the page did not include, which may have removed a row.
    expect(keepsIssueViewThrough(refresh, meta, { authzEpoch: '2', head: '19', revision: '5:19' })).toBe(false)
    expect(keepsIssueViewThrough(refresh, meta, { authzEpoch: '2', head: '18', revision: '6:20' })).toBe(false)
    expect(keepsIssueViewThrough(undefined, meta, { authzEpoch: '2', head: '18', revision: '5:19' })).toBe(false)
  })
})

describe('document invalidations in the local issue journal', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  const meta = (resume: Partial<LocalMeta['resume']> = {}): LocalMeta => ({
    ...authority, schema: 2, build: 'fixture', workspaceKey: 'acme', baseline: 'saved',
    bootstrapAt: 0, lastAccessAt: 0, fullCollections: ['issue'], bytes: 0,
    resume: { schema: 2, revision: '4:18', eventCursor: '12', issueCount: 1, issueFingerprint: 0, ...resume },
  })
  // A background document create (seq 18) and a folded content edit (seq 19), as the journal serves them.
  const documentPage = (transactions: string[][] = [['documents'], ['documents']], revision = `${4 + transactions.length}:18`) => {
    const head = String(17 + transactions.length)
    return {
      authzEpoch: '2', head, next: head, revision, eventCursor: '14', hasMore: false, resyncRequired: false,
      transactions: transactions.map((kinds, index) => ({ seq: String(18 + index), txId: `document-${index}`, invalidations: kinds, upserts: [], removals: [] })),
    }
  }
  const store = (saved: LocalMeta) => ({
    writeWithinBudget: vi.fn(async (_growth: number, write: (budget: number) => Promise<LocalMeta>) => write(1024)),
    applyIssues: vi.fn(async (_meta: LocalMeta, head: string, stamp: object) => ({ ...saved, head, resume: { ...saved.resume!, ...stamp } })),
    rememberHead: vi.fn(),
    valid: true,
  })

  it('advances the checkpoint without refetching the issue list after a document create and content edit', async () => {
    const saved = meta()
    const fetch = vi.fn(async (_url: string) => Response.json(documentPage()))
    vi.stubGlobal('fetch', fetch)
    const db = store(saved)

    const update = await catchUpLocalIssues(db as unknown as LocalStoreDB, saved)
    // One journal read. The old path reset the list here: a manifest check, then the
    // manifest with counts, the directory bootstrap, every issue page and a journal check.
    expect(fetch.mock.calls.map(([url]) => url)).toEqual([changesPath])
    expect(update?.changes).toEqual([])
    expect(db.applyIssues).toHaveBeenCalledExactlyOnceWith(saved, '19', { revision: '6:18', eventCursor: '14', staleDirectory: true }, [], 1024)
    expect(update?.checkpoint).toMatchObject({ head: '19', resume: { revision: '6:18', staleDirectory: true } })
  })

  it('keeps the stale mark through later issue-only pages', async () => {
    const saved = meta({ staleDirectory: true })
    vi.stubGlobal('fetch', vi.fn(async () => Response.json(documentPage([[]], '4:19'))))
    const db = store(saved)
    const update = await catchUpLocalIssues(db as unknown as LocalStoreDB, saved)
    expect(update?.checkpoint.resume).toMatchObject({ revision: '4:19', staleDirectory: true })
  })

  it.each([
    { name: 'a document write that also changes a project', transactions: [['documents', 'projects']], revision: undefined, reason: 'journal-invalidated' },
    { name: 'a document write that also invalidates issues', transactions: [['documents', 'issues']], revision: undefined, reason: 'journal-invalidated' },
    { name: 'a metadata revision the document writes do not explain', transactions: [['documents']], revision: '6:18', reason: 'directory-changed' },
  ])('still refreshes the list for $name', async ({ transactions, revision, reason }) => {
    const saved = meta()
    vi.stubGlobal('fetch', vi.fn(async () => Response.json(documentPage(transactions, revision))))
    const db = store(saved)
    const result = await catchUpLocalIssues(db as unknown as LocalStoreDB, saved).catch((error: unknown) => error)
    expect(result).toBeInstanceOf(LocalStoreReset)
    expect((result as LocalStoreReset).reason).toBe(reason)
    expect(db.applyIssues).not.toHaveBeenCalled()
  })

  it('reloads a stored snapshot whose documents went stale before resuming it at startup', async () => {
    vi.stubGlobal('indexedDB', {})
    const saved = meta({ staleDirectory: true })
    const db = {
      valid: true,
      readIssueStartup: vi.fn(async () => ({ meta: saved })),
      invalidateReadModel: vi.fn(async () => true),
      close: vi.fn(),
    }
    vi.spyOn(LocalStoreDB, 'openRetained').mockResolvedValue(db as unknown as LocalStoreDB)
    const fetch = vi.fn(async (_url: string) => oversized())
    vi.stubGlobal('fetch', fetch)

    await expect(loadLocalWorkspace(account, 'acme')).resolves.toBeUndefined()
    expect(db.invalidateReadModel).toHaveBeenCalledExactlyOnceWith(saved, 'directory-changed')
    expect(fetch.mock.calls.map(([url]) => url)).toEqual([manifestPath])
  })
})
