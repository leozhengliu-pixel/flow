import { fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, teammate } from '@/test/fixtures'
import { WorkspaceMembersPage } from './workspace-members-page'

it.each(['workspace', 'epoch'])('clears selected people and staged dialogs when the %s changes', scope => {
  const sync = { schema: 2 as const, authzEpoch: 'epoch', head: '1', capabilities: ['resource-windows'], collections: {}, revision: 0 }
  const data = makeBootstrap({ sync, viewerRole: 'admin', members: [{ user: teammate, role: 'member', status: 'active', joinedAt: '2026-11-12' }], invitations: [], teamMembers: [] })
  const onReload = vi.fn().mockResolvedValue(undefined)
  const shell = (current: typeof data) => <I18nProvider><MemoryRouter><WorkspaceMembersPage data={current} onReload={onReload}/></MemoryRouter></I18nProvider>
  const view = render(shell(data))
  fireEvent.click(screen.getByRole('checkbox'))
  expect(screen.getByRole('toolbar', { name: 'Selected members' })).toBeInTheDocument()
  fireEvent.click(screen.getByRole('button', { name: 'Invite' }))
  expect(screen.getByRole('dialog')).toBeInTheDocument()
  const next = scope === 'workspace'
    ? { ...data, workspace: { ...data.workspace, id: 'next-workspace', urlKey: 'next-workspace' } }
    : { ...data, sync: { ...sync, authzEpoch: 'revoked' }, members: [] }
  view.rerender(shell(next))
  expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  expect(screen.queryByRole('toolbar', { name: 'Selected members' })).not.toBeInTheDocument()
})
