import userEvent from '@testing-library/user-event'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { describe, expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, makeIssue, viewer } from '@/test/fixtures'
import type { ActivityEvent } from '@/types/flow'
import { ActivityTimeline } from './activity-timeline'

vi.mock('@/hooks/use-phone-layout', () => ({ usePhoneLayout: () => true }))

describe('phone issue activity', () => {
  it('renders plain issue links and distinct relationship glyphs', () => {
    const target = makeIssue({ id: 'target', identifier: 'MOB-2', title: '[mobile] Related issue' })
    const context = makeBootstrap({ issues: [target] })
    const events: ActivityEvent[] = ['blocks', 'related'].map((type, index) => ({ id: `event-${index}`, type: 'issue.relation_added', actor: viewer, createdAt: new Date(2026, 9, 1, 0, index).toISOString(), metadata: { type, relatedIssueId: target.id } }))
    const { container } = render(<MemoryRouter><I18nProvider><ActivityTimeline events={events} comments={[]} context={context} viewerId={viewer.id} onReply={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}/></I18nProvider></MemoryRouter>)
    const links = container.querySelectorAll('.activity-relation-link')
    expect(links).toHaveLength(2)
    for (const link of links) {
      expect(link).toHaveTextContent('MOB-2 [mobile] Related issue')
      expect(link.getAttribute('href')).toContain('/issue/MOB-2')
    }
    expect(container.querySelector('[data-action-glyph=blocking] path')).toHaveAttribute('d', expect.stringContaining('M10.7461 1'))
    expect(container.querySelector('[data-action-glyph=related] path')).toHaveAttribute('d', expect.stringContaining('m8.88 7'))
  })
})

function renderPhoneComment() {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  onTestFinished(() => { vi.unstubAllGlobals() })
  const comment = { id: 'one', version: 1, body: 'Hello', user: viewer, createdAt: '2026-09-02T00:00:00Z', reactions: {} }
  render(<I18nProvider><ActivityTimeline events={[]} comments={[comment]} viewerId={viewer.id}
    onReply={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()}/></I18nProvider>)
}

it.each(['click', 'contextMenu'] as const)('returns focus to Comment options after a phone %s and Escape', async action => {
  const user = userEvent.setup()
  renderPhoneComment()
  const timestamp = screen.getByRole('link')
  const trigger = screen.getByLabelText('Comment options')
  act(() => timestamp.focus())
  expect(timestamp).toHaveFocus()
  fireEvent[action](trigger)
  expect(screen.getByRole('dialog')).toBeVisible()
  await user.keyboard('{Escape}')
  await waitFor(() => expect(trigger).toHaveFocus())
})

it.for(['Comment options', 'Add reaction'])('opens %s on the first phone tap', async label => {
  const user = userEvent.setup()
  renderPhoneComment()
  const trigger = screen.getByLabelText(label)
  expect(trigger).toHaveAttribute('aria-haspopup', 'dialog')
  expect(trigger).toHaveAttribute('aria-expanded', 'false')
  await user.pointer({ keys: '[TouchA]', target: trigger })
  expect(trigger).toHaveAttribute('aria-expanded', 'true')
  expect(screen.getByRole('dialog')).toBeVisible()
  if (label === 'Add reaction') expect(screen.getByLabelText('Search emoji…')).toHaveFocus()
  else expect(screen.getByText('Edit comment')).toBeVisible()
})
