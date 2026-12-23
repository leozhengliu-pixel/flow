import { act, render } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import App from './App'
import { I18nProvider } from '@/i18n/i18n'
import { initializeTheme } from '@/lib/theme'
import { resetUserSettingsOverrides } from '@/lib/user-settings-overrides'
import { makeBootstrap, viewer } from '@/test/fixtures'
import type { UserSettings } from '@/types/flow'

vi.mock('@/hooks/use-workspace-realtime', () => ({ useWorkspaceRealtime: () => ({ connected: false, presence: [] }) }))
vi.mock('@/lib/route-pages', () => {
  const page = Object.assign(() => null, { preload: async () => {} })
  return { SettingsPage: page, CreateIssueDialog: page, DetailPane: page, ProjectDetailPage: page }
})

afterEach(() => {
  vi.unstubAllGlobals()
  resetUserSettingsOverrides()
  localStorage.clear()
})

it('syncs cached Light once against the theme read and applies the returned Dark choice', async () => {
  const settings = { userId: viewer.id, interfaceTheme: 'system', timezone: Intl.DateTimeFormat().resolvedOptions().timeZone } as UserSettings
  const data = makeBootstrap({ userSettings: { [viewer.id]: settings } })
  const patches: unknown[] = []
  let answer!: (response: Response) => void
  const pending = new Promise<Response>(resolve => { answer = resolve })
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return Response.json(data)
    if (url === '/api/account/settings' && init.method === 'PATCH') {
      patches.push(JSON.parse(String(init.body)))
      return pending
    }
    return Response.json([])
  })
  localStorage.setItem('flow.theme', JSON.stringify({ interfaceTheme: 'Light' }))
  initializeTheme()
  await act(async () => {
    render(<MemoryRouter initialEntries={['/workspace/settings/account/preferences']}><I18nProvider><App /></I18nProvider></MemoryRouter>)
  })
  expect(document.documentElement.dataset.theme).toBe('light')
  expect(patches).toHaveLength(1)
  expect.soft(patches[0]).toMatchObject({ interfaceTheme: 'Light', expectedInterfaceTheme: 'system' })
  await act(async () => {
    window.dispatchEvent(new CustomEvent('flow:user-settings-updated', { detail: { workspaceKey: data.workspace.urlKey, settings } }))
  })
  await act(async () => { answer(Response.json({ ...settings, interfaceTheme: 'Dark' })) })
  expect.soft(document.documentElement.dataset.theme).toBe('dark')
  expect.soft(JSON.parse(localStorage.getItem('flow.theme')!).interfaceTheme).toBe('Dark')
  expect(patches).toHaveLength(1)
})
