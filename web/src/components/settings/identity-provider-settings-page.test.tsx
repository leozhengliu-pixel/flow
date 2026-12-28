import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap } from '@/test/fixtures'
import { listSCIMTokens, updateWorkspacePreferences } from '@/lib/api'
import { IdentityProviderSettingsPage } from './identity-provider-settings-page'

vi.mock('@/lib/api', async original => ({ ...await original<typeof import('@/lib/api')>(), listSCIMTokens: vi.fn(), updateWorkspacePreferences: vi.fn() }))
vi.mock('@/lib/toast', () => ({ toast: { error: vi.fn(), success: vi.fn() } }))
const provider = { id: 'idp', workspaceId: 'workspace-1', type: 'saml' as const, name: 'Okta', issuer: 'https://idp.example.com', scopes: [], domains: [], enabled: true, enforced: false, discoveryStatus: 'verified', createdAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-01T00:00:00Z' }
beforeEach(() => { vi.clearAllMocks(); localStorage.setItem('flow:locale', 'en-US') })

it('shows the SCIM base URL and only tokens that still work, with their last use', async () => {
  vi.mocked(listSCIMTokens).mockResolvedValue([
    { id: 'active', workspaceId: 'workspace-1', name: 'Okta SCIM', createdAt: '2026-01-01T00:00:00Z', lastUsedAt: '2026-02-01T00:00:00Z' },
    { id: 'revoked', workspaceId: 'workspace-1', name: 'Old SCIM', createdAt: '2025-01-01T00:00:00Z', revokedAt: '2025-06-01T00:00:00Z' },
  ])
  const data = makeBootstrap({ identityProviders: [{ id: 'idp', workspaceId: 'workspace-1', type: 'saml', name: 'Okta', issuer: 'https://idp.example.com', scopes: [], domains: [], enabled: true, enforced: false, discoveryStatus: 'verified', createdAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-01T00:00:00Z' }] })
  render(<I18nProvider><IdentityProviderSettingsPage data={data} providerId="idp" onReload={vi.fn().mockResolvedValue(undefined)} onBack={vi.fn()}/></I18nProvider>)
  expect(screen.getByRole('textbox', { name: 'SCIM base URL' })).toHaveValue(`${window.location.origin}/scim/v2/workspace`)
  expect(await screen.findByText('Okta SCIM')).toBeInTheDocument()
  expect(screen.getByText(/Last used/)).toBeInTheDocument()
  expect(screen.queryByText('Old SCIM')).not.toBeInTheDocument()
  expect(screen.queryByText('No SCIM tokens')).not.toBeInTheDocument()
})

it('shows the deprovisioning setting and saves team group mappings', async () => {
  vi.mocked(listSCIMTokens).mockResolvedValue([])
  vi.mocked(updateWorkspacePreferences).mockResolvedValue({} as never)
  const user = userEvent.setup()
  const removing = makeBootstrap({ identityProviders: [provider] })
  removing.workspaceSettings = { ...removing.workspaceSettings, scimDeprovisionAction: 'remove' }
  const { unmount } = render(<I18nProvider><IdentityProviderSettingsPage data={removing} providerId="idp" onReload={vi.fn().mockResolvedValue(undefined)} onBack={vi.fn()}/></I18nProvider>)
  expect(screen.getByRole('combobox', { name: 'When a user is deprovisioned' })).toHaveTextContent('Remove from workspace')
  expect(screen.getByText(/Removed from the workspace and its teams/)).toBeInTheDocument()
  unmount()

  const data = makeBootstrap({ identityProviders: [provider] })
  render(<I18nProvider><IdentityProviderSettingsPage data={data} providerId="idp" onReload={vi.fn().mockResolvedValue(undefined)} onBack={vi.fn()}/></I18nProvider>)
  expect(screen.getByRole('combobox', { name: 'When a user is deprovisioned' })).toHaveTextContent('Suspend')
  const team = data.teams[0]
  await user.type(screen.getByRole('textbox', { name: `IdP group for ${team.name}` }), ' Engineering ')
  await user.click(screen.getByRole('button', { name: 'Save team groups' }))
  await waitFor(() => expect(updateWorkspacePreferences).toHaveBeenCalledWith(expect.objectContaining({ scimTeamGroupMapping: { [team.id]: 'Engineering' } })))
})

it('follows each saved group separately and drops removed mappings and provider drafts', async () => {
  vi.mocked(listSCIMTokens).mockResolvedValue([])
  const data = makeBootstrap({ identityProviders: [provider] })
  const team = data.teams[0]
  const page = (guest: string, mapping: Record<string, string>, id = provider.id) => {
    const workspaceSettings = { ...data.workspaceSettings, scimRoleGroups: { admin: 'Admins', guest }, scimTeamGroupMapping: mapping }
    const current = { ...data, workspaceSettings, identityProviders: [{ ...provider, id }] }
    return <I18nProvider><IdentityProviderSettingsPage data={current} providerId={id} onReload={vi.fn()} onBack={vi.fn()}/></I18nProvider>
  }
  const { rerender } = render(page('Guests', { [team.id]: 'Test' }))
  await screen.findByText('No SCIM tokens')
  const admin = screen.getByPlaceholderText('admin-group')
  const group = screen.getByLabelText(`IdP group for ${team.name}`)
  fireEvent.change(group, { target: { value: 'Unsaved team' } })
  admin.focus()
  fireEvent.change(admin, { target: { value: 'Unsaved' } })
  rerender(page('Visitors', { [team.id]: 'Test' }))
  expect(admin).toHaveFocus()
  expect.soft(admin).toHaveValue('Unsaved')
  expect.soft(group).toHaveValue('Unsaved team')
  expect(screen.getByPlaceholderText('guest-group')).toHaveValue('Visitors')
  rerender(page('Visitors', {}))
  expect(group).toHaveValue('')
  fireEvent.change(group, { target: { value: 'New draft' } })
  rerender(page('Guests', {}))
  expect(group).toHaveValue('New draft')
  rerender(page('Guests', { [team.id]: 'New draft' }))
  rerender(page('Guests', { [team.id]: 'Renamed' }))
  expect(group).toHaveValue('Renamed')
  rerender(page('Guests', {}, 'other'))
  expect(screen.getByPlaceholderText('admin-group')).toHaveValue('Admins')
  expect(updateWorkspacePreferences).not.toHaveBeenCalled()
})

it('patches only edited groups, explicitly clears a team and follows normalized names', async () => {
  vi.mocked(listSCIMTokens).mockResolvedValue([])
  const data = makeBootstrap({ identityProviders: [provider] })
  const team = data.teams[0]
  const teams = [team, { ...team, id: 'other', name: 'Other' }]
  const user = userEvent.setup()
  const page = (admin: string, mapping: Record<string, string>) => {
    const workspaceSettings = { ...data.workspaceSettings, scimRoleGroups: { admin, member: 'Staff' }, scimTeamGroupMapping: mapping }
    return <I18nProvider><IdentityProviderSettingsPage data={{ ...data, teams, workspaceSettings }} providerId="idp" onReload={vi.fn()} onBack={vi.fn()}/></I18nProvider>
  }
  const { rerender } = render(page('Admins', { [team.id]: 'A', other: 'B' }))
  const group = screen.getByLabelText(`IdP group for ${team.name}`)
  const admin = screen.getByPlaceholderText('admin-group')
  fireEvent.change(admin, { target: { value: ' Mine ' } })
  await user.clear(group)
  const saved = { ...data.workspaceSettings, scimTeamGroupMapping: { other: 'B' }, scimRoleGroups: { admin: 'Admins', member: 'Staff' } }
  vi.mocked(updateWorkspacePreferences).mockResolvedValueOnce(saved).mockResolvedValueOnce({ ...saved, scimRoleGroups: { ...saved.scimRoleGroups, admin: 'Mine' } })
  await user.click(screen.getByText('Save team groups'))
  expect.soft(updateWorkspacePreferences).toHaveBeenNthCalledWith(1, { scimTeamGroupMapping: { [team.id]: '' } })
  rerender(page('Admins', { other: 'B' }))
  expect(group).toHaveValue('')
  expect(admin).toHaveValue(' Mine ')
  await user.click(screen.getByText('Save role groups'))
  expect.soft(updateWorkspacePreferences).toHaveBeenNthCalledWith(2, { scimRoleGroups: { admin: 'Mine' } })
  expect.soft(admin).toHaveValue('Mine')
  rerender(page('Mine', { other: 'B' }))
  rerender(page('Peer', { [team.id]: 'C', other: 'B' }))
  expect(admin).toHaveValue('Peer')
  expect(group).toHaveValue('C')
})

it('keeps a later edit when a submitted clear is acknowledged', async () => {
  vi.mocked(listSCIMTokens).mockResolvedValue([])
  const data = makeBootstrap({ identityProviders: [provider] })
  const team = data.teams[0]
  const page = (mapping: Record<string, string>) => <I18nProvider><IdentityProviderSettingsPage
    data={{ ...data, workspaceSettings: { ...data.workspaceSettings, scimTeamGroupMapping: mapping } }}
    providerId="idp" onReload={vi.fn()} onBack={vi.fn()}/></I18nProvider>
  const { rerender } = render(page({ [team.id]: 'A' }))
  const group = screen.getByLabelText(`IdP group for ${team.name}`)
  let finish!: () => void
  vi.mocked(updateWorkspacePreferences).mockImplementationOnce(() => new Promise(resolve => {
    finish = () => resolve({ ...data.workspaceSettings, scimTeamGroupMapping: {} })
  }))
  fireEvent.change(group, { target: { value: '' } })
  fireEvent.click(screen.getByText('Save team groups'))
  fireEvent.change(group, { target: { value: 'Later' } })
  await act(async () => finish())
  rerender(page({}))
  expect(group).toHaveValue('Later')
})

it.each(['padded', 'partial', 'untouched'])('reconciles only the matching team group during refresh (%s)', async kind => {
  vi.mocked(listSCIMTokens).mockResolvedValue([])
  const data = makeBootstrap({ identityProviders: [provider] })
  const first = data.teams[0]
  const teams = [first, { ...first, id: 'second', name: 'Second' }]
  const settings = (a: string, b: string) => ({ ...data.workspaceSettings, scimTeamGroupMapping: { [first.id]: a, second: b } })
  const page = (a: string, b: string) => <I18nProvider><IdentityProviderSettingsPage
    data={{ ...data, teams, workspaceSettings: settings(a, b) }} providerId="idp" onReload={vi.fn()} onBack={vi.fn()}/></I18nProvider>
  const { rerender } = render(page('A', 'B'))
  const group = (name: string) => screen.getByLabelText('IdP group for ' + name)
  const edit = (name: string, value: string) => fireEvent.change(group(name), { target: { value } })
  const submit = () => fireEvent.click(screen.getByText('Save team groups'))
  const a = kind === 'padded' ? 'A' : 'Updated'
  const b = kind === 'untouched' ? 'B' : 'New'
  let finish!: () => void
  const save = vi.mocked(updateWorkspacePreferences)
  save.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(settings(a, b)) }))
    .mockResolvedValueOnce(settings('Again', 'Peer'))
  edit(first.name, ' ' + a + ' ')
  if (kind !== 'untouched') edit('Second', ' New ')
  submit()
  rerender(kind === 'untouched' ? page('A', 'Peer') : page(a, 'B'))
  if (kind === 'partial') rerender(page('First peer', 'B'))
  await act(async () => finish())
  if (kind === 'partial') expect(group(first.name)).toHaveValue('First peer')
  expect.soft(group('Second')).toHaveValue(kind === 'untouched' ? 'Peer' : 'New')
  if (kind !== 'untouched') {
    rerender(page(a, b))
    rerender(page(a, 'Peer'))
  }
  expect.soft(group('Second')).toHaveValue('Peer')
  edit(first.name, 'Again')
  await act(async () => { submit() })
  expect(save).toHaveBeenNthCalledWith(2, { scimTeamGroupMapping: { [first.id]: 'Again' } })
})

for (const kind of ['team', 'role']) {
  it.each(['together', 'alone', 'separately', 'refused'])(`saves a restored ${kind} name while the first save is pending (%s)`, async mode => {
    vi.mocked(listSCIMTokens).mockResolvedValue([])
    const data = makeBootstrap({ identityProviders: [provider] })
    const teams = [data.teams[0], { ...data.teams[0], id: 'second', name: 'Second' }]
    const field = kind === 'team' ? 'scimTeamGroupMapping' : 'scimRoleGroups'
    const [first, second] = kind === 'team' ? teams.map(team => team.id) : ['admin', 'member']
    let stored = { [first]: 'A', [second]: 'B' }
    const snapshot = () => ({ ...data.workspaceSettings, [field]: stored })
    const page = () => <I18nProvider><IdentityProviderSettingsPage data={{ ...data, teams, workspaceSettings: snapshot() }}
      providerId={provider.id} onReload={vi.fn()} onBack={vi.fn()}/></I18nProvider>
    const { rerender } = render(page())
    const input = (index: number) => kind === 'team' ? screen.getByLabelText('IdP group for ' + teams[index].name)
      : screen.getByPlaceholderText(index ? 'member-group' : 'admin-group')
    const edit = (index: number, value: string) => fireEvent.change(input(index), { target: { value } })
    const submit = () => fireEvent.click(screen.getByText('Save ' + kind + ' groups'))
    let finish!: () => void
    const save = vi.mocked(updateWorkspacePreferences).mockImplementation(patch => {
      stored = { ...stored, ...patch[field] }
      const reply = snapshot()
      return stored[first] === 'New' && !finish ? new Promise(resolve => { finish = () => resolve(reply) }) : Promise.resolve(reply)
    })
    edit(0, 'New')
    submit()
    expect(save).toHaveBeenCalledExactlyOnceWith({ [field]: { [first]: 'New' } })
    const separate = mode === 'separately' || mode === 'refused'
    if (separate) {
      if (mode === 'refused') save.mockRejectedValueOnce(new Error('Refused'))
      edit(1, 'C')
      await act(async () => { submit() })
      expect(save).toHaveBeenNthCalledWith(2, { [field]: { [second]: 'C' } })
    }
    edit(0, 'A')
    if (mode === 'together') edit(1, 'C')
    await act(async () => { submit() })
    expect.soft(save).toHaveBeenCalledTimes(separate ? 3 : 2)
    expect.soft(save).toHaveBeenLastCalledWith({ [field]: mode === 'together' || mode === 'refused' ? { [first]: 'A', [second]: 'C' } : { [first]: 'A' } })
    await act(async () => finish())
    rerender(page())
    expect.soft(stored).toEqual({ [first]: 'A', [second]: mode === 'alone' ? 'B' : 'C' })
    expect(input(0)).toHaveValue('A')
    expect(input(1)).toHaveValue(mode === 'alone' ? 'B' : 'C')
  })
}
