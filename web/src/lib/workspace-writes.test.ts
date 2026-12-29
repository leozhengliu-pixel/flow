import { clearSessionCaches } from './session-cache-registry'
import apiSource from './api.ts?raw'
import { request } from './api-client'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { authorizeIntegration, batchUpdateIssues, createReleaseNote, revokeOAuthAuthorization, setTeamMembership, toggleIssueReaction, updateIssue, updateIssueRecord, updateRelease, updateReleaseNote } from './api'
import { resetFavoriteIntents, toggleFavorite } from './favorites'
import { resetIssueMutationQueue } from './issue-mutation-queue'
import { onTeamResourcesChange, pinResource, unpinResource, updateResource } from './team-resource-sync'
import type { TeamPinnedResource } from '@/types/flow'

const original = location.href
const visit = (workspace: string) => history.replaceState(null, '', '/' + workspace)
const workspaces = () => vi.mocked(fetch).mock.calls.map(([, init]) => new Headers(init?.headers).get('X-Workspace-Key'))

beforeEach(() => {
  visit('first')
  vi.spyOn(globalThis, 'fetch').mockImplementation(async url =>
    Response.json(String(url).endsWith('/batch') ? [] : { id: 'saved', version: 1 }))
})
afterEach(() => {
  vi.restoreAllMocks()
  history.replaceState(null, '', original)
  resetIssueMutationQueue()
  resetFavoriteIntents()
})

