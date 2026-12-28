import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { ProjectsFilterBar } from './projects-filter-bar'
import { createProjectFilter } from './projects-filter-model'
import { ProjectsPageSurface } from './projects-page-surface'

beforeEach(() => localStorage.setItem('flow:locale', 'en-US'))

it.each(['toolbar', 'create', 'edit'])('opens project filters with plain F from the %s', async mode => {
  const user = userEvent.setup()
  const editor = mode !== 'toolbar'
  render(<I18nProvider>
    <ProjectsPageSurface activeViewId="all" views={[]} creatingView={mode === 'create'}
      viewEditor={editor ? actions => <><input aria-label="View name"/>{actions}</> : undefined}/>
  </I18nProvider>)
  if (editor) {
    const name = screen.getByLabelText('View name')
    await user.type(name, 'f')
    expect(name).toHaveValue('f')
  }
  const trigger = screen.getByRole('button', { name: 'Add filter' })
  trigger.focus()
  for (const modifier of ['shiftKey', 'ctrlKey', 'metaKey', 'altKey', 'repeat']) fireEvent.keyDown(trigger, { key: 'f', [modifier]: true })
  expect(screen.queryByRole('dialog')).toBeNull()
  await user.click(screen.getByRole('button', { name: 'Display options' }))
  await user.keyboard('f')
  expect(screen.getByRole('dialog', { name: 'Display options' })).toBeVisible()
  await user.keyboard('{Escape}')
  await waitFor(() => expect(screen.getByRole('button', { name: 'Display options' })).toHaveFocus())
  trigger.focus()
  await user.keyboard('f')
  expect(trigger).toHaveAttribute('aria-pressed', 'true')
  const menu = screen.getByRole('dialog', { name: 'Project filters' })
  expect(menu.parentElement).toHaveClass(editor ? 'lp-projects__editor-surface' : 'lp-projects__toolbar')
  await waitFor(() => expect(within(menu).getByRole('searchbox')).toHaveFocus())
  await user.keyboard('{Escape}')
  await waitFor(() => expect(trigger).toHaveFocus())
})

it('leaves an inert project editor closed on F', () => {
  render(<I18nProvider>
    <ProjectsPageSurface activeViewId="all" views={[]} viewEditor={actions => <div inert>{actions}</div>}/>
  </I18nProvider>)
  expect(fireEvent.keyDown(document.body, { key: 'f' })).toBe(true)
  expect(screen.queryByRole('dialog')).toBeNull()
})

it('keeps the Projects toolbar actions wired with separate phone sidebar glyphs', () => {
  const create = vi.fn(), addView = vi.fn(), openSidebar = vi.fn(), toggleSidebar = vi.fn()
  const { container } = render(<I18nProvider><ProjectsPageSurface activeViewId="all" views={[{ id: 'all', label: 'All projects', kind: 'all' }]} onCreateProject={create} onAddView={addView} onOpenAppSidebar={openSidebar} onToggleSidebar={toggleSidebar}/></I18nProvider>)
  fireEvent.click(screen.getByRole('button', { name: 'New project' }))
  fireEvent.click(screen.getByRole('button', { name: 'Add new view' }))
  fireEvent.click(screen.getByRole('button', { name: 'Open workspace sidebar' }))
  fireEvent.click(screen.getByRole('button', { name: 'Close sidebar' }))
  for (const action of [create, addView, openSidebar, toggleSidebar]) expect(action).toHaveBeenCalledOnce()
  expect(container.querySelector('[data-sidebar-trigger] path')).toHaveAttribute('d', expect.stringContaining('M4.25 2C2.45508'))
  expect(container.querySelector('.lp-projects__phone-sidebar-icon rect')).toHaveAttribute('x', '10')
  expect(container.querySelector('.lp-projects__desktop-sidebar-icon')).not.toBeNull()
})

it('keeps filter options driven by workspace data', () => {
  const onAddFilter = vi.fn()
  render(<I18nProvider><ProjectsPageSurface activeViewId="all" views={[{ id: 'all', label: 'All projects', kind: 'all' }]} filterOptions={{ Status: [{ id: 'custom', label: 'Custom workflow' }] }} onAddFilter={onAddFilter}/></I18nProvider>)
  fireEvent.click(screen.getByRole('button', { name: 'Add filter' }))
  fireEvent.click(screen.getByRole('option', { name: 'Status' }))
  const values = screen.getByRole('dialog', { name: 'Status filters' })
  fireEvent.click(within(values).getByRole('option', { name: 'Custom workflow' }))
  expect(onAddFilter).toHaveBeenCalledWith('Status', { id: 'custom', label: 'Custom workflow' })
  expect(screen.queryByRole('dialog', { name: 'Project filters' })).not.toBeInTheDocument()
})

