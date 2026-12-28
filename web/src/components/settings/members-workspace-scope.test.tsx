import userEvent from '@testing-library/user-event'
import { inviteMembers } from '@/lib/api'
import { fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, teammate } from '@/test/fixtures'
import type { BootstrapData } from '@/types/flow'
import { WorkspaceMembersPage } from './workspace-members-page'

vi.mock('@/lib/api', async original => ({ ...await original<typeof import('@/lib/api')>(), inviteMembers: vi.fn() }))

const sync = { schema: 2 as const, authzEpoch: 'epoch', head: '1', capabilities: ['resource-windows'], collections: {}, revision: 0 }
const data = makeBootstrap({ sync, viewerRole: 'admin', members: [{ user: teammate, role: 'member', status: 'active', joinedAt: '2026-11-12' }], invitations: [], teamMembers: [] })

function renderMembers(initial: BootstrapData) {
  const onReload = vi.fn().mockResolvedValue(undefined)
  const shell = (current: BootstrapData) => <I18nProvider><MemoryRouter><WorkspaceMembersPage data={current} onReload={onReload}/></MemoryRouter></I18nProvider>
  const view = render(shell(initial))
  return (current: BootstrapData) => view.rerender(shell(current))
}

it.each(['workspace', 'epoch'])('clears selected people and staged dialogs when the %s changes', scope => {
  const replace = renderMembers(data)
  fireEvent.click(screen.getByRole('checkbox'))
  expect(screen.getByRole('toolbar', { name: 'Selected members' })).toBeInTheDocument()
  fireEvent.click(screen.getByRole('button', { name: 'Invite' }))
  expect(screen.getByRole('dialog')).toBeInTheDocument()
  const next = scope === 'workspace'
    ? { ...data, workspace: { ...data.workspace, id: 'next-workspace', urlKey: 'next-workspace' } }
    : { ...data, sync: { ...sync, authzEpoch: 'revoked' }, members: [] }
  replace(next)
  expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  expect(screen.queryByRole('toolbar', { name: 'Selected members' })).not.toBeInTheDocument()
})

it('keeps the invite draft when the first directory epoch arrives for the same viewer', () => {
  const replace = renderMembers({ ...data, sync: undefined })
  fireEvent.click(screen.getByRole('checkbox'))
  fireEvent.click(screen.getByRole('button', { name: 'Invite' }))
  fireEvent.change(screen.getByRole('textbox', { name: 'Email' }), { target: { value: 'invitee@example.test' } })

  replace(data)

  expect(screen.getByRole('dialog')).toHaveAttribute('data-state', 'open')
  expect(screen.getByRole('textbox', { name: 'Email' })).toHaveValue('invitee@example.test')
  fireEvent.click(screen.getByRole('button', { name: 'Close modal dialog' }))
  expect(screen.getByRole('toolbar', { name: 'Selected members' })).toHaveTextContent('1 selected')
  expect(screen.getByRole('checkbox')).toBeChecked()
})
it('indexes workspace memberships once for the visible rows', () => {
  const scans = vi.spyOn(data.teamMembers, 'some')
  renderMembers(data)
  expect(scans).not.toHaveBeenCalled()
})
it('drops removed teams and counts duplicate memberships once on screen', () => {
  const link = { userId: teammate.id, teamId: data.teams[0].id, role: 'member' as const, joinedAt: '' }
  const replace = renderMembers({ ...data, teamMembers: [link, link] })
  expect(screen.getByTitle(data.teams[0].name)).toHaveTextContent('1 team')
  replace(data)
  expect(screen.queryByTitle(data.teams[0].name)).toBeNull()
})

it('keeps eligible selections on a new epoch and drops removed and suspended people for good', () => {
  const other = { ...data.members[0], user: { ...teammate, id: 'other', name: 'other' } }
  const replace = renderMembers({ ...data, members: [other, ...data.members] })
  for (const box of screen.getAllByRole('checkbox')) fireEvent.click(box)
  const fresh = { ...data, sync: { ...sync, authzEpoch: 'next' } }
  replace(fresh)
  expect(screen.getByRole('checkbox')).toBeChecked()
  expect(screen.getByRole('toolbar')).toHaveTextContent('1 selected')
  replace({ ...fresh, sync, members: [other, { ...data.members[0], status: 'suspended' }] })
  expect(screen.queryByRole('toolbar')).toBeNull()
  replace(data)
  expect(screen.getByRole('checkbox')).not.toBeChecked()
})

it('keeps the focused invite across epochs and clears it when invitation rights change', () => {
  const replace = renderMembers(data)
  fireEvent.click(screen.getByRole('button', { name: 'Invite' }))
  const email = screen.getByRole('textbox', { name: 'Email' })
  fireEvent.change(email, { target: { value: 'later@example.test' } })
  const fresh = { ...data, sync: { ...sync, authzEpoch: 'next' } }
  replace(fresh)
  expect(email).toHaveFocus()
  expect(email).toHaveValue('later@example.test')
  replace({ ...fresh, workspaceSettings: { ...data.workspaceSettings, invitePermission: 'owners' } })
  expect(screen.queryByRole('dialog')).toBeNull()
  expect(screen.queryByRole('button', { name: 'Invite' })).toBeNull()
  replace(data)
  fireEvent.click(screen.getByRole('button', { name: 'Invite' }))
  expect(screen.getByRole('textbox', { name: 'Email' })).toHaveValue('')
  replace({ ...data, viewer: teammate })
  expect(screen.queryByRole('dialog')).toBeNull()
})

it.each([true, false])('sends only current team IDs after a directory update, all removed %s', async all => {
  vi.mocked(inviteMembers).mockClear().mockResolvedValue([])
  const user = userEvent.setup()
  const other = { ...data.teams[0], name: 'Design', id: 'team-2', key: 'DES' }
  const replace = renderMembers({ ...data, teams: [...data.teams, other] })
  await user.click(screen.getByRole('button', { name: 'Invite' }))
  fireEvent.change(screen.getByRole('textbox', { name: 'Email' }), { target: { value: 'invitee@example.test' } })
  const picker = screen.getByRole('combobox', { name: 'Add to team' })
  for (const team of [...data.teams, other]) {
    await user.click(picker)
    await user.click(await screen.findByRole('option', { name: new RegExp(team.name) }))
    expect(picker).toHaveTextContent(team.key)
  }
  replace({ ...data, sync: { ...sync, authzEpoch: 'next' }, teams: all ? [] : [other] })
  if (!all) expect(picker).toHaveTextContent('DES')
  expect(inviteMembers).not.toHaveBeenCalled()
  await user.click(screen.getByRole('button', { name: 'Send invites' }))
  expect(inviteMembers).toHaveBeenCalledExactlyOnceWith('workspace', { emails: ['invitee@example.test'], role: 'member', teamIds: all ? [] : [other.id] })
})
