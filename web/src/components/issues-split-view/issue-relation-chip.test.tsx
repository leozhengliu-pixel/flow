import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import type { Issue } from '@/types/flow'
import { clearNavigationCache } from '@/lib/navigation-cache'
import { IssueRelationChip } from './issue-relation-chip'
import { fetched, relatedIssueCacheSize } from './related-issue-cache'

const fetchIssueRecord = vi.hoisted(() => vi.fn())
vi.mock('@/lib/api', () => ({ fetchIssueRecord }))

const related = { id: 'issue-2', identifier: 'FLO-54', title: 'REL test B blocked', state: { id: 's1', name: 'Todo', type: 'unstarted', color: '#e2e2e2' } } as unknown as Issue

describe('IssueRelationChip', () => {
  async function open() {
    const card = render(<IssueRelationChip kind="blocks" count={1} ids={[related.id]} />)
    await userEvent.hover(card.container.querySelector('[data-relation="blocks"]') as HTMLElement)
    return card
  }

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

  it('keeps only the card fields after a shared read settles and reopens without fetching', async () => {
    clearNavigationCache()
    let resolve!: (issue: Issue) => void
    fetchIssueRecord.mockClear().mockReturnValue(new Promise<Issue>(done => { resolve = done }))
    const first = await open()
    await screen.findByText('…')
    first.unmount()
    const second = await open()
    await screen.findByText('…')
    resolve({ ...related, description: 'Issue body', state: { ...related.state, description: 'State details' } })
    expect(await screen.findByText(related.title)).toBeVisible()
    second.unmount()
    const third = await open()
    expect(await screen.findByText(related.title)).toBeVisible()
    expect(screen.getByText(related.identifier)).toBeVisible()
    expect(screen.getByText(related.state.name)).toBeVisible()
    expect(fetchIssueRecord).toHaveBeenCalledOnce()
    third.unmount()
    expect([...fetched.values()]).toEqual([{
      workspaceKey: expect.any(String),
      issue: { identifier: related.identifier, title: related.title, state: related.state },
    }])
  })

  it('ignores a late relation read after the session cache is cleared', async () => {
    clearNavigationCache()
    let resolve!: (issue: Issue) => void
    fetchIssueRecord.mockReturnValueOnce(new Promise<Issue>(done => { resolve = done }))
    const card = await open()
    await screen.findByText('…')
    const [{ pending }] = fetched.values()
    card.unmount()
    clearNavigationCache()
    resolve(related)
    await pending
    expect(relatedIssueCacheSize()).toBe(0)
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
