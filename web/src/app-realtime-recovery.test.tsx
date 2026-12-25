import { act, render } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import App from './App'
import { I18nProvider } from '@/i18n/i18n'
import { clearNavigationCache, clearStoredNavigation, readNavigationCache } from '@/lib/navigation-cache'
import { makeBootstrap, viewer } from '@/test/fixtures'

let receive: (event: { type: string }) => Promise<void | string>
vi.mock('@/hooks/use-workspace-realtime', () => ({
  useWorkspaceRealtime: ({ onRemoteSync }: { onRemoteSync: typeof receive }) => {
    receive = onRemoteSync
    return { connected: false, presence: [] }
  },
}))
vi.mock('@/lib/route-pages', () => {
  const page = Object.assign(() => null, { preload: async () => {} })
  return { SettingsPage: page, CreateIssueDialog: page, DetailPane: page, ProjectDetailPage: page }
})

afterEach(() => {
  vi.unstubAllGlobals()
  clearNavigationCache()
  localStorage.clear()
})

async function openWorkspace(onRetry: (key: string) => void) {
  const data = makeBootstrap({ issueCollectionPaged: true, userSettings: {} })
  const key = data.workspace.urlKey
  let refreshing = false, reads = 0
  vi.stubGlobal('fetch', async (url: string) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/visibility') return Response.json({ ids: [] })
    if (url.startsWith('/api/issue-records/bootstrap')) {
      if (!refreshing) return Response.json(data)
      if (++reads === 1) {
        clearNavigationCache(viewer.id, key)
        return Response.json(data, { headers: { 'X-Flow-Change-Cursor': '41' } })
      }
      onRetry(key)
      return Response.json({ ...data, workspace: { ...data.workspace, name: 'Recovered' } })
    }
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={['/workspace/settings/account/preferences']}><I18nProvider><App /></I18nProvider></MemoryRouter>)
  })
  refreshing = true
  return { reads: () => reads, cached: () => readNavigationCache(viewer.id, key) }
}

it.each([false, true])('uses only the retry cursor and cache generation (invalidated during retry: %s)', async invalidated => {
  const workspace = await openWorkspace(key => {
    if (invalidated) clearStoredNavigation(viewer.id, key)
  })
  await act(async () => {
    expect.soft(await receive({ type: 'resync' })).toBeUndefined()
  })
  expect(workspace.reads()).toBe(2)
  await new Promise(resolve => setTimeout(resolve, 0))
  expect(workspace.cached()?.workspace.name).toBe(invalidated ? undefined : 'Recovered')
})

it('requests queue recovery when both realtime metadata reads are superseded', async () => {
  const workspace = await openWorkspace(key => clearNavigationCache(viewer.id, key))
  await act(async () => {
    await expect(receive({ type: 'project.milestone_created' })).rejects.toThrow('Workspace read was superseded')
  })
  expect(workspace.reads()).toBe(2)
})
