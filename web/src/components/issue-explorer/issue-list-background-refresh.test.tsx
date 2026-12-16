import { fireEvent, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { VirtuosoMockContext } from 'react-virtuoso'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { label, makeBootstrap, makeIssue, project } from '@/test/fixtures'
import type { BootstrapData } from '@/types/flow'
import { IssueExplorerPage, type IssueExplorerPageProps } from './issue-explorer-page'

class TestResizeObserver { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, 'ResizeObserver', { configurable: true, value: TestResizeObserver })
beforeEach(() => { localStorage.clear(); localStorage.setItem('flow:locale', 'en-US') })

function page(data: BootstrapData, props: Partial<IssueExplorerPageProps> = {}) {
  return <I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}><IssueExplorerPage data={data} scope={{ kind: 'workspace' }} view="all" viewHref={() => '#'} onNavigateView={vi.fn()} onOpenIssue={vi.fn()} onUpdateIssue={vi.fn()} onUpdateIssues={vi.fn()} onDeleteIssues={vi.fn()} {...props}/></VirtuosoMockContext.Provider></I18nProvider>
}

const loaded = makeBootstrap({ favorites: [], issues: [makeIssue({ id: 'one', title: 'First issue', project }), makeIssue({ id: 'two', identifier: 'TST-2', number: 2, title: 'Second issue' })] })
// The replacement baseline after a same-epoch label rename: the directory and the issue summaries both carry it.
function renamed(data: BootstrapData): BootstrapData {
  const relabel = { ...label, name: 'Enhancement' }
  return { ...data, labels: data.labels.map(item => item.id === label.id ? relabel : item), issues: data.issues.map(issue => ({ ...issue, labels: issue.labels.map(item => item.id === label.id ? relabel : item) })) }
}
const skeletons = (container: HTMLElement) => container.querySelectorAll('.skeleton-row').length
const busy = (container: HTMLElement) => container.querySelector('[aria-busy="true"]')

describe('an issue list refreshed after a same-epoch directory change', () => {
  it('keeps its rows on screen without skeletons or a busy state, then shows the new values', () => {
    const view = render(page(loaded))
    expect(screen.getByText('First issue')).toBeInTheDocument()
    expect(screen.getAllByText('Feature').length).toBeGreaterThan(0)
    // While the baseline reloads, the app keeps passing the mounted data (the replacement is not ready yet).
    view.rerender(page(loaded))
    expect(screen.getByText('First issue')).toBeInTheDocument()
    expect(screen.getByText('Second issue')).toBeInTheDocument()
    expect(skeletons(view.container)).toBe(0)
    expect(busy(view.container)).toBeNull()
    // The replacement arrives in one swap.
    view.rerender(page(renamed(loaded)))
    expect(screen.getByText('First issue')).toBeInTheDocument()
    expect(screen.getAllByText('Enhancement').length).toBeGreaterThan(0)
    expect(screen.queryByText('Feature')).not.toBeInTheDocument()
    expect(skeletons(view.container)).toBe(0)
    expect(busy(view.container)).toBeNull()
  })

  it('keeps an open filter sub-menu open when the replacement has the same options', async () => {
    const user = userEvent.setup()
    const view = render(page(loaded))
    await user.click(screen.getByRole('button', { name: 'Add filter' }))
    fireEvent.mouseMove(await screen.findByRole('option', { name: /^Project$/ }))
    const menu = await screen.findByRole('listbox', { name: 'Project' })
    expect(within(menu).getByRole('option', { name: /Project one/ })).toBeInTheDocument()
    view.rerender(page(renamed(loaded)))
    expect(screen.getByRole('listbox', { name: 'Project' })).toBeInTheDocument()
    expect(within(screen.getByRole('listbox', { name: 'Project' })).getByRole('option', { name: /Project one/ })).toBeInTheDocument()
  })

  it('still resets for an authorization change: skeleton rows, a busy body and a closed sub-menu', async () => {
    const user = userEvent.setup()
    const view = render(page(loaded))
    await user.click(screen.getByRole('button', { name: 'Add filter' }))
    fireEvent.mouseMove(await screen.findByRole('option', { name: /^Project$/ }))
    expect(await screen.findByRole('listbox', { name: 'Project' })).toBeInTheDocument()
    // A new epoch drops the old rows: the app renders the empty refresh view until the authorized baseline loads.
    const empty = { ...loaded, issues: [], projects: [], labels: [] }
    view.rerender(page(empty, { refreshing: true, onOpenIssue: undefined }))
    expect(screen.queryByText('First issue')).not.toBeInTheDocument()
    expect(skeletons(view.container)).toBeGreaterThan(0)
    expect(busy(view.container)).not.toBeNull()
    expect(screen.queryByRole('listbox', { name: 'Project' })).not.toBeInTheDocument()
  })
})
