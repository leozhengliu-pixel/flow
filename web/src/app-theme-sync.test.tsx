import { act, render, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, onTestFinished, vi } from 'vitest'
import App from './App'
import * as sync from '@/lib/sync-client'
import { I18nProvider } from '@/i18n/i18n'
import { updateWorkspacePreferences } from '@/lib/api'
import { fiscalMonth, fiscalMonthIndex, setWorkspaceRuntimePreferences } from '@/lib/runtime-preferences'
import { initializeTheme } from '@/lib/theme'
import { resetUserSettingsOverrides } from '@/lib/user-settings-overrides'
import { makeBootstrap, viewer } from '@/test/fixtures'
import type { BootstrapData, UserSettings, WorkspaceMutationInput } from '@/types/flow'

type SettingsEvent = { type: string; aggregateId: string }
type SettingsProps = { data: BootstrapData; onWorkspaceUpdate: (input: WorkspaceMutationInput) => Promise<void> }
let shown: SettingsProps
let receive: (event: SettingsEvent) => Promise<unknown>
vi.mock('@/hooks/use-workspace-realtime', () => ({
  useWorkspaceRealtime: ({ onRemoteSync }: { onRemoteSync: typeof receive }) => {
    receive = onRemoteSync
    return { connected: false, presence: [] }
  },
}))
vi.mock('@/lib/route-pages', () => {
  const page = Object.assign(() => null, { preload: async () => {} })
  const settings = Object.assign((props: SettingsProps) => { shown = props; return null }, { preload: page.preload })
  return { SettingsPage: settings, CreateIssueDialog: page, DetailPane: page, ProjectDetailPage: page }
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

it('keeps the answered theme when an earlier settings refresh finishes last', async () => {
  const settings = { userId: viewer.id, interfaceTheme: 'Light', timezone: Intl.DateTimeFormat().resolvedOptions().timeZone } as UserSettings
  const data = makeBootstrap({ userSettings: { [viewer.id]: settings } })
  const workspaceKey = data.workspace.urlKey
  let refresh = false
  let answer: ((value: Response) => void) | undefined
  vi.stubGlobal('fetch', async (url: string) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url.startsWith('/api/issue-records/bootstrap')) {
      if (refresh) return new Promise<Response>(resolve => { answer = resolve })
      return Response.json(data)
    }
    return Response.json([])
  })
  initializeTheme()
  await act(async () => {
    render(<MemoryRouter initialEntries={['/workspace/settings/account/preferences']}><I18nProvider><App /></I18nProvider></MemoryRouter>)
  })
  expect(document.documentElement.dataset.theme).toBe('light')
  refresh = true
  const pending = receive({ type: 'user_settings.updated', aggregateId: viewer.id })
  await waitFor(() => expect(answer).toBeDefined())
  await act(async () => {
    window.dispatchEvent(new CustomEvent('flow:user-settings-updated', {
      detail: { workspaceKey, settings: { ...settings, interfaceTheme: 'Dark' } },
    }))
  })
  expect(document.documentElement.dataset.theme).toBe('dark')
  await act(async () => {
    answer!(Response.json(data))
    await pending
  })
  expect(document.documentElement.dataset.theme).toBe('dark')
})

