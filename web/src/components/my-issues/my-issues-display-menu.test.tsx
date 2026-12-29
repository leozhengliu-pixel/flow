import { loadStyleRules, testLocalizedStyle } from '@/test/localized-styles'
import menuStyles from './my-issues-display-menu.module.css'
import { makeIssue } from '@/test/fixtures'
import { issueToExplorerRow } from '@/components/issue-explorer/issue-explorer-model'
import { useState } from 'react'
import * as hints from '@/components/ui/tooltip'
import { fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { MyIssuesDisplayMenu } from './my-issues-display-menu'
import { createIssueDisplayOptions, desktopDisplayDefaults, issueDisplayEqual } from './my-issues-display-defaults'
import { groupDescriptors, groupSummaries, PAGED_GROUPINGS, PAGED_ORDERINGS } from '@/components/issue-explorer/issue-grouping'
const layout=vi.hoisted(()=>({desktop:false,phone:false}))
vi.mock('@/hooks/use-desktop-layout',()=>({useDesktopLayout:()=>layout.desktop}))
vi.mock('@/hooks/use-phone-layout',()=>({usePhoneLayout:()=>layout.phone}))

describe('display options: nested sub-issues', () => {
  beforeEach(()=>{layout.desktop=false;layout.phone=false})
  it('shows the Display hint when keyboard focus is the first input on a phone', async () => {
    layout.phone = true
    render(<I18nProvider><MyIssuesDisplayMenu phoneIssueMenu open={false} onOpenChange={vi.fn()} options={createIssueDisplayOptions()} onChange={vi.fn()}/></I18nProvider>)
    await userEvent.tab()
    expect(screen.getByRole('button', { name: 'Display options' })).toHaveFocus()
    expect(await screen.findByRole('tooltip')).toHaveTextContent('Show display options')
  })
  it('keeps the Display hint for keyboard focus without opening it between touch release and click', async () => {
    layout.phone = true
    render(<I18nProvider><MyIssuesDisplayMenu phoneIssueMenu open={false} onOpenChange={vi.fn()} options={createIssueDisplayOptions()} onChange={vi.fn()}/></I18nProvider>)
    const button = screen.getByRole('button', { name: 'Display options' })
    fireEvent.pointerOver(button, { pointerType: 'touch' })
    fireEvent.pointerDown(button, { pointerType: 'touch' })
    fireEvent.pointerUp(button, { pointerType: 'touch' })
    fireEvent.focusIn(button)
    expect(screen.queryByRole('tooltip')).toBeNull()
    fireEvent.focusOut(button)
    await userEvent.tab()
    expect(await screen.findByRole('tooltip')).toHaveTextContent('Show display options')
  })
  it('shows phone Display values without mounting the closed option lists on the first tap', async () => {
    layout.phone = true
    const onChange = vi.fn()
    function View() {
      const [open, setOpen] = useState(false)
      return <I18nProvider><MyIssuesDisplayMenu phoneIssueMenu open={open} onOpenChange={setOpen} options={createIssueDisplayOptions({ grouping: 'status' })} onChange={onChange}/></I18nProvider>
    }
    render(<View/>)
    // Closed selects can mount options in detached fragments, outside screen queries.
    const attributes = vi.spyOn(Element.prototype, 'setAttribute')
    try {
      await userEvent.click(screen.getByRole('button', { name: 'Display options' }))
      expect(screen.getByRole('tab', { name: 'Board' })).toBeEnabled()
      const grouping = screen.getByRole('combobox', { name: 'Grouping' })
      expect(grouping).toHaveTextContent('Status')
      expect.soft(grouping).toHaveAttribute('dir', 'ltr')
      expect.soft(grouping.firstElementChild).toHaveStyle({ pointerEvents: 'none' })
      expect(attributes.mock.calls.filter(([key, value]) => key === 'role' && value === 'option')).toHaveLength(0)
      await userEvent.click(grouping)
      await userEvent.click(screen.getByRole('option', { name: 'Priority' }))
      expect(onChange).toHaveBeenCalledWith(expect.objectContaining({ grouping: 'priority' }))
    } finally {
      attributes.mockRestore()
    }
  })
  it('waits for the first Display interaction and shows the updated layout', async () => {
    const hint = vi.spyOn(hints, 'FlowTooltip')
    function View({ board }: { board: boolean }) {
      const [open, setOpen] = useState(false)
      return <I18nProvider><MyIssuesDisplayMenu open={open} onOpenChange={setOpen} options={createIssueDisplayOptions({ layout: board ? 'board' : 'list' })} onChange={vi.fn()}/></I18nProvider>
    }
    const view = render(<View board={false}/>)
    view.rerender(<View board/>)
    expect(hint).toHaveBeenCalledTimes(0)
    hint.mockRestore()
    await userEvent.click(screen.getByRole('button', { name: 'Display options' }))
    expect(screen.getByRole('tab', { name: 'Board' })).toHaveAttribute('aria-selected', 'true')
  })
  it('compares saved defaults independently of property insertion order and absent optional values', () => {
    const left = createIssueDisplayOptions({ properties: ['id', 'status'] })
    expect(issueDisplayEqual(left, createIssueDisplayOptions({ properties: ['status', 'id'], showArchived: undefined }))).toBe(true)
    expect(issueDisplayEqual(left, { ...left, ordering: 'priority' })).toBe(false)
  })
  it('omits completed issues for a scoped active view', () => {
    render(<I18nProvider><MyIssuesDisplayMenu open hideCompletedIssues onOpenChange={vi.fn()} options={createIssueDisplayOptions()} onChange={vi.fn()}/></I18nProvider>)
    expect(screen.queryByRole('combobox', { name: 'Completed issues' })).not.toBeInTheDocument()
  })
  it('lets desktop users enable every supported property from a new view', async () => {
    layout.desktop=true
    const options=createIssueDisplayOptions({properties:['id','sla']})
    const onChange=vi.fn()
    render(<I18nProvider><MyIssuesDisplayMenu open onOpenChange={vi.fn()} options={options} onChange={onChange}/></I18nProvider>)
    for(const name of ['Release','My activity date']) {
      await userEvent.click(screen.getByRole('button',{name}))
      expect(onChange).toHaveBeenLastCalledWith(expect.objectContaining({properties:expect.any(Set)}))
      expect(onChange.mock.lastCall?.[0].properties.has(name==='Release'?'release':'myActivity')).toBe(true)
    }
    await userEvent.click(screen.getByRole('button',{name:'SLA'}))
    expect(onChange.mock.lastCall?.[0].properties.has('sla')).toBe(false)
  })
  it('retains the additional property choices off desktop', () => {
    render(<I18nProvider><MyIssuesDisplayMenu open onOpenChange={vi.fn()} options={createIssueDisplayOptions()} onChange={vi.fn()}/></I18nProvider>)
    for(const name of ['SLA','Release','My activity date'])expect(screen.getByRole('button',{name})).toBeVisible()
  })
  it('offers Nested sub-issues in list layout, also for server-backed lists, and turns sub-issues on with it', async () => {
    const onChange = vi.fn()
    const options = createIssueDisplayOptions({ showSubIssues: false, nestedSubIssues: false })
    render(<I18nProvider><MyIssuesDisplayMenu open phoneIssueMenu onOpenChange={vi.fn()} options={options} onChange={onChange} availableGroupings={PAGED_GROUPINGS} availableOrderings={PAGED_ORDERINGS}/></I18nProvider>)
    expect(screen.getByRole('dialog', { name: 'Display options' })).toHaveAttribute('data-phone-popover')
    const select = screen.getByRole('combobox', { name: 'Nested sub-issues' })
    expect(select).toHaveTextContent('Hide')
    await userEvent.click(select)
    await userEvent.click(screen.getByRole('option', { name: 'Show matching' }))
    expect(onChange).toHaveBeenLastCalledWith(expect.objectContaining({ nestedSubIssues: true, showSubIssues: true }))
  })

  it('preserves the desktop My issues nesting toggle and its inclusion of context rows', async () => {
    layout.desktop = true
    const onChange = vi.fn()
    render(<I18nProvider><MyIssuesDisplayMenu open phoneIssueMenu myIssuesPhoneMenu onOpenChange={vi.fn()} options={createIssueDisplayOptions({ showSubIssues: false, nestedSubIssues: false })} onChange={onChange}/></I18nProvider>)
    await userEvent.click(screen.getByRole('checkbox', { name: 'Nested sub-issues' }))
    expect(onChange).toHaveBeenLastCalledWith(expect.objectContaining({ nestedSubIssues: true, showSubIssues: true }))
  })

  it('keeps the generic phone nesting toggle when the explorer select is not enabled', async () => {
    layout.phone = true
    const onChange = vi.fn()
    render(<I18nProvider><MyIssuesDisplayMenu open onOpenChange={vi.fn()} options={createIssueDisplayOptions({ showSubIssues: false, nestedSubIssues: false })} onChange={onChange}/></I18nProvider>)
    await userEvent.click(screen.getByRole('checkbox', { name: 'Nested sub-issues' }))
    expect(onChange).toHaveBeenLastCalledWith(expect.objectContaining({ nestedSubIssues: true, showSubIssues: true }))
  })

  it('lists Show matching for nested sub-issues on a fresh desktop view and Hide on a fresh phone view', () => {
    const props = { open: true, phoneIssueMenu: true, onOpenChange: vi.fn(), onChange: vi.fn(), availableGroupings: PAGED_GROUPINGS, availableOrderings: PAGED_ORDERINGS }
    const { unmount } = render(<I18nProvider><MyIssuesDisplayMenu {...props} options={{ ...createIssueDisplayOptions(), ...desktopDisplayDefaults() }}/></I18nProvider>)
    expect(screen.getByRole('combobox', { name: 'Nested sub-issues' })).toHaveTextContent('Show matching')
    unmount()
    render(<I18nProvider><MyIssuesDisplayMenu {...props} options={createIssueDisplayOptions()}/></I18nProvider>)
    expect(screen.getByRole('combobox', { name: 'Nested sub-issues' })).toHaveTextContent('Hide')
  })
  it('turns Due date, Cycle and Pull requests on by default on desktop and leaves out properties the scope cannot have', () => {
    const options = { ...createIssueDisplayOptions(), ...desktopDisplayDefaults() }
    for (const property of ['dueDate', 'cycle', 'pullRequests'] as const) expect(options.properties.has(property)).toBe(true)
    expect(createIssueDisplayOptions().properties.has('pullRequests')).toBe(false)
    render(<I18nProvider><MyIssuesDisplayMenu open hiddenProperties={['cycle', 'sla', 'release', 'myActivity']} onOpenChange={vi.fn()} options={options} onChange={vi.fn()}/></I18nProvider>)
    for (const name of ['Cycle', 'SLA', 'Release', 'My activity date']) expect(screen.queryByRole('button', { name })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Estimate' })).toBeVisible()
  })
  it('keeps only the existing nesting select in the compact phone My issues menu', () => {
    layout.phone = true
    render(<I18nProvider><MyIssuesDisplayMenu open phoneIssueMenu myIssuesPhoneMenu onOpenChange={vi.fn()} options={createIssueDisplayOptions()} onChange={vi.fn()}/></I18nProvider>)
    expect(screen.queryByRole('checkbox', { name: 'Nested sub-issues' })).not.toBeInTheDocument()
    expect(screen.getByRole('combobox', { name: 'Nested sub-issues' })).toBeInTheDocument()
  })

  it('has no nesting option in board layout', () => {
    render(<I18nProvider><MyIssuesDisplayMenu open onOpenChange={vi.fn()} options={createIssueDisplayOptions({ layout: 'board' })} onChange={vi.fn()}/></I18nProvider>)
    expect(screen.queryByRole('combobox', { name: 'Nested sub-issues' })).not.toBeInTheDocument()
    expect(screen.getByRole('checkbox', { name: 'Show empty columns' })).toBeInTheDocument()
  })

  it('changes the same sub-team option on desktop and has no Groups section', async () => {
    const onChange = vi.fn()
    const onReset = vi.fn(), onSaveDefault = vi.fn()
    render(<I18nProvider><MyIssuesDisplayMenu open desktopIssueMenu onOpenChange={vi.fn()} options={createIssueDisplayOptions({ layout: 'board' })} onChange={onChange} toggles={['subTeam']} groups={[{ id: 'one', label: 'One', count: 1 }, { id: 'two', label: 'Two', count: 2 }]} onReset={onReset} onSaveDefault={onSaveDefault} saveDefaultLabel="Set default for everyone"/></I18nProvider>)
    await userEvent.click(screen.getByRole('checkbox', { name: 'Show sub-team issues' }))
    expect(onChange).toHaveBeenLastCalledWith(expect.objectContaining({ showSubTeamIssues: false }))
    expect(screen.getByText('Columns')).toBeVisible()
    expect(screen.getByText('Rows')).toBeVisible()
    // The desktop reference menu has no Groups section: groups are hidden from the column or group header menu.
    expect(screen.queryByText('Groups')).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'Reset' }))
    await userEvent.click(screen.getByRole('button', { name: 'Set default for everyone' }))
    expect(onReset).toHaveBeenCalledOnce()
    expect(onSaveDefault).toHaveBeenCalledOnce()
  })
  it('marks the Display button only when the options differ from the view defaults', () => {
    const { rerender } = render(<I18nProvider><MyIssuesDisplayMenu open={false} onOpenChange={vi.fn()} options={createIssueDisplayOptions({ grouping: 'status' })} onChange={vi.fn()}/></I18nProvider>)
    expect(screen.getByRole('button', { name: 'Display options' }).querySelector('[class*=triggerDot]')).toBeNull()
    rerender(<I18nProvider><MyIssuesDisplayMenu open={false} modified onOpenChange={vi.fn()} options={createIssueDisplayOptions({ grouping: 'status' })} onChange={vi.fn()}/></I18nProvider>)
    expect(screen.getByRole('button', { name: 'Display options' }).querySelector('[class*=triggerDot]')).not.toBeNull()
  })
})

