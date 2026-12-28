import { afterEach, expect, it, vi } from 'vitest'
import { issueToExplorerRow } from '@/components/issue-explorer/issue-explorer-model'
import { buildIssueGroups } from '@/components/issue-explorer/issue-grouping'
import { createIssueDisplayOptions } from '@/components/my-issues/my-issues-display-defaults'
import * as timezone from '@/hooks/use-browser-timezone'
import { makeBootstrap, makeIssue } from '@/test/fixtures'
import type { AccountBootstrap, BootstrapData, IssueSLA } from '@/types/flow'
import * as api from './api'
import * as bootstrap from './local-store-bootstrap'
import { LocalStoreDB, type LocalCollections, type LocalMeta } from './local-store-db'
import { issueFromLocalRow } from './local-store-model'
import { loadLocalWorkspace } from './local-store-resume'

const issue = makeIssue({ isSummary: true })
const rule = { id: 'rule', name: 'Support', enabled: true, teamIds: [], filters: {}, targetMinutes: 10080, pauseStatuses: [], businessHours: false, createdAt: '', updatedAt: '' }
const sla: IssueSLA = { id: 'clock', issueId: issue.id, ruleId: rule.id, status: 'paused', startedAt: issue.createdAt, pausedAt: issue.updatedAt, pausedMinutes: 0, dueAt: '2030-01-01T00:00:00Z', remainingMinutes: 60 }

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

async function restore(issueSlas: IssueSLA[], enabled = true, legacy = false) {
  const data = makeBootstrap({
    issues: [], issueSlas, slaRules: enabled ? [rule] : [], slaEvents: [],
    settings: { sla: { enabled }, unrelated: true }, userSettings: {},
  })
  const account = { viewer: data.viewer, workspaces: [{ workspace: data.workspace }] } as AccountBootstrap
  const authority = { viewerId: data.viewer.id, workspaceId: data.workspace.id, authzEpoch: '2', head: '17' }
  const stamp = { ...authority, revision: '4:19', eventCursor: '13' }
  vi.stubGlobal('indexedDB', {})
  vi.spyOn(timezone, 'saveBrowserTimeZone').mockReturnValue(undefined)
  vi.spyOn(bootstrap, 'localStoreBootstrap').mockReturnValue({ authority, generation: 0 })
  const directoryRead = vi.spyOn(api, 'fetchBootstrap').mockResolvedValue(data)
  const fetch = vi.fn(async (url: string) => {
    if (url.startsWith('/api/sync/manifest?')) return Response.json({ ...stamp, schema: 2, capabilities: ['local-store-issues-v1'], issueCount: 1 })
    if (url.startsWith('/api/sync/records?')) return Response.json({ ...stamp, hasMore: false, items: [{ key: { kind: 'issues', id: issue.id }, data: issue, version: '1' }] })
    if (url.startsWith('/api/sync/changes?')) return Response.json({ ...stamp, next: stamp.head, transactions: [], hasMore: false })
    throw new Error(url)
  })
  vi.stubGlobal('fetch', fetch)
  let saved: { meta: LocalMeta; view: { directory: BootstrapData; issues: typeof issue[] } }
  const db = {
    valid: true, close: vi.fn(), rememberHead: vi.fn(), readMeta: vi.fn(),
    writeWithinBudget: (_growth: number, write: (budget: number) => Promise<LocalMeta>) => write(1_000_000),
    seed: async (_scope: unknown, meta: LocalMeta, rows: LocalCollections, _previous: unknown, directory: BootstrapData) => {
      const issues = [...rows.get('issue')!.values()].map(issueFromLocalRow)
      saved = structuredClone({ meta: { ...meta, ...authority }, view: { directory, issues } })
      return saved.meta
    },
    readIssueWorkspace: async () => saved.view,
    readIssueStartup: async () => saved,
  } as unknown as LocalStoreDB
  vi.spyOn(LocalStoreDB, 'openRetained').mockResolvedValueOnce(undefined).mockResolvedValue(db)
  vi.spyOn(LocalStoreDB, 'open').mockResolvedValue(db)
  const load = () => loadLocalWorkspace(account, data.workspace.urlKey)
  expect(await load()).toBeDefined()
  expect(fetch).toHaveBeenCalledTimes(3)
  if (legacy) Object.assign(saved!.view.directory, { issueSlas: [], slaRules: [], settings: {} })
  const restored = await load()
  expect(directoryRead).toHaveBeenCalledTimes(1)
  expect(fetch).toHaveBeenCalledTimes(4)
  const row = issueToExplorerRow(restored!.issues[0], data.workspace.urlKey, restored!.issues, restored)
  const groups = (grouping: 'sla' | 'focus' | 'priority', subGrouping: 'sla' | 'none' = 'none') =>
    buildIssueGroups([row], createIssueDisplayOptions({ grouping, subGrouping }), { data: restored, now: Date.parse('2029-12-30T00:00:00Z') }).map(group => group.id)
  return { restored, groups, row }
}

