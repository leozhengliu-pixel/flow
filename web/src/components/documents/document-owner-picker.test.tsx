import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { applyMemberStatusChange } from '@/lib/member-status-realtime'
import { makeBootstrap, teammate, viewer } from '@/test/fixtures'
import type { FlowDocument } from '@/types/flow'
import { DocumentOwnerPicker } from './document-owner-picker'

it.each(['Alexandra Montgomery', '王明'])('keeps the creator checked when searching for their current name %s', async displayName => {
  const user = userEvent.setup()
  const creator = { ...viewer, name: 'Flow user', displayName: 'Flow user' }
  const current = { ...creator, displayName }
  const data = makeBootstrap({ viewer: current, users: [current, teammate] })
  const ctx = { data, reload: vi.fn(), navigate: vi.fn(), t: (source: string) => source }
  const document = { id: 'doc', creator, permissions: [{ subjectId: creator.id, subjectType: 'user', role: 'owner' }] } as FlowDocument
  render(<I18nProvider><DocumentOwnerPicker open ctx={ctx} document={document} trigger="Owner"/></I18nProvider>)
  await user.type(screen.getByRole('textbox'), displayName)
  const owner = screen.getByRole('option', { name: displayName, selected: true })
  expect(owner).toBeVisible()
  expect(owner).toHaveAttribute('aria-checked', 'true')
})

it('builds the owner options on open and shows the current selection', async () => {
  const user = userEvent.setup()
  const data = makeBootstrap()
  const scan = vi.spyOn(data.users, 'filter')
  const ctx = { data, reload: vi.fn(), navigate: vi.fn(), t: (source: string) => source }
  const document = { id: 'document-1', creator: viewer } as FlowDocument
  render(<I18nProvider><DocumentOwnerPicker ctx={ctx} document={document} trigger="Viewer"/></I18nProvider>)
  const trigger = screen.getByRole('button', { name: 'Change owner' })
  expect(trigger).toHaveAttribute('aria-expanded', 'false')
  expect(scan).not.toHaveBeenCalled()

  await user.tab()
  expect(trigger).toHaveFocus()
  await user.keyboard('{Enter}')
  expect(scan).toHaveBeenCalled()
  expect(await screen.findByRole('option', { name: 'Viewer' })).toHaveAttribute('aria-checked', 'true')
  expect(screen.getByRole('option', { name: 'No owner' })).toBeVisible()
  expect(screen.getByRole('option', { name: 'Teammate' })).toBeVisible()
})

it('offers only active members for a new owner and keeps an inactive owner checked and clearable', async () => {
  const data = makeBootstrap({ members: [viewer, teammate].map(user => ({ user, role: 'member', status: 'active', joinedAt: '' })) })
  const ctx = { data, reload: vi.fn(), navigate: vi.fn(), t: (source: string) => source }
  const view = (directory: typeof data, owner: string) => <I18nProvider><DocumentOwnerPicker open ctx={{ ...ctx, data: directory }}
    document={{ id: 'doc', creator: viewer, permissions: [{ subjectId: owner, subjectType: 'user', role: 'owner' }] } as FlowDocument} trigger="Owner"/></I18nProvider>
  const { rerender } = render(view(data, viewer.id))
  expect(await screen.findByRole('option', { name: 'Teammate' })).toBeVisible()
  const suspended = applyMemberStatusChange(data, { userId: teammate.id, status: 'suspended' })
  rerender(view(suspended, viewer.id))
  expect(screen.queryByRole('option', { name: 'Teammate' })).toBeNull()
  rerender(view({ ...suspended, users: data.users }, viewer.id))
  expect(screen.queryByRole('option', { name: 'Teammate' })).toBeNull()
  rerender(view(applyMemberStatusChange(suspended, { userId: viewer.id, status: 'departed' }), teammate.id))
  expect(screen.queryByRole('option', { name: 'Viewer' })).toBeNull()
  expect(screen.getByRole('option', { name: 'Teammate' })).toHaveAttribute('aria-checked', 'true')
  rerender(view({ ...data, users: [viewer] }, teammate.id))
  expect(screen.getByRole('option', { name: 'Unknown user' })).toHaveAttribute('aria-checked', 'true')
  expect(screen.getByRole('option', { name: 'No owner' })).toBeVisible()
})
