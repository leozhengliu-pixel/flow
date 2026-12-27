import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import { Editor } from '@tiptap/core'
import { editorViewport } from '@/test/editor-viewport'
import { I18nProvider } from '@/i18n/i18n'
import type { Initiative, InitiativeUpdate, User } from '@/types/flow'
import { InitiativesPage } from './initiatives-page'

const viewer = { id: 'u1', displayName: 'Ada', name: 'Ada' } as User
const initiative = { id: 'init-1', name: 'Launch', color: '#5E6AD2', icon: 'Initiative', status: 'active', health: 'onTrack', priority: 1, position: 0, createdAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-01T00:00:00Z', projectIds: [], labelIds: [], subscribed: false } as unknown as Initiative

function page(displayDefault: { properties: string[] }, updates: InitiativeUpdate[] = []) {
  return <I18nProvider><InitiativesPage initiatives={[initiative]} initiativeUpdates={{ [initiative.id]: updates }} projects={[]} projectUpdates={{}} users={[viewer]} teams={[]} labels={[]} viewer={viewer} view="all" displayDefault={displayDefault}
    onViewChange={vi.fn()} onOpen={vi.fn()} onCreate={vi.fn()} onCreateLabel={vi.fn()} onCreateUpdate={vi.fn()} onUpdate={vi.fn()} onDelete={vi.fn()} onCreateReminder={vi.fn()} onSetDefault={vi.fn()}/></I18nProvider>
}

it('mounts only the visible update editors in the initiative list panel', () => {
  localStorage.clear()
  const show = editorViewport()
  const mounts = vi.spyOn(Editor.prototype, 'mount')
  try {
    const updates: InitiativeUpdate[] = Array.from({ length: 20 }, (_, i) => ({
      id: String(i), initiativeId: initiative.id, body: `**Update ${i}**`, health: 'onTrack',
      createdAt: '2026-10-01T00:00:00Z', user: viewer, comments: [], reactions: {}, attachments: [],
    }))
    render(page({ properties: ['health'] }, updates))
    fireEvent.click(screen.getByRole('button', { name: /on track/i }))
    const first = screen.getByText('Update 0').closest('article')!
    const last = screen.getByText('Update 19').closest('article')!
    expect(mounts).not.toHaveBeenCalled()
    show([first])
    expect(mounts).toHaveBeenCalledTimes(1)
    expect(last.querySelector('p strong')).toHaveTextContent('Update 19')
    show([last])
    show([first])
    expect(mounts).toHaveBeenCalledTimes(2)
  } finally {
    mounts.mockRestore()
    vi.unstubAllGlobals()
  }
})

describe('InitiativesPage display default', () => {
  it('follows the default the server confirms after mounting from cached data', () => {
    localStorage.clear()
    const view = render(page({ properties: ['status'] }))
    expect(screen.getByRole('button', { name: 'Order by Status' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Order by Priority' })).not.toBeInTheDocument()
    view.rerender(page({ properties: ['priority'] }))
    expect(screen.getByRole('button', { name: 'Order by Priority' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Order by Status' })).not.toBeInTheDocument()
  })
})
