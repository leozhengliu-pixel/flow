import { VirtuosoMockContext } from 'react-virtuoso'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, expect, it, onTestFinished, vi } from 'vitest'
import { toast } from '@/lib/toast'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, project } from '@/test/fixtures'
import { deleteWorkspaceLabel } from '@/lib/api'
import { ApiError } from '@/lib/api-client'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { DomainLabelsSettings } from './domain-settings'

vi.mock('@/lib/api', async original => ({ ...await original<typeof import('@/lib/api')>(), deleteWorkspaceLabel: vi.fn() }))
vi.mock('@/lib/toast', () => ({ toast: { error: vi.fn() } }))
beforeEach(() => { vi.clearAllMocks(); localStorage.setItem('flow:locale', 'en-US') })

function page(onReload: () => Promise<void>) {
  return <I18nProvider><DomainLabelsSettings resourceType="project" data={makeBootstrap({
    labels: [{ id: 'delete-me', name: 'Disposable', color: '#aabbcc', scope: 'Workspace', resourceType: 'project' }], labelGroups: [],
  })} onReload={onReload}/></I18nProvider>
}

async function confirmDeletion() {
  const user = userEvent.setup()
  await user.click(screen.getByRole('button', { name: 'Open Disposable menu' }))
  await user.click(await screen.findByRole('menuitem', { name: 'Delete' }))
  await user.click(await screen.findByRole('button', { name: /^Delete$/ }))
}

it('closes and removes the acknowledged deletion without waiting for bootstrap refresh', async () => {
  let finish!: () => void
  vi.mocked(deleteWorkspaceLabel).mockImplementationOnce(() => new Promise<void>(resolve => { finish = resolve }))
  const reload = vi.fn(() => new Promise<void>(() => {}))
  render(page(reload))
  await confirmDeletion()
  expect(screen.getByRole('button', { name: /^Delete$/ })).toBeDisabled()
  expect(reload).not.toHaveBeenCalled()
  await act(async () => finish())
  await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  expect(screen.queryByRole('button', { name: 'Open Disposable menu' })).not.toBeInTheDocument()
  expect(reload).toHaveBeenCalledOnce()
})

it('keeps failed deletion open and retryable without hiding the label', async () => {
  vi.mocked(deleteWorkspaceLabel).mockRejectedValueOnce(new Error('Delete denied'))
  const reload = vi.fn().mockResolvedValue(undefined)
  render(page(reload))
  await confirmDeletion()
  await waitFor(() => expect(toast.error).toHaveBeenCalledWith('Delete denied'))
  expect(screen.getByRole('dialog')).toBeVisible()
  expect(screen.getByRole('button', { name: /^Delete$/ })).toBeEnabled()
  expect(reload).not.toHaveBeenCalled()
  vi.mocked(deleteWorkspaceLabel).mockResolvedValueOnce(undefined)
  await userEvent.setup().click(screen.getByRole('button', { name: /^Delete$/ }))
  await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  expect(deleteWorkspaceLabel).toHaveBeenCalledTimes(2)
})

it('hides bulk deletions immediately and restores only the refused label', async () => {
  let confirmDelete!: () => void
  let rejectDelete!: (error: Error) => void
  const accepted = new Promise<void>(resolve => { confirmDelete = resolve })
  const refused = new Promise<void>((_resolve, reject) => { rejectDelete = reject })
  vi.mocked(deleteWorkspaceLabel).mockImplementation(id => id === 'accepted' ? accepted : refused)
  const reload = vi.fn().mockResolvedValue(undefined)
  const invalidate = vi.fn()
  window.addEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
  try {
    render(<I18nProvider><DomainLabelsSettings resourceType="issue" data={makeBootstrap({
      labels: [
        { id: 'accepted', name: 'Disposable', color: '#aabbcc', scope: 'Workspace', resourceType: 'issue' },
        { id: 'refused', name: 'Protected', color: '#aabbcc', scope: 'Workspace', resourceType: 'issue' },
      ], labelGroups: [],
    })} onReload={reload}/></I18nProvider>)

    const user = userEvent.setup()
    for (const row of screen.getAllByTestId('domain-label-row')) {
      await user.click(within(row).getByRole('checkbox', { name: 'Select label' }))
    }
    await user.click(screen.getByRole('button', { name: 'Actions' }))
    await user.click(screen.getByRole('menuitem', { name: 'Delete labels…' }))
    expect(screen.queryAllByTestId('domain-label-row')).toHaveLength(0)
    expect(invalidate).not.toHaveBeenCalled()
    expect(reload).not.toHaveBeenCalled()

    await act(async () => rejectDelete(new ApiError('Delete denied', 403)))
    expect(screen.getByRole('button', { name: 'Open Protected menu' })).toBeVisible()
    expect(screen.queryByRole('button', { name: 'Open Disposable menu' })).not.toBeInTheDocument()
    expect(toast.error).toHaveBeenCalledWith('Delete denied')
    expect(invalidate).not.toHaveBeenCalled()

    await act(async () => confirmDelete())
    expect(reload).toHaveBeenCalledOnce()
    expect(invalidate).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
      detail: expect.objectContaining({ labelIds: ['accepted'] }),
    }))
  } finally {
    window.removeEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
  }
})