it.each(['preferences', 'name'].flatMap(scope => ['local', 'peer', 'no save'].map(last => ({ scope, last }))))('checks workspace $scope during a directory resync ($last)', async ({ scope, last }) => {
  const initial = makeBootstrap({ userSettings: { [viewer.id]: { userId: viewer.id, timezone: Intl.DateTimeFormat().resolvedOptions().timeZone } as UserSettings } })
  const data = { ...initial, workspaceSettings: { ...initial.workspaceSettings, fiscalMonth: 'January' } }
  const saved = { ...data.workspaceSettings, fiscalMonth: 'April' }
  const renamed = { ...data.workspace, name: 'New name' }
  const peer = { ...data, workspace: { ...data.workspace, name: 'Peer name' }, workspaceSettings: { ...saved, fiscalMonth: 'July' } }
  const latest = last === 'local' ? { ...data, workspace: renamed, workspaceSettings: saved } : peer
  let resync = false, reads = 0, answered = false
  const rereads: string[] = []
  let finish: ((response: Response) => void) | undefined
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') {
      if (answered) rereads.push('name')
      return Response.json({ viewer, workspaces: [{ workspace: answered ? latest.workspace : data.workspace }] })
    }
    if (url === '/api/workspace/preferences' && init.method !== 'PATCH') {
      rereads.push('preferences')
      return Response.json(latest.workspaceSettings)
    }
    if (url.startsWith('/api/issue-records/bootstrap')) {
      reads++
      if (resync) return new Promise<Response>(resolve => { finish = resolve })
      return Response.json(data)
    }
    if (url === '/api/workspace/preferences' && init.method === 'PATCH') return Response.json(saved)
    if (url === '/api/workspaces/workspace' && init.method === 'PATCH') return Response.json({ ...data, workspace: renamed })
    return Response.json([])
  })
  onTestFinished(() => setWorkspaceRuntimePreferences({}))
  await act(async () => {
    render(<MemoryRouter initialEntries={['/workspace/settings/account/preferences']}><I18nProvider><App /></I18nProvider></MemoryRouter>)
  })
  resync = true
  const pending = receive({ type: 'resync', aggregateId: data.workspace.id })
  await waitFor(() => expect(finish).toBeDefined())
  if (last !== 'no save') await act(async () => {
    if (scope === 'name') await shown.onWorkspaceUpdate({ name: renamed.name })
    else await updateWorkspacePreferences({ fiscalMonth: 'April' }, data.workspace.urlKey)
  })
  const read = () => scope === 'name' ? shown.data.workspace.name : shown.data.workspaceSettings.fiscalMonth
  const expected = scope === 'name' ? renamed.name : saved.fiscalMonth
  if (last !== 'no save') expect(read()).toBe(expected)
  await act(async () => {
    answered = true
    finish!(Response.json({ ...(last === 'local' ? data : peer), teams: [] }))
    await pending
  })
  expect(shown.data.teams).toEqual([])
  expect(read()).toBe(scope === 'name' ? latest.workspace.name : latest.workspaceSettings.fiscalMonth)
  expect(reads).toBe(2)
  expect(rereads).toEqual(last === 'no save' ? [] : [scope])
})

it.each(['April', 'July'])('uses %s after a workspace refresh overlaps a preference save', async month => {
  const settings = { userId: viewer.id, timezone: Intl.DateTimeFormat().resolvedOptions().timeZone } as UserSettings
  const data = makeBootstrap({ userSettings: { [viewer.id]: settings } })
  const initial = { ...data.workspaceSettings, fiscalMonth: 'January' }
  const saved = { ...initial, fiscalMonth: 'April' }
  let answer: ((value: Response) => void) | undefined
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return Response.json({ ...data, workspaceSettings: initial })
    if (url === '/api/workspace/preferences') {
      if (init.method === 'PATCH') return Response.json(saved)
      if (!answer) return new Promise<Response>(resolve => { answer = resolve })
      return Response.json({ ...saved, fiscalMonth: month })
    }
    return Response.json([])
  })
  onTestFinished(() => setWorkspaceRuntimePreferences({}))
  await act(async () => {
    render(<MemoryRouter initialEntries={['/workspace/settings/account/preferences']}><I18nProvider><App /></I18nProvider></MemoryRouter>)
  })
  const pending = receive({ type: 'workspace_preferences.updated', aggregateId: data.workspace.id })
  await waitFor(() => expect(answer).toBeDefined())
  await act(async () => { await updateWorkspacePreferences({ fiscalMonth: 'April' }, data.workspace.urlKey) })
  expect(fiscalMonth()).toBe(fiscalMonthIndex('April'))
  await act(async () => {
    answer!(Response.json(initial))
    await pending
  })
  expect(fiscalMonth()).toBe(fiscalMonthIndex(month))
})