it('restores SLA and Focus from the paused clock and retains only list fields', async () => {
  const { restored, groups, row } = await restore([{ ...sla, status: 'removed' }, sla])
  expect([groups('sla'), groups('focus')]).toEqual([['sla-high'], ['focus-sla-high']])
  expect(row.sla?.ruleName).toBe('Support')
  expect(restored?.issueSlas).toEqual([{ issueId: issue.id, ruleId: rule.id, status: 'paused', remainingMinutes: 60 }])
  expect(restored?.settings).toEqual({ sla: { enabled: true } })
})

it.each([
  ['active', 'sla-medium', 'focus-sla-medium'],
  ['completed', 'sla-met', 'focus-active'],
  ['breached', 'sla-breached', 'focus-sla-breached'],
] as const)('uses the %s clock for the restored issue', async (status, risk, focus) => {
  const { restored, groups } = await restore([{ ...sla, issueId: 'absent' }, { ...sla, status }])
  expect([groups('sla'), groups('focus')]).toEqual([[risk], [focus]])
  expect(restored?.issueSlas).toEqual([{ issueId: issue.id, ruleId: rule.id, status, ...(status === 'active' && { dueAt: sla.dueAt }) }])
})

it('does not seed the local issue directory for 20,000 issues', async () => {
  const data = makeBootstrap()
  const account = { viewer: data.viewer, workspaces: [{ workspace: data.workspace }] } as AccountBootstrap
  vi.stubGlobal('indexedDB', {})
  vi.spyOn(LocalStoreDB, 'openRetained').mockResolvedValue(undefined)
  const open = vi.spyOn(LocalStoreDB, 'open')
  const fetch = vi.fn(async () => Response.json({
    viewerId: data.viewer.id, workspaceId: data.workspace.id, authzEpoch: '2', head: '17',
    schema: 2, capabilities: ['local-store-issues-v1'], revision: '4:19', eventCursor: '13', issueCount: 20_000,
  }))
  vi.stubGlobal('fetch', fetch)
  expect(await loadLocalWorkspace(account, data.workspace.urlKey)).toBeUndefined()
  expect(fetch).toHaveBeenCalledExactlyOnceWith(expect.stringContaining('/api/sync/manifest?'), expect.anything())
  expect(open).not.toHaveBeenCalled()
})

it.each([false, true])('leaves unavailable SLA and Focus groups off on resume (legacy %s)', async legacy => {
  const { groups } = await restore([], true, legacy)
  expect([groups('sla'), groups('focus')]).toEqual([['all-issues'], ['all-issues']])
  expect(groups('priority', 'sla')).toEqual(groups('priority'))
})

it('keeps Focus for a workspace without SLAs', async () => {
  const { groups } = await restore([], false)
  expect(groups('focus')).toEqual(['focus-active'])
})