it('renders initiative labels with the initiative resource and usage column', async () => {
  render(<I18nProvider><DomainLabelsSettings resourceType="initiative" data={makeBootstrap({
    labels: [{ id: 'initiative-label', name: 'Strategy', color: '#123456', scope: 'Workspace', resourceType: 'initiative', issueCount: 1 }],
    initiatives: [{ id: 'initiative-1', name: 'Launch', labelIds: ['initiative-label'] }],
    labelGroups: [],
  } as never)} onReload={vi.fn().mockResolvedValue(undefined)}/></I18nProvider>)

  expect(screen.getByRole('heading', { name: 'Initiative labels' })).toBeVisible()
  expect(screen.getByDisplayValue('Strategy')).toBeVisible()
  expect(screen.getByRole('button', { name: 'Order by Initiatives' })).toBeVisible()
})

it('omits Move to group when an ungrouped label has no valid destinations', async () => {
  render(<I18nProvider><DomainLabelsSettings resourceType="initiative" data={makeBootstrap({
    labels: [{ id: 'strategy', name: 'Strategy', color: '#123456', resourceType: 'initiative' }],
    initiatives: [],
    labelGroups: [],
  } as never)} onReload={vi.fn().mockResolvedValue(undefined)}/></I18nProvider>)

  await userEvent.setup().click(screen.getByRole('button', { name: 'Open Strategy menu' }))
  expect(screen.queryByRole('menuitem', { name: 'Move to group…' })).not.toBeInTheDocument()
})

it('shows Remove from group when a grouped label has no other destination', async () => {
  render(<I18nProvider><DomainLabelsSettings resourceType="initiative" data={makeBootstrap({
    labels: [{ id: 'strategy', name: 'Strategy', color: '#123456', resourceType: 'initiative', groupId: 'strategy-group' }],
    initiatives: [],
    labelGroups: [{ id: 'strategy-group', name: 'Strategy type', color: '#123456', resourceType: 'initiative', createdAt: '2026-01-01T00:00:00.000Z' }],
  } as never)} onReload={vi.fn().mockResolvedValue(undefined)}/></I18nProvider>)

  const user = userEvent.setup()
  await user.click(screen.getByRole('button', { name: 'Open Strategy menu' }))
  await user.hover(screen.getByRole('menuitem', { name: 'Change group' }))
  expect(await screen.findByRole('menuitem', { name: 'Remove from group' })).toBeVisible()
  expect(screen.queryByRole('menuitem', { name: 'Strategy type' })).not.toBeInTheDocument()
})

it('only lists active destination groups from the same label resource', async () => {
  render(<I18nProvider><DomainLabelsSettings resourceType="initiative" data={makeBootstrap({
    labels: [{ id: 'strategy', name: 'Strategy', color: '#123456', resourceType: 'initiative', groupId: 'strategy-group' }],
    initiatives: [],
    labelGroups: [
      { id: 'strategy-group', name: 'Strategy type', color: '#123456', resourceType: 'initiative', createdAt: '2026-01-01T00:00:00.000Z' },
      { id: 'delivery-group', name: 'Delivery type', color: '#654321', resourceType: 'initiative', createdAt: '2026-01-01T00:00:00.000Z' },
      { id: 'archived-group', name: 'Archived group', color: '#111111', resourceType: 'initiative', createdAt: '2026-01-01T00:00:00.000Z', archivedAt: '2026-02-01T00:00:00.000Z' },
      { id: 'project-group', name: 'Project group', color: '#222222', resourceType: 'project', createdAt: '2026-01-01T00:00:00.000Z' },
    ],
  } as never)} onReload={vi.fn().mockResolvedValue(undefined)}/></I18nProvider>)

  const user = userEvent.setup()
  await user.click(screen.getByRole('button', { name: 'Open Strategy menu' }))
  await user.hover(screen.getByRole('menuitem', { name: 'Change group' }))
  expect(await screen.findByRole('menuitem', { name: 'Delivery type' })).toBeVisible()
  expect(screen.getByRole('menuitem', { name: 'Remove from group' })).toBeVisible()
  expect(screen.queryByRole('menuitem', { name: 'Strategy type' })).not.toBeInTheDocument()
  expect(screen.queryByRole('menuitem', { name: 'Archived group' })).not.toBeInTheDocument()
  expect(screen.queryByRole('menuitem', { name: 'Project group' })).not.toBeInTheDocument()
})

