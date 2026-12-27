import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import type { Issue } from '@/types/flow'
import { clearNavigationCache } from '@/lib/navigation-cache'
import { IssueRelationChip } from './issue-relation-chip'
import { relatedIssueCacheSize } from './related-issue-cache'

const fetchIssueRecord = vi.hoisted(() => vi.fn())
vi.mock('@/lib/api', () => ({ fetchIssueRecord }))

const related = { id: 'issue-2', identifier: 'FLO-54', title: 'REL test B blocked', state: { id: 's1', name: 'Todo', type: 'unstarted', color: '#e2e2e2' } } as unknown as Issue

describe('IssueRelationChip', () => {
  it('opens a hover card with the related issue, fetched when the paged list only has its id', async () => {
    fetchIssueRecord.mockResolvedValue(related)
    const { container } = render(<IssueRelationChip kind="blocks" count={1} ids={['issue-2']} />)
    const chip = container.querySelector('[data-relation="blocks"]') as HTMLElement
    expect(chip).toHaveAttribute('aria-label', 'Blocking 1 issue')
    expect(chip).toHaveTextContent('1')
    await userEvent.hover(chip)
    await waitFor(() => expect(screen.getByText('REL test B blocked')).toBeInTheDocument())
    expect(screen.getByText('FLO-54')).toBeInTheDocument()
    expect(screen.getByText('Todo')).toBeInTheDocument()
    expect(fetchIssueRecord).toHaveBeenCalledWith('issue-2')
  })

  it('releases a settled read when the last related issue card closes', async () => {
    clearNavigationCache()
    fetchIssueRecord.mockResolvedValue(related)
    const card = render(<IssueRelationChip kind="blocks" count={1} ids={[related.id]} />)
    await userEvent.hover(card.container.querySelector('[data-relation="blocks"]') as HTMLElement)
    expect(await screen.findByText(related.title)).toBeInTheDocument()
    expect(relatedIssueCacheSize()).toBe(1)
    card.unmount()
    expect(relatedIssueCacheSize()).toBe(0)
  })

  it('shares a pending read across a reopen and retries a failed read on the next hover', async () => {
    fetchIssueRecord.mockClear()
    let reject!: (error: Error) => void
    const read = new Promise<Issue>((_, fail) => { reject = fail })
    fetchIssueRecord.mockReturnValueOnce(read).mockResolvedValue(related)
    const open = async () => {
      const card = render(<IssueRelationChip kind="blocks" count={1} ids={[related.id]} />)
      await userEvent.hover(card.container.querySelector('[data-relation="blocks"]') as HTMLElement)
      await screen.findByText('…')
      return card
    }
    const first = await open()
    first.unmount()
    const second = await open()
    expect(fetchIssueRecord).toHaveBeenCalledOnce()
    reject(new Error('busy'))
    second.unmount()
    await waitFor(() => expect(relatedIssueCacheSize()).toBe(0))
    const third = render(<IssueRelationChip kind="blocks" count={1} ids={[related.id]} />)
    await userEvent.hover(third.container.querySelector('[data-relation="blocks"]') as HTMLElement)
    expect(await screen.findByText(related.title)).toBeInTheDocument()
    expect(fetchIssueRecord).toHaveBeenCalledTimes(2)
  })

  it('renders only the glyph on a compact chip without ids', () => {
    const { container } = render(<IssueRelationChip kind="blocked_by" count={2} compact />)
    const chip = container.querySelector('[data-relation="blocked_by"]') as HTMLElement
    expect(chip).toHaveAttribute('aria-label', 'Blocked by 2 issues')
    expect(chip).toHaveTextContent('')
  })

  it('forgets fetched related issues on logout and account switch', async () => {
    fetchIssueRecord.mockResolvedValue(related)
    const { container } = render(<IssueRelationChip kind="blocks" count={1} ids={['issue-9']} />)
    await userEvent.hover(container.querySelector('[data-relation="blocks"]') as HTMLElement)
    await waitFor(() => expect(relatedIssueCacheSize()).toBeGreaterThan(0))
    clearNavigationCache()
    expect(relatedIssueCacheSize()).toBe(0)
  })
})