testLocalizedStyle('phone display menu sections', t => {
  layout.phone = true
  render(<I18nProvider><MyIssuesDisplayMenu open phoneIssueMenu myIssuesPhoneMenu hideCompletedIssues
    onOpenChange={vi.fn()} options={createIssueDisplayOptions()} onChange={vi.fn()}/></I18nProvider>)
  loadStyleRules('components/my-issues/my-issues-display-menu.module', '.popover[data-', menuStyles)
  const list = screen.getByLabelText(t('List options'))
  expect(getComputedStyle(list).paddingTop).toBe('3.5px')
  expect(getComputedStyle(list.firstElementChild!).marginBottom).toBe('2px')
  expect(getComputedStyle(screen.getByLabelText(t('Visible issues')).firstElementChild!).marginTop).toBe('4px')
  expect(getComputedStyle(screen.getByLabelText(t('Ordering'))).color).toBe('var(--pk-text-strong)')
})

testLocalizedStyle('phone grouping outside My issues', t => {
  layout.phone = true
  render(<I18nProvider><MyIssuesDisplayMenu open phoneIssueMenu onOpenChange={vi.fn()} options={createIssueDisplayOptions()} onChange={vi.fn()}/></I18nProvider>)
  loadStyleRules('components/my-issues/my-issues-display-menu.module', '.popover[data-issue-display-menu', menuStyles)
  expect(getComputedStyle(screen.getByLabelText(t('Grouping options'))).paddingBottom).toBe('4px')
  expect(getComputedStyle(screen.getByLabelText(t('List options'))).marginTop).toBe('1px')
})

