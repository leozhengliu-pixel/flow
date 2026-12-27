import { fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, teammate } from '@/test/fixtures'
import type { BootstrapData } from '@/types/flow'
import { WorkspaceMembersPage } from './workspace-members-page'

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
  expect(screen.queryByRole('toolbar', { name: 'Selected members' })).not.toBeInTheDocument()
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
