import userEvent from "@testing-library/user-event"
import { initiativePath, parseAppRoute } from "@/lib/app-routes"
import { fireEvent, render, screen } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import type { Initiative, InitiativeUpdate, User } from '@/types/flow'
import { InitiativeLatestUpdate } from './initiative-latest-update'

describe('InitiativeLatestUpdate', () => {
  it.each([{ age: 25 * 60_000, timeLabel: '25min ago' }, { age: 22 * 86_400_000, timeLabel: '22d ago' }])('renders update data and compact age $timeLabel', ({ age, timeLabel }) => {
    const onOpen = vi.fn()
    const user = { id: 'viewer', name: 'Reviewer', displayName: 'Reviewer' } as User
    const update: InitiativeUpdate = { id: 'update', initiativeId: 'initiative', body: 'Delivery is on schedule.', health: 'onTrack', user, createdAt: new Date(Date.now() - age).toISOString(), comments: [], reactions: {}, attachments: [] }
    render(<I18nProvider><InitiativeLatestUpdate initiative={{ id: 'initiative' } as Initiative} update={update} viewer={user} onOpen={onOpen} onReload={vi.fn()}/></I18nProvider>)
    expect(screen.getByText('Delivery is on schedule.')).toBeInTheDocument()
    expect(screen.getByText('On track')).toBeInTheDocument()
    expect(screen.getByText('Reviewer')).toBeInTheDocument()
    expect(screen.getByText(timeLabel)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Comments' })).toHaveClass('ui-pill')
    expect(screen.getByRole('button', { name: 'Comments' }).querySelector('[data-toolbar-glyph="comment"]')).not.toBeNull()
    fireEvent.click(screen.getByRole('button', { name: 'Comments' }))
    expect(onOpen).toHaveBeenCalledOnce()
    fireEvent.click(screen.getByText('Update', { exact: true }))
    expect(onOpen).toHaveBeenCalledTimes(2)
  })
})

it('opens the copied initiative update from a page with a fragment', async () => {
  const user = userEvent.setup()
  const viewer = { id: 'viewer', name: 'Reviewer', displayName: 'Reviewer' } as User
  const initiative = { id: 'i1', slugId: 'plan' } as Initiative
  const update: InitiativeUpdate = { id: 'initiative_update_1798400000000000000_0123456789', initiativeId: initiative.id, body: 'Notes', health: 'onTrack', user: viewer, createdAt: new Date().toISOString(), comments: [], reactions: {}, attachments: [] }
  const before = location.href
  history.replaceState(null, '', initiativePath('workspace', initiative) + '#heading')
  try {
    render(<I18nProvider><InitiativeLatestUpdate initiative={initiative} update={update} viewer={viewer} onOpen={vi.fn()} onReload={vi.fn()}/></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Update actions' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Copy link' }))
    const url = new URL(await navigator.clipboard.readText())
    expect(parseAppRoute(url.pathname, url.search, url.hash)).toMatchObject({ kind: 'initiative', tab: 'activity', initiativeSlugId: initiative.slugId, updateId: update.id })
  } finally { history.replaceState(null, '', before) }
})