it('counts names once for usage and menu links until the label directory changes', async () => {
  const user = userEvent.setup()
  const stage = { id: 'stage', name: 'Stage', scope: 'Workspace', resourceType: 'project' as const, color: '#aabbcc', issueCount: 1 }
  const readName = vi.fn(() => 'Stage')
  const hidden = { ...stage, id: 'team-stage', scope: makeBootstrap().teams[0].id, get name() { return readName() } }
  const visible = [stage, { ...stage, id: 'next', name: 'Next' }]
  const labels = [hidden, ...visible, { ...stage, id: 'other', resourceType: 'issue' as const }]
  const data = makeBootstrap({ labels, labelGroups: [] })
  const settings = (directory: typeof data.labels) => <I18nProvider><DomainLabelsSettings resourceType="project" data={{ ...data, labels: directory }} onReload={vi.fn()}/></I18nProvider>
  const view = render(settings(labels))
  const link = () => within(screen.getByRole('button', { name: 'Open Stage menu' }).closest('[data-testid="domain-label-row"]') as HTMLElement).getByRole('link')
  const path = '/workspace/project-label/'
  expect(link()).toHaveAttribute('href', path + 'id/stage')
  await user.click(screen.getByRole('button', { name: 'Open Stage menu' }))
  expect(await screen.findByRole('menuitem', { name: 'View labeled projects' })).toHaveAttribute('href', path + 'id/stage')
  await user.keyboard('{Escape}')
  view.rerender(settings(labels))
  expect(readName).toHaveBeenCalledTimes(1)
  view.rerender(settings(labels.slice(1)))
  expect(link()).toHaveAttribute('href', path + 'Stage')
})

function directory(grouped = false) {
  const labels = Array.from({ length: 200 }, (_, i) => ({
    id: 'id' + i, name: 'Tag ' + String(i).padStart(3, '0'), color: '#aabbcc', groupId: grouped ? 'group' : undefined, resourceType: 'project' as const,
  }))
  return makeBootstrap({
    labels, labelGroups: grouped ? [{ id: 'group', name: 'Group', createdAt: '2026-01-01', color: '#aabbcc', resourceType: 'project' }] : [],
  })
}

function directoryPage(data: ReturnType<typeof directory>) {
  return <I18nProvider><VirtuosoMockContext.Provider value={{ itemHeight: 44, viewportHeight: 440 }}>
    <div className="settings-main"><DomainLabelsSettings resourceType="project" data={data} onReload={vi.fn()}/></div>
  </VirtuosoMockContext.Provider></I18nProvider>
}

it('windows a large label group, keeps the editor and menu, and selects across the window', async ({ onTestFinished }) => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  onTestFinished(() => { vi.unstubAllGlobals() })
  render(directoryPage(directory(true)))
  const rows = () => screen.queryAllByTestId('domain-label-row')
  const scroll = (scrollTop: number) => fireEvent.scroll(document.querySelector('.settings-main')!, { target: { scrollTop } })
  expect(rows().length).toBeGreaterThan(0)
  expect(rows().length).toBeLessThan(40)
  const user = userEvent.setup()
  await user.click(screen.getByLabelText('Collapse Group'))
  expect(rows()).toHaveLength(0)
  await user.click(screen.getByLabelText('Expand Group'))
  const menu = screen.getByLabelText('Open Tag 004 menu')
  await user.click(menu)
  scroll(4400)
  expect(screen.getByDisplayValue('Tag 100')).toBeVisible()
  expect(menu).toBeInTheDocument()
  expect(screen.getByRole('menu')).toBeVisible()
  await user.keyboard('{Escape}')
  await waitFor(() => expect(menu).toHaveFocus())
  scroll(0)
  await user.click(within(rows()[3]).getByLabelText('Select label'))
  await user.click(screen.getByDisplayValue('Tag 004'))
  const editor = screen.getByDisplayValue('Tag 004')
  scroll(4400)
  expect(editor).toHaveFocus()
  const distant = screen.getByDisplayValue('Tag 100').closest<HTMLElement>('.domain-labels-row')!
  fireEvent.click(within(distant).getByLabelText('Select label'), { shiftKey: true })
  expect(document.querySelector('.domain-label-bulk strong')).toHaveTextContent('98')
  const filter = screen.getByPlaceholderText(/Filter by name/)
  fireEvent.change(filter, { target: { value: 'Tag 081' } })
  expect(rows()).toHaveLength(1)
  expect(within(rows()[0]).getByLabelText('Select label')).toBeChecked()
  fireEvent.change(filter, { target: { value: 'missing' } })
  expect(rows()).toHaveLength(0)
})