it('preserves custom workflow names alongside translated defaults in phone groups', ({ onTestFinished }) => {
  layout.phone = true
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => { layout.phone = false; localStorage.removeItem('flow:locale') })
  const groups = groupSummaries(['Review', 'In Progress'].map(name => ({
    id: name, label: name, state: { id: name, name, type: 'started', color: '#888' }, issues: [], totalCount: 1,
  })))
  render(<I18nProvider><MyIssuesDisplayMenu open onOpenChange={vi.fn()} options={createIssueDisplayOptions({ grouping: 'status' })} groups={groups} onChange={vi.fn()}/></I18nProvider>)
  expect.soft(screen.queryByRole('button', { name: /Review$/ })).toHaveTextContent('Review')
  expect(screen.queryByRole('button', { name: /进行中$/ })).toHaveTextContent('进行中')
})

it('distinguishes a project called No project from the empty phone group', ({ onTestFinished }) => {
  layout.phone = true
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => { layout.phone = false; localStorage.removeItem('flow:locale') })
  const row = issueToExplorerRow(makeIssue(), 'workspace')
  const [empty] = groupDescriptors({ ...row, project: undefined }, 'project')
  const groups = groupSummaries([{ ...empty, issues: [row] }, { id: 'project-real', label: 'No project', issues: [row] }])
  render(<I18nProvider><MyIssuesDisplayMenu open onOpenChange={vi.fn()} options={createIssueDisplayOptions({ grouping: 'project' })} groups={groups} onChange={vi.fn()}/></I18nProvider>)
  expect(screen.queryAllByText('No project')).toHaveLength(1)
  expect(screen.getByText('无项目')).toBeVisible()
})
