import { act, fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { expect, it, vi } from 'vitest'
import App from './App'
import { I18nProvider } from '@/i18n/i18n'
import { settingsPath } from '@/lib/app-routes'
import { clearNavigationCache } from '@/lib/navigation-cache'
import { makeBootstrap, viewer } from '@/test/fixtures'

vi.mock('@/hooks/use-workspace-realtime', () => ({ useWorkspaceRealtime: () => ({ connected: false, presence: [] }) }))
vi.mock('@/lib/route-pages', () => {
  const page = Object.assign(() => null, { preload: async () => {} })
  const SettingsPage = ({ onReload }: { onReload: () => void }) => <button onClick={onReload}>Refresh team</button>
  return { SettingsPage, CreateIssueDialog: page, DetailPane: page, ProjectDetailPage: page }
})

it('paces successive empty pages when refreshing team issues', async () => {
  vi.useFakeTimers()
  try {
    const data = makeBootstrap({ issueCollectionPaged: false, userSettings: {} })
    let count = 0
    vi.stubGlobal('fetch', async (url: string) => {
      if (url === '/api/auth/session') return Response.json({ user: viewer })
      if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
      if (url.startsWith('/api/issue-records/bootstrap')) return Response.json(data)
      if (url.startsWith('/api/issue-records?')) {
        const nextCursor = String(++count)
        await new Promise(resolve => setTimeout(resolve, 100))
        return Response.json({ items: [], hasMore: true, nextCursor })
      }
      return Response.json([])
    })
    const path = settingsPath(data.workspace.urlKey, 'team', data.teams[0].key)
    await act(async () => { render(<MemoryRouter initialEntries={[path]}><I18nProvider><App /></I18nProvider></MemoryRouter>) })
    fireEvent.click(screen.getByText('Refresh team'))
    await act(async () => { await vi.advanceTimersByTimeAsync(30_000) })
    expect(count).toBe(6)
  } finally {
    vi.useRealTimers()
    vi.unstubAllGlobals()
    clearNavigationCache()
  }
})