it('shares one workspace header helper across draft and other writes', () => {
  expect(apiSource.match(/['"]X-Workspace-Key['"]:\s*workspace\b/g)).toHaveLength(1)
})

it('matches the membership header to the addressed team after a workspace switch', async () => {
  visit('other')
  await setTeamMembership('first', 'team', 'six', true)
  expect(vi.mocked(fetch).mock.calls[0][0]).toBe('/api/workspaces/first/teams/team/members/six')
  expect(workspaces()).toEqual(['first'])
})

it('revokes a grant in the confirmed workspace after a workspace switch', async () => {
  visit('other')
  await revokeOAuthAuthorization('grant', 'first')
  expect(workspaces()).toEqual(['first'])
})

it.each(['add', 'remove'])('keeps a queued favorite %s in its workspace', async operation => {
  const input = { workspaceKey: 'first', userId: 'viewer', resourceType: 'project', resourceId: 'project', currentlyFavorited: operation === 'add' }
  const writes = [toggleFavorite(input), toggleFavorite(input)]
  expect(fetch).toHaveBeenCalledOnce()
  visit('other')
  await Promise.all(writes)
  expect(workspaces()).toEqual(['first', 'first'])
  expect(vi.mocked(fetch).mock.calls[1][1]?.method).toBe(operation === 'add' ? 'PUT' : 'DELETE')
})

it.each([
  ['issue', () => updateIssue('i', { priority: 1 })],
  ['record', () => updateIssueRecord('i', { priority: 1 })],
  ['reaction', () => toggleIssueReaction('i', 'yes')],
  ['batch', () => batchUpdateIssues(['i'], { priority: 1 })],
] as const)('keeps a queued %s write in its workspace', async (_, write) => {
  const writes = [updateIssue('i', { title: 'One' }), write()]
  expect(fetch).toHaveBeenCalledOnce()
  visit('other')
  await Promise.all(writes)
  expect(workspaces()).toEqual(['first', 'first'])
})

it('keeps pending edits of matching issue IDs separate across workspaces', async () => {
  const first = updateIssue('i', { title: 'One' })
  const queued = updateIssue('i', { priority: 1 })
  visit('other')
  const other = updateIssue('i', { priority: 2 })
  await Promise.all([first, queued, other])
  const sent = vi.mocked(fetch).mock.calls.map(([, init]) => [new Headers(init?.headers).get('X-Workspace-Key'), JSON.parse(String(init?.body))])
  expect(sent).toContainEqual(['first', { priority: 1 }])
  expect(sent).toContainEqual(['other', { priority: 2 }])
})

it.each(['rename', 'remove'])('keeps a pending team pin %s in its workspace', async operation => {
  let temporary!: TeamPinnedResource
  const stop = onTeamResourcesChange(change => { if (change.upsert?.length) temporary = change.upsert[0] })
  const pin = pinResource('team', [], { resourceType: 'link', title: 'Link', url: 'https://example.test' })
  stop()
  const edit = operation === 'rename' ? updateResource('team', temporary, { title: 'New' }) : unpinResource('team', temporary)
  expect(fetch).toHaveBeenCalledOnce()
  visit('other')
  await Promise.all([pin, edit])
  expect(workspaces()).toEqual(['first', 'first'])
})

it('stops integration authorization after sign-out during configuration', async () => {
  vi.mocked(fetch).mockResolvedValueOnce(Response.json({})).mockResolvedValueOnce(Response.json({}, { status: 400 }))
  const saving = authorizeIntegration('example', {})
  expect(fetch).toHaveBeenCalledOnce()
  clearSessionCaches()
  await expect(saving).rejects.toMatchObject({ status: 401 })
  expect(fetch).toHaveBeenCalledOnce()
})

it('starts integration authorization in the configured workspace', async () => {
  vi.mocked(fetch).mockResolvedValueOnce(Response.json({})).mockResolvedValueOnce(Response.json({}, { status: 400 }))
  const saving = authorizeIntegration('example', {})
  visit('other')
  await expect(saving).rejects.toMatchObject({ status: 400 })
  expect(workspaces()).toEqual(['first', 'first'])
})

it.each(['create', 'edit'])('accepts the original workspace for both release note %s requests', async action => {
  const note = { title: 'Title', body: 'Notes' }
  visit('other')
  if (action === 'create') await createReleaseNote('r', note, 'first')
  else await updateReleaseNote('r', 'n', note, 'first')
  await updateRelease('r', { releaseNotes: note.body }, 'first')
  expect(workspaces()).toEqual(['first', 'first'])
})

it.each(['', 'login', 'join/team', 'invite/code'])('omits the workspace header on /%s', async route => {
  visit(route)
  await request('/api/auth/session')
  await request('/api/auth/login', { method: 'POST' })
  await request('/api/issue-records/issue_1', { method: 'PATCH', body: '{}' })
  await updateRelease('r', { releaseNotes: '' })
  expect(workspaces()).toEqual([null, null, null, null])
})

it('keeps a queued write without a workspace unscoped after navigation', async () => {
  visit('')
  const first = updateIssue('issue_1', { title: 'Title' })
  const next = toggleIssueReaction('issue_1', 'yes')
  visit('other')
  await Promise.all([first, next])
  expect(workspaces()).toEqual([null, null])
})

it.each([
  ['patch', () => updateIssue('issue_1', { expectedVersion: 1, priority: 2 }, 'first')],
  ['reaction', () => toggleIssueReaction('issue_1', 'yes')],
  ['batch', () => batchUpdateIssues(['issue_1'], { priority: 2 }, 'first')],
  ['affected issue', () => updateIssue('child', { stateId: 'done' })],
] as const)('keeps %s versions in the workspace that made the write', async (kind, write) => {
  const issue = { id: 'issue_1', version: 2 }
  const result = kind === 'batch' ? [issue] : kind === 'affected issue' ? { id: 'child', version: 2, affectedIssues: [issue] } : issue
  vi.mocked(fetch).mockResolvedValueOnce(Response.json(result))
  if (kind === 'patch' || kind === 'batch') visit('other')
  const first = write()
  visit('other')
  await first
  await updateIssue('issue_1', { expectedVersion: 1, priority: 3 })
  await updateIssue('issue_1', { expectedVersion: 1, priority: 4 }, 'first')
  expect(workspaces()).toEqual(['first', 'other', 'first'])
  expect(vi.mocked(fetch).mock.calls.slice(1).map(([, init]) => JSON.parse(String(init?.body)).expectedVersion)).toEqual([1, 2])
})

it('starts a matching issue in another workspace independently of a pending conflict', async () => {
  vi.mocked(fetch).mockResolvedValueOnce(Response.json({ current: { version: 2 } }, { status: 409 }))
  const first = updateIssue('issue_1', { expectedVersion: 1, priority: 2 })
  const other = updateIssue('issue_1', { expectedVersion: 1, priority: 3 }, 'other')
  const started = workspaces()
  const results = await Promise.allSettled([first, other])
  expect(results.map(result => result.status)).toEqual(['rejected', 'fulfilled'])
  expect(started).toEqual(['first', 'other'])
})

it('keeps the current page after sign-out during authorization', async () => {
  vi.mocked(fetch).mockResolvedValueOnce(Response.json({ authorizationURL: '#authorize' }))
  const pending = authorizeIntegration('example', {}, true)
  expect(fetch).toHaveBeenCalledOnce()
  clearSessionCaches()
  await pending.catch(() => undefined)
  expect(location.hash).toBe('')
})