it('renders the title and project filters in Chinese', async ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  render(<I18nProvider><ProjectsPageSurface activeViewId="all" views={[]}/></I18nProvider>)
  await userEvent.setup().click(screen.getByRole('button', { name: '添加筛选条件' }))
  expect.soft(screen.queryByText('标题和摘要')).toBeInTheDocument()
  expect(screen.queryByText('特定项目')).toBeInTheDocument()
})

it('keeps saved view and specific project names and titles in Chinese', async ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const user = userEvent.setup()
  const { container } = render(<I18nProvider><ProjectsPageSurface activeViewId="v" views={[{ id: 'v', label: 'Retired', kind: 'saved' }]}
    filterOptions={{ 'Specific project': [{ id: 'p', label: 'T-Shirt' }] }}/></I18nProvider>)
  expect.soft(container.querySelector('.lp-projects__view')).toHaveTextContent('Retired')
  await user.click(screen.getByRole('button', { name: '添加筛选条件' }))
  await user.click(screen.getByText('特定项目'))
  const label = container.querySelector('.lp-projects-filter__value-label')
  expect.soft(label).toHaveTextContent('T-Shirt')
  expect(label).toHaveAttribute('title', 'T-Shirt')
})

it('keeps the selected project filter description and tooltip in Chinese', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const filter = createProjectFilter('project', 'Specific project', { id: 'p', label: 'T-Shirt' })
  const { container } = render(<I18nProvider><ProjectsFilterBar filters={[filter]} options={{}} onAdd={vi.fn()} onChange={vi.fn()} onClear={vi.fn()} onRemove={vi.fn()}/></I18nProvider>)
  const chip = container.querySelector('button[aria-description]')
  expect.soft(chip).toHaveAttribute('aria-description', 'T-Shirt')
  expect(chip).toHaveAttribute('title', 'T-Shirt')
})

it('localizes built-in project status filters and keeps custom names', async ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const user = userEvent.setup()
  const onAddFilter = vi.fn()
  const statuses = [{ id: 'b', label: 'Backlog', statusType: 'backlog' }, { id: 'r', label: 'Review', statusType: 'started' }]
  const { container } = render(<I18nProvider><ProjectsPageSurface activeViewId="all" views={[]} filterOptions={{ Status: statuses }} onAddFilter={onAddFilter}/></I18nProvider>)
  await user.click(screen.getByRole('button', { name: '添加筛选条件' }))
  await user.click(screen.getByText('状态'))
  const labels = () => [...container.querySelectorAll('.lp-projects-filter__value-label')].map(el => el.textContent)
  expect.soft(labels()).toEqual(['待规划', 'Review'])
  for (const value of ['Backlog', '待规划']) {
    fireEvent.change(container.querySelector('.lp-projects-filter__nested input')!, { target: { value } })
    expect.soft(labels()).toEqual(['待规划'])
  }
  await user.click(container.querySelector('.lp-projects-filter__value-label')!)
  expect(onAddFilter).toHaveBeenCalledWith('Status', statuses[0])
})

it.each([
  ['priority', 'Priority', 'Urgent', '紧急'],
  ['health', 'Health', 'On track', '进展正常'],
  ['status', 'Status', 'Backlog', '待规划'],
] as const)('localizes applied %s values and descriptions', (field, fieldLabel, label, translated) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const option = { id: 'value', label, statusType: 'backlog' }
  const filter = createProjectFilter(field, fieldLabel, option)
  const { container } = render(<I18nProvider><ProjectsFilterBar filters={[filter]} options={{ [field]: [option] }} onAdd={vi.fn()} onChange={vi.fn()} onClear={vi.fn()} onRemove={vi.fn()}/></I18nProvider>)
  const chip = container.querySelector('button[aria-description]')!
  expect.soft(chip).toHaveAttribute('aria-description', translated)
  expect.soft(chip).toHaveAttribute('title', translated)
  expect.soft(chip).toHaveTextContent(translated)
  fireEvent.click(chip)
  for (const value of [label, translated]) {
    fireEvent.change(screen.getByRole('textbox'), { target: { value } })
    expect.soft(screen.getByRole('option')).toHaveTextContent(translated)
  }
})

it('localizes lead counts while keeping names', async ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const user = userEvent.setup()
  const { container } = render(<I18nProvider><ProjectsPageSurface activeViewId="all" views={[]} filterOptions={{ Lead: [{ id: 'a', label: 'Review', count: 1 }, { id: 'b', label: 'Retired', count: 2 }] }}/></I18nProvider>)
  await user.click(screen.getByRole('button', { name: '添加筛选条件' }))
  await user.click(screen.getByText('负责人'))
  expect(container.querySelector('.lp-projects-filter__people')).toHaveTextContent(/Review.*1 个项目.*Retired.*2 个项目/)
})