it.each(['bootstrap', 'account'].flatMap(source =>
  ['002001', '002', '0015'].map(fraction => ({ source, fraction })),
))('applies a newer peer edit during the $source refresh with timestamp fraction $fraction', async ({ source, fraction }) => {
  const settings = {
    userId: viewer.id, interfaceTheme: 'Light', timezone: Intl.DateTimeFormat().resolvedOptions().timeZone,
    updatedAt: '2026-12-20T00:00:00.001Z',
  } as UserSettings
  const data = makeBootstrap({ userSettings: { [viewer.id]: settings } })
  const patch = { ...settings, language: 'fr', updatedAt: '2026-12-20T00:00:00.002Z' }
  const newer = { ...patch, interfaceTheme: 'Dark', updatedAt: `2026-12-20T00:00:00.${fraction}Z` }
  let refresh = false
  let answer: ((value: Response) => void) | undefined
  vi.stubGlobal('fetch', async (url: string) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (answer && url === '/api/account/settings') return Response.json(newer)
    if (source === 'account' && refresh && url === '/api/account/settings') {
      return new Promise<Response>(resolve => { answer = resolve })
    }
    if (url.startsWith('/api/issue-records/bootstrap')) {
      if (refresh && source === 'bootstrap') return new Promise<Response>(resolve => { answer = resolve })
      return Response.json(data)
    }
    return Response.json([])
  })
  initializeTheme()
  await act(async () => {
    render(<MemoryRouter initialEntries={['/workspace/settings/account/preferences']}><I18nProvider><App /></I18nProvider></MemoryRouter>)
  })
  if (source === 'account') {
    const client = {
      manifest: { viewerId: viewer.id, core: data, capabilities: ['resource-windows'] },
      requestSignal: (signal: AbortSignal) => signal,
    } as unknown as sync.SyncClient
    const lookup = vi.spyOn(sync, 'syncClientFor').mockReturnValueOnce(client)
    const scope = vi.spyOn(sync, 'syncScopeMatches').mockImplementation((_, active) => active === client)
    onTestFinished(() => { lookup.mockRestore(); scope.mockRestore() })
  }
  refresh = true
  const pending = receive({ type: 'user_settings.updated', aggregateId: viewer.id })
  await waitFor(() => expect(answer).toBeDefined())
  await act(async () => {
    window.dispatchEvent(new CustomEvent('flow:user-settings-updated', {
      detail: { workspaceKey: data.workspace.urlKey, settings: patch },
    }))
  })
  // An account read starts again after the save, so its first answer is already outdated.
  expect(document.documentElement.dataset.theme).toBe(source === 'account' ? 'dark' : 'light')
  await act(async () => {
    answer!(Response.json(source === 'account' ? settings : { ...data, userSettings: { [viewer.id]: newer } }))
    await pending
  })
  expect(document.documentElement.dataset.theme).toBe('dark')
})

it('installs only the submitted group keys from a preferences reply', async () => {
  const data = makeBootstrap({ userSettings: { [viewer.id]: { userId: viewer.id, timezone: Intl.DateTimeFormat().resolvedOptions().timeZone } as UserSettings } })
  const current = { ...data.workspaceSettings, scimTeamGroupMapping: { first: 'A', second: 'Peer' }, scimRoleGroups: { admin: 'Leads' } }
  const saved = { ...current, scimTeamGroupMapping: { second: 'B' }, scimRoleGroups: { admin: 'Old' } }
  vi.stubGlobal('fetch', async (url: string) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return Response.json({ ...data, workspaceSettings: current })
    if (url === '/api/workspace/preferences') return Response.json(saved)
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={['/workspace/settings/account/preferences']}><I18nProvider><App /></I18nProvider></MemoryRouter>)
  })
  expect(shown.data.workspaceSettings.scimTeamGroupMapping).toEqual(current.scimTeamGroupMapping)
  await act(async () => { await updateWorkspacePreferences({ scimTeamGroupMapping: { first: '' } }, data.workspace.urlKey) })
  expect(shown.data.workspaceSettings.scimTeamGroupMapping).toStrictEqual({ second: 'Peer' })
  expect(shown.data.workspaceSettings.scimRoleGroups).toEqual(current.scimRoleGroups)
})