it('reveals a linked label outside the initial window without stealing focus back', ({ onTestFinished }) => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  const url = location.href
  history.replaceState(null, '', '?labelId=id120')
  onTestFinished(() => { vi.unstubAllGlobals(); history.replaceState(null, '', url) })
  render(directoryPage(directory()))
  expect(screen.getByDisplayValue('Tag 120')).toHaveFocus()
  const filter = screen.getByPlaceholderText(/Filter by name/)
  act(() => filter.focus())
  fireEvent.change(filter, { target: { value: 'Tag 033' } })
  expect(screen.queryByDisplayValue('Tag 120')).toBeNull()
  fireEvent.change(filter, { target: { value: '' } })
  expect(screen.getByDisplayValue('Tag 120')).toBeVisible()
  expect(filter).toHaveFocus()
})

it('indexes each project and rule once across sorting, filtering and unrelated updates', ({ onTestFinished }) => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  onTestFinished(() => { vi.unstubAllGlobals() })
  const projectIds = vi.fn(() => ['id120', 'id120'])
  const ruleIds = vi.fn(() => ['id120'])
  const data = directory()
  data.projects = [{ ...project, get labelIds() { return projectIds() } }]
  data.triageRoutingRules = [{ id: 'rule', name: 'Route', teamId: 'team-1', position: 0, enabled: true,
    conditions: { labelId: 'id120' }, get labelIds() { return ruleIds() }, responsibilityId: 'r', createdAt: '', updatedAt: '' }]
  const { rerender } = render(directoryPage(data))
  expect(projectIds).toHaveBeenCalledTimes(1)
  expect(ruleIds).toHaveBeenCalledTimes(1)
  expect(screen.queryByDisplayValue('Tag 120')).toBeNull()
  fireEvent.click(screen.getByRole('button', { name: 'Order by Projects' }))
  expect(within(screen.getAllByTestId('domain-label-row')[0]).getByDisplayValue('Tag 120')).toBeVisible()
  fireEvent.change(screen.getByPlaceholderText(/Filter by name/), { target: { value: 'Tag 120' } })
  rerender(directoryPage({ ...data }))
  expect(projectIds).toHaveBeenCalledTimes(1)
  expect(ruleIds).toHaveBeenCalledTimes(1)
})

it.each([[80, 81], [81, 80]])('keeps label drafts and open menus from %i to %i rows', async (before, after) => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  onTestFinished(() => { vi.unstubAllGlobals() })
  const data = directory()
  const page = (count: number) => directoryPage({ ...data, labels: data.labels.slice(0, count) })
  const { rerender } = render(page(before))
  const user = userEvent.setup()
  await user.click(screen.getByDisplayValue('Tag 004'))
  const editor = screen.getByDisplayValue('Tag 004')
  fireEvent.change(editor, { target: { value: 'Draft' } })
  rerender(page(after))
  expect(editor).toHaveFocus()
  expect(screen.getByDisplayValue('Draft')).toBe(editor)
  await user.keyboard('{Escape}')
  await user.click(screen.getByLabelText('Open Tag 004 menu'))
  const menu = screen.getByRole('menu')
  rerender(page(before))
  expect(menu).toBeVisible()
})

it.each(['name', 'description'])('keeps an unsaved label %s through a live refresh and cancels to the latest value', field => {
  const settings = (value: string) => <I18nProvider><DomainLabelsSettings resourceType="project" onReload={vi.fn()} data={makeBootstrap({
    labels: [{ id: 'one', name: value, description: value + ' details', color: '#aabbcc', scope: 'Workspace', resourceType: 'project' }], labelGroups: [],
  })}/></I18nProvider>
  const view = render(settings('First'))
  if (field === 'name') fireEvent.click(screen.getByDisplayValue('First'))
  else fireEvent.click(screen.getByText('First details'))
  const editor = screen.getByRole('textbox', { name: /^Edit / })
  fireEvent.change(editor, { target: { value: 'Unfinished' } })
  view.rerender(settings('Updated'))
  expect(editor).toHaveValue('Unfinished')
  fireEvent.keyDown(editor, { key: 'Escape' })
  expect(screen.getByDisplayValue('Updated')).toBeVisible()
  expect(screen.getByText('Updated details')).toBeVisible()
})
