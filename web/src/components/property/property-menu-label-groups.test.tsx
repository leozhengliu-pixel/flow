import { simulateMenuExit } from '@/test/menu-exit'
import { controlAnimationFrames } from '@/test/animation-frames'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, onTestFinished, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { PropertyMenu, type PropertyOption } from './property-menu'

const longGroup = '事务类型与优先级分类标签组（客户可见）'
const options: PropertyOption[] = [
  { id: 'defect', label: '缺陷', color: '#26b5ce', scope: 'Workspace', groupId: 'kind', groupLabel: longGroup, groupColor: '#26b5ce', i18nIgnore: true },
  { id: 'request', label: '功能请求', color: '#26b5ce', scope: 'Workspace', groupId: 'kind', groupLabel: longGroup, groupColor: '#26b5ce', i18nIgnore: true },
  { id: 'team-a', label: '团队A', color: '#4cb782', scope: 'team_1', groupId: 'team-group', groupLabel: '团队范围的标签组', i18nIgnore: true },
  { id: 'onboarding', label: '新手入门', color: '#4cb782', scope: 'Workspace', i18nIgnore: true },
]

function renderMenu(selectedIds: string[] = [], props: Partial<Parameters<typeof PropertyMenu>[0]> = {}) {
  const onChange = vi.fn()
  const onCreate = vi.fn()
  render(<I18nProvider><PropertyMenu multiple kind="labels" label="Labels" options={options} selectedIds={selectedIds} onChange={onChange} onCreate={onCreate} {...props}/></I18nProvider>)
  return { onChange, onCreate }
}

async function openMenu() {
  const user = userEvent.setup()
  await user.click(screen.getByRole('combobox', { name: /Change Labels/ }))
  return { user, dialog: await screen.findByRole('dialog', { name: 'Change Labels' }) }
}

const groupRow = (dialog: HTMLElement, name: string) => [...dialog.querySelectorAll<HTMLElement>('.property-command-label-group-option')].find(row => row.querySelector('.property-command-group-copy > .property-command-label')?.textContent === name)!

describe('label group rows', () => {
  it('opens the first visible group from the keyboard before choosing a label', async () => {
    onTestFinished(() => localStorage.removeItem('flow:label-usage'))
    const { onChange } = renderMenu([], { groupHeading: 'Workspace labels' })
    const { user, dialog } = await openMenu()
    const input = within(dialog).getByRole('textbox')
    const first = groupRow(dialog, '团队范围的标签组')
    await user.click(input)
    await user.keyboard('{ArrowDown}{Enter}')
    expect(onChange).not.toHaveBeenCalled()
    expect(document.getElementById(input.getAttribute('aria-activedescendant')!)).toBe(first)
    expect(first).toHaveAttribute('aria-selected', 'true')
    await waitFor(() => expect(screen.getByRole('textbox', { name: '团队范围的标签组' })).toHaveFocus())
    await user.keyboard('{Enter}')
    expect(onChange).toHaveBeenCalledExactlyOnceWith('team-a')
  })

  it('only chooses a grouped search result when its path is visible', () => {
    onTestFinished(() => localStorage.removeItem('flow:label-usage'))
    const { onChange } = renderMenu([], { embedded: true, onCreate: undefined })
    const input = screen.getByRole('textbox')
    fireEvent.change(input, { target: { value: '缺' } })
    expect(screen.queryByRole('option')).toBeNull()
    fireEvent.keyDown(input, { key: 'Enter' })
    expect(onChange).not.toHaveBeenCalled()
    fireEvent.change(input, { target: { value: '缺陷' } })
    fireEvent.keyDown(input, { key: 'Enter' })
    expect(onChange).toHaveBeenCalledExactlyOnceWith('defect')
  })

  it('returns to the label search when a live edit removes the last label in a group', async () => {
    const menu = (labels: PropertyOption[]) => <I18nProvider><PropertyMenu multiple kind="labels" label="Labels" options={labels}/></I18nProvider>
    const { rerender } = render(menu([options[0], options[3]]))
    const { user, dialog } = await openMenu()
    const search = within(dialog).getByRole('textbox')
    await user.click(groupRow(dialog, longGroup))
    const submenu = await screen.findByRole('option', { name: '缺陷' })
    await waitFor(() => expect(submenu.closest('.property-command-label-submenu')?.querySelector('input')).toHaveFocus())
    rerender(menu([options[3]]))
    expect(submenu).not.toBeInTheDocument()
    expect(search).toHaveFocus()
    await user.keyboard('c')
    expect(search).toHaveValue('c')
  })

  it('closes with one Escape while a label description is showing', async () => {
    renderMenu()
    const { user, dialog } = await openMenu()
    await user.hover(within(dialog).getByRole('option', { name: /新手入门/ }))
    await waitFor(() => expect(document.querySelector('.label-hover-preview')).toBeInTheDocument())
    await user.keyboard('{Escape}')
    await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Change Labels' })).not.toBeInTheDocument())
  })

  it('keeps a newer focus choice in the main property menu', async () => {
    const nextFrame = controlAnimationFrames()
    renderMenu()
    const { dialog } = await openMenu()
    const option = within(dialog).getByRole('option', { name: /新手入门/ })
    option.focus()
    nextFrame()
    expect(option).toHaveFocus()
  })

  it('keeps a newer focus choice when entering a label group', async () => {
    const nextFrame = controlAnimationFrames()
    renderMenu()
    const { user, dialog } = await openMenu()
    await user.click(groupRow(dialog, longGroup))
    const option = screen.getByRole('option', { name: /功能请求/ })
    option.focus()
    nextFrame()
    expect(option).toHaveFocus()
  })

  it('render the icon, the name and the submenu marker as direct cells of one row', async () => {
    renderMenu()
    const { dialog } = await openMenu()
    const row = groupRow(dialog, longGroup)
    // Cells sit side by side in the row's grid: icon, then the name (which ellipsizes), then the 16px marker.
    expect([...row.children].map(child => child.className)).toEqual(['property-command-option-background', 'property-command-icon', 'property-command-group-copy', 'property-command-group-chevron'])
    expect(row.querySelector('.property-command-group-copy > .property-command-label')).toHaveTextContent(longGroup)
    expect(row.querySelector('.property-command-group-chevron .flow-submenu-chevron')).toHaveTextContent('▶')
    // No checkbox until one of the group's labels is selected.
    expect(row.querySelector('.property-command-checkbox')).toBeNull()
    expect(row).toHaveAttribute('aria-checked', 'false')
  })

  it('list team labels under their own heading above the workspace labels', async () => {
    renderMenu()
    const { dialog } = await openMenu()
    expect([...dialog.querySelectorAll('.property-command-group')].map(item => item.textContent)).toEqual(['Team labels', 'Workspace labels'])
    const rows = [...dialog.querySelectorAll('.property-command-options [role=option]')].map(row => row.querySelector('.property-command-label')?.textContent)
    expect(rows).toEqual(['团队范围的标签组', longGroup, '新手入门'])
  })

  it('tick a group with a selected label, name the label and lead the list with it', async () => {
    const { onChange } = renderMenu(['request'])
    const { user, dialog } = await openMenu()
    const row = within(dialog).getAllByRole('option')[0]
    expect(row).toHaveClass('property-command-label-group-option')
    expect(row).toHaveAttribute('aria-checked', 'true')
    expect(row.querySelector('.property-command-group-detail')).toHaveTextContent('功能请求')
    // Clearing the tick unselects the group's label.
    await user.click(row.querySelector('.property-command-checkbox')!)
    expect(onChange).toHaveBeenCalledWith('request')
  })

  it('open the group submenu and choosing a label closes the picker', async () => {
    const { onChange } = renderMenu()
    const { user, dialog } = await openMenu()
    await user.click(groupRow(dialog, longGroup))
    const submenu = await waitFor(() => { const element = document.querySelector<HTMLElement>('.property-command-label-submenu'); expect(element).not.toBeNull(); return element! })
    expect(within(submenu).getAllByRole('option').map(option => option.textContent)).toEqual(['缺陷', '功能请求'])
    expect(fireEvent.keyDown(within(submenu).getByRole('textbox'), { key: 'Enter', isComposing: true })).toBe(true)
    expect(onChange).not.toHaveBeenCalled()
    await user.click(within(submenu).getByRole('option', { name: '功能请求' }))
    expect(onChange).toHaveBeenCalledWith('request')
    await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Change Labels' })).not.toBeInTheDocument())
  })

  it('waits for composition before creating a label from search', async () => {
    const { onCreate } = renderMenu()
    const { user, dialog } = await openMenu()
    const input = within(dialog).getByRole('textbox')
    await user.type(input, '性能')
    expect(fireEvent.keyDown(input, { key: 'Enter', isComposing: true })).toBe(true)
    expect(onCreate).not.toHaveBeenCalled()
    await user.keyboard('{Enter}')
    expect(onCreate).toHaveBeenCalledWith('性能')
  })

  it('create a label inside the group from its submenu', async () => {
    const { onCreate } = renderMenu()
    const { user, dialog } = await openMenu()
    await user.click(groupRow(dialog, longGroup))
    const submenu = await waitFor(() => { const element = document.querySelector<HTMLElement>('.property-command-label-submenu'); expect(element).not.toBeNull(); return element! })
    await user.type(within(submenu).getByRole('textbox'), '性能')
    await user.click(within(submenu).getByRole('option', { name: /性能/ }))
    expect(onCreate).toHaveBeenCalledWith('性能', 'kind')
  })

  it('a search lists labels of groups as "Group › Label"', async () => {
    renderMenu()
    const { user, dialog } = await openMenu()
    await user.type(within(dialog).getByRole('textbox'), '缺陷')
    const row = within(dialog).getAllByRole('option')[0]
    expect(row.querySelector('.property-command-group-copy.is-path .property-command-group-path')).toHaveTextContent(longGroup)
    expect(row.querySelector('.property-command-group-copy.is-path > .property-command-label')).toHaveTextContent('缺陷')
    expect(dialog.querySelectorAll('.property-command-label-group-option')).toHaveLength(0)
  })

  it('a frequently used label of a group names its group after it', async () => {
    render(<I18nProvider><PropertyMenu multiple kind="labels" label="Labels" options={options.map(option => option.id === 'defect' ? { ...option, issueCount: 2 } : option)} selectedIds={[]} onChange={vi.fn()}/></I18nProvider>)
    const { dialog } = await openMenu()
    expect(dialog.querySelector('.property-command-group')).toHaveTextContent('Frequently used')
    const row = within(dialog).getAllByRole('option')[0]
    expect(row.querySelector('.property-command-group-copy > .property-command-label')).toHaveTextContent('缺陷')
    expect(row.querySelector('.property-command-group-detail')).toHaveTextContent(longGroup)
  })
})

it('reads only the selected person for a closed menu and keeps the first matching card', async () => {
  const unrelated = vi.fn(() => ({ id: 'other', name: 'Other' }))
  const choices = [{ id: 'other', label: 'Other', get person() { return unrelated() } }, { id: 'one', label: 'First' }, { id: 'one', label: 'Second' }]
  render(<I18nProvider><PropertyMenu label="Owner" value="First" options={choices}/></I18nProvider>)
  expect(unrelated).not.toHaveBeenCalled()
  await userEvent.hover(screen.getByRole('combobox'))
  expect(await screen.findByRole('tooltip')).toHaveTextContent('First')
})

it('builds the project rows on controlled opening and keeps them during exit', () => {
  const choices = [{ id: 'a', label: 'Alpha' }, { id: 'b', label: 'Beta' }]
  const maps = vi.spyOn(choices, 'map')
  const menu = (open: boolean) => <I18nProvider><PropertyMenu label="Project" selectedId="b" options={choices} open={open}/></I18nProvider>
  const styles = simulateMenuExit()
  try {
    const view = render(menu(false))
    expect(maps).not.toHaveBeenCalled()
    view.rerender(menu(true))
    const rows = screen.getAllByRole('option')
    expect(rows.map(row => row.textContent)).toEqual(['Beta', 'Alpha'])
    view.rerender(menu(false))
    expect(document.querySelector('[data-state="closed"] [role=option]')).toBe(rows[0])
    expect(rows[1]).toBeInTheDocument()
  } finally { styles.mockRestore() }
})

it('shows choices immediately on a phone and retains them in the closing sheet', () => {
  const media = window.matchMedia
  const phone = vi.spyOn(window, 'matchMedia').mockImplementation(query => ({ ...media(query), matches: query === '(max-width: 767px)' }))
  const styles = simulateMenuExit('dialog')
  try {
    const menu = (open: boolean) => <I18nProvider><PropertyMenu label="Project" selectedId="a" options={[{ id: 'a', label: 'Alpha' }]} open={open}/></I18nProvider>
    const view = render(menu(false))
    view.rerender(menu(true))
    const choice = screen.getByRole('option', { name: 'Alpha' })
    expect(choice.closest('.phone-menu-surface')).toHaveAttribute('data-state', 'open')
    view.rerender(menu(false))
    expect(choice.closest('.phone-menu-surface')).toHaveAttribute('data-state', 'closed')
  } finally {
    styles.mockRestore()
    phone.mockRestore()
  }
})

it('opens the selected submenu from the keyboard on the first render', () => {
  const submenu = { placeholder: 'Select team', heading: 'Teams', selectedId: 'a', options: [{ id: 'a', label: 'Alpha' }], onChoose: vi.fn() }
  render(<I18nProvider><PropertyMenu label="Team" selectedId="team" options={[{ id: 'team', label: 'Team', submenu }]} open tree/></I18nProvider>)
  fireEvent.keyDown(screen.getByRole('textbox'), { key: 'ArrowRight' })
  const choices = screen.getByRole('listbox', { name: 'Teams' })
  expect(within(choices).getByRole('option', { name: 'Alpha' })).toHaveAttribute('aria-checked', 'true')
})

it('opens a fixed-width menu without rendering again when its surface mounts', async () => {
  const renders = vi.fn()
  renderMenu([], { customTrigger: ({ openMenu }) => {
    renders()
    return <button onClick={() => openMenu()}>Choose labels</button>
  } })
  renders.mockClear()
  fireEvent.click(screen.getByText('Choose labels'))
  expect(await screen.findByRole('listbox')).toBeVisible()
  expect(renders).toHaveBeenCalledTimes(2)
})

it.each(['input', 'enter', 'space'] as const)('handles a nested label keyboard choice once via %s', async mode => {
  const { onChange } = renderMenu(['onboarding'], { options: [options[3], ...options.slice(0, 2)] })
  const { user, dialog } = await openMenu()
  await user.click(groupRow(dialog, longGroup))
  const input = await screen.findByRole('textbox', { name: longGroup })
  if (mode === 'input') {
    await user.type(input, '功能')
  } else {
    screen.getByRole('option', { name: '功能请求' }).focus()
  }
  await user.keyboard(mode === 'space' ? ' ' : '{Enter}')
  expect(onChange.mock.calls).toEqual([['request']])
})

it('handles Enter inside a nested option menu without reopening the parent choice', async () => {
  const onChoose = vi.fn()
  const onChange = vi.fn()
  render(<I18nProvider><PropertyMenu embedded label="Team" onChange={onChange} options={[
    { id: 'other', label: 'Other' },
    { id: 'more', label: 'More', submenu: { heading: 'Teams', placeholder: 'Find team', options: [{ id: 'green', label: 'Green' }], selectedId: '', onChoose } },
  ]}/></I18nProvider>)
  fireEvent.click(screen.getByText('More'))
  fireEvent.keyDown(screen.getByPlaceholderText('Find team'), { key: 'Enter' })
  expect(onChoose).toHaveBeenCalledExactlyOnceWith('green')
  expect(onChange).not.toHaveBeenCalled()
})

it('wraps Page Up over three visible label rows when the groups contain more than a page of labels', async () => {
  const extra = Array.from({ length: 7 }, (_, index) => ({ ...options[0], id: 'extra-' + index, label: 'Extra ' + index }))
  const { onChange } = renderMenu([], { options: [...options, ...extra], groupHeading: 'Workspace labels' })
  const { user, dialog } = await openMenu()
  expect(within(dialog).getAllByRole('option')).toHaveLength(3)
  const input = within(dialog).getByRole('textbox')
  await user.click(input)
  await user.keyboard('{Home}{PageUp}')
  expect(groupRow(dialog, longGroup)).toHaveAttribute('aria-selected', 'true')
  expect(onChange).not.toHaveBeenCalled()
})

it('returns from the group search to the parent search on keyboard Escape', async () => {
  renderMenu()
  const { user, dialog } = await openMenu()
  const search = within(dialog).getByRole('textbox')
  await user.hover(groupRow(dialog, longGroup))
  const nested = await screen.findByRole('textbox', { name: longGroup })
  await user.type(nested, '缺')
  await user.keyboard('{Escape}')
  await waitFor(() => expect(search).toHaveFocus())
  expect(dialog).toBeInTheDocument()
  await user.keyboard('{Escape}')
  await waitFor(() => expect(dialog).not.toBeInTheDocument())
})

const area = [
  { id: 'red', label: 'Red', groupId: 'area', groupLabel: 'Area' },
  { id: 'blue', label: 'Blue', groupId: 'area', groupLabel: 'Area' },
]

it('keeps a clicked group closed after Escape until the next hover', () => {
  vi.useFakeTimers()
  onTestFinished(() => { vi.useRealTimers() })
  render(<I18nProvider><PropertyMenu label="Labels" multiple options={area}/></I18nProvider>)
  fireEvent.click(screen.getByRole('combobox'))
  const search = screen.getByRole('textbox')
  const group = screen.getByRole('option', { name: 'Area' })
  fireEvent.pointerEnter(group)
  fireEvent.click(group)
  const child = screen.getByRole('textbox', { name: 'Area' })
  act(() => child.focus())
  fireEvent.keyDown(child, { key: 'Escape' })
  expect(search).toHaveFocus()
  act(() => vi.advanceTimersByTime(350))
  expect(group).toHaveAttribute('aria-expanded', 'false')
  expect(search).toHaveFocus()
  fireEvent.pointerLeave(group)
  fireEvent.pointerEnter(group)
  act(() => vi.advanceTimersByTime(300))
  expect(screen.getByRole('textbox', { name: 'Area' })).toBeVisible()
})

it.each(['focus', 'Escape'])('handles Escape in the parent while the group exits after %s', action => {
  const styles = simulateMenuExit()
  onTestFinished(() => { styles.mockRestore() })
  render(<I18nProvider><PropertyMenu label="Labels" multiple options={area}/></I18nProvider>)
  fireEvent.click(screen.getByRole('combobox'))
  const parent = screen.getByRole('textbox')
  fireEvent.click(screen.getByText('Area'))
  const child = screen.getByRole('textbox', { name: 'Area' })
  act(() => child.focus())
  if (action === 'focus') act(() => parent.focus())
  else fireEvent.keyDown(child, { key: 'Escape' })
  expect(child.closest('[role=dialog]')).toHaveAttribute('data-state', 'closed')
  expect(parent.closest('[role=dialog]')).toHaveAttribute('data-state', 'open')
  expect(parent).toHaveFocus()
  fireEvent.keyDown(parent, { key: 'Escape' })
  expect(parent.closest('[role=dialog]')).toHaveAttribute('data-state', 'closed')
})

it.each(['another group', 'another control'])('keeps focus on %s after a group Escape', async target => {
  render(<I18nProvider><button>Other</button><PropertyMenu label="Labels" multiple options={[
    ...area, { id: 'high', label: 'High', groupId: 'kind', groupLabel: 'Kind' },
  ]}/></I18nProvider>)
  fireEvent.click(screen.getByRole('combobox'))
  fireEvent.click(screen.getByText('Area'))
  const old = screen.getByRole('textbox', { name: 'Area' })
  act(() => old.focus())
  fireEvent.keyDown(old, { key: 'Escape' })
  const group = target === 'another group'
  if (group) fireEvent.click(screen.getByText('Kind'))
  const next = group ? screen.getByRole('textbox', { name: 'Kind' }) : screen.getByText('Other')
  act(() => next.focus())
  if (group) fireEvent.change(next, { target: { value: 'hi' } })
  await act(() => new Promise<void>(resolve => setTimeout(resolve, 40)))
  expect(next).toHaveFocus()
  if (group) expect(next).toHaveValue('hi')
})

it.each([true, false])('requires new typing after losing a match and blocks exit keys, grouped %s', grouped => {
  const styles = simulateMenuExit()
  onTestFinished(() => { styles.mockRestore() })
  const create = vi.fn(), choose = vi.fn()
  const menu = (rows: PropertyOption[]) => <I18nProvider><PropertyMenu multiple label="Labels"
    options={grouped ? rows : rows.map(({ id, label }) => ({ id, label }))}
    onCreate={create} onChange={choose}/></I18nProvider>
  const view = render(menu(area))
  fireEvent.click(screen.getByRole('combobox'))
  if (grouped) fireEvent.click(screen.getByText('Area'))
  const input = grouped ? screen.getByRole('textbox', { name: 'Area' }) : screen.getByRole('textbox')
  act(() => input.focus())
  fireEvent.change(input, { target: { value: 'Red' } })
  view.rerender(menu(area.slice(1)))
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(create).not.toHaveBeenCalled()
  fireEvent.change(input, { target: { value: 'Rose' } })
  fireEvent.keyDown(input, { key: 'Escape' })
  expect(input.closest('[role=dialog]')).toHaveAttribute('data-state', 'closed')
  for (const key of ['Enter', 'ArrowDown', '1', ' ']) expect(fireEvent.keyDown(input, { key })).toBe(false)
  expect(create).not.toHaveBeenCalled()
  expect(choose).not.toHaveBeenCalled()
})

it.each([false, true])('activates workspace Create after the last match disappears, phone %s', async phone => {
  const media = window.matchMedia
  const mock = vi.spyOn(window, 'matchMedia').mockImplementation(query => ({ ...media(query), matches: phone && query === '(max-width: 767px)' }))
  onTestFinished(() => { mock.mockRestore() })
  const user = userEvent.setup()
  const create = vi.fn()
  const menu = (options: PropertyOption[]) => <I18nProvider><PropertyMenu multiple label="Labels" options={options} onCreate={create}/></I18nProvider>
  const view = render(menu([{ id: 'launch', label: 'Launch' }]))
  const trigger = screen.getByRole('combobox')
  await user.click(trigger)
  await user.type(screen.getByRole('textbox'), 'Launch')
  expect(screen.getByRole('option', { name: 'Launch' })).toBeVisible()
  view.rerender(menu([]))
  await user.keyboard('{Enter}')
  expect(create).not.toHaveBeenCalled()
  await user.tab()
  expect(screen.getByRole('option', { name: /Create new workspace label/ })).toHaveFocus()
  await user.keyboard('{Enter}')
  expect(create).toHaveBeenCalledExactlyOnceWith('Launch')
  await user.click(trigger)
  expect(screen.getByRole('textbox')).toHaveValue('')
})

it.each(['labels', 'milestone', 'project', 'standard'] as const)('creates from the focused %s button with a match still visible', async kind => {
  onTestFinished(() => localStorage.removeItem('flow:label-usage'))
  const user = userEvent.setup()
  const create = vi.fn(), choose = vi.fn()
  const triggerLabel = kind === 'labels' ? 'Labels' : kind
  render(<I18nProvider><PropertyMenu label={triggerLabel} kind={kind} multiple={kind === 'labels'}
    options={[{ id: 'launch', label: 'Launch' }]} onChange={choose} onCreate={create}
    createOptionLabel={name => 'Create ' + name}/></I18nProvider>)
  const trigger = screen.getByRole('combobox')
  await user.click(trigger)
  await user.type(screen.getByRole('textbox'), 'Lau')
  await user.tab()
  await user.tab()
  expect(screen.getByRole('option', { name: /^Create/ })).toHaveFocus()
  await user.keyboard('{Enter}')
  expect(choose).not.toHaveBeenCalled()
  expect(create).toHaveBeenCalledExactlyOnceWith(kind === 'project' ? '' : 'Lau')
  await user.click(trigger)
  await user.type(screen.getByRole('textbox'), 'Lau{Enter}')
  expect(choose).toHaveBeenCalledExactlyOnceWith('launch')
})

it('continues arrow navigation after tabbing into a label group', async () => {
  onTestFinished(() => localStorage.removeItem('flow:label-usage'))
  const user = userEvent.setup()
  const choose = vi.fn()
  render(<I18nProvider><PropertyMenu label="Labels" multiple options={area} onChange={choose}/></I18nProvider>)
  fireEvent.click(screen.getByRole('combobox'))
  fireEvent.click(screen.getByText('Area'))
  act(() => screen.getByRole('textbox', { name: 'Area' }).focus())
  await user.tab()
  expect(screen.getByRole('option', { name: 'Red' })).toHaveFocus()
  await user.keyboard('{ArrowDown}{Enter}')
  expect(choose).toHaveBeenCalledExactlyOnceWith('blue')
})

it('creates from the focused group button with a match still visible', async () => {
  const user = userEvent.setup()
  const create = vi.fn(), choose = vi.fn()
  render(<I18nProvider><PropertyMenu label="Labels" multiple options={area} onChange={choose} onCreate={create}/></I18nProvider>)
  const trigger = screen.getByRole('combobox')
  fireEvent.click(trigger)
  fireEvent.click(screen.getByText('Area'))
  const input = screen.getByRole('textbox', { name: 'Area' })
  act(() => input.focus())
  fireEvent.change(input, { target: { value: 'Re' } })
  await user.tab()
  await user.tab()
  expect(screen.getByRole('option', { name: /Create label in group/ })).toHaveFocus()
  await user.keyboard('{Enter}')
  expect(choose).not.toHaveBeenCalled()
  expect(create).toHaveBeenCalledExactlyOnceWith('Re', 'area')
  await user.click(trigger)
  expect(screen.getByRole('textbox')).toHaveValue('')
})

it('activates the focused Create button after a group match disappears', async () => {
  const user = userEvent.setup()
  const create = vi.fn()
  const menu = (rows: PropertyOption[]) => <I18nProvider><PropertyMenu label="Labels" multiple
    options={rows} onCreate={create}/></I18nProvider>
  const view = render(menu(area))
  fireEvent.click(screen.getByRole('combobox'))
  fireEvent.click(screen.getByText('Area'))
  const input = screen.getByRole('textbox', { name: 'Area' })
  act(() => input.focus())
  fireEvent.change(input, { target: { value: 'Red' } })
  view.rerender(menu(area.slice(1)))
  await user.keyboard('{Enter}')
  expect(create).not.toHaveBeenCalled()
  await user.tab()
  expect(screen.getByRole('option', { name: /Create label in group.*Red/ })).toHaveFocus()
  await user.keyboard('{Enter}')
  expect(create).toHaveBeenCalledExactlyOnceWith('Red', 'area')
})

it('highlights the surviving group match and waits for Enter before choosing it', () => {
  onTestFinished(() => localStorage.removeItem('flow:label-usage'))
  const choose = vi.fn()
  const menu = (rows: PropertyOption[]) => <I18nProvider><PropertyMenu label="Labels" multiple options={rows} onChange={choose}/></I18nProvider>
  const view = render(menu(area))
  fireEvent.click(screen.getByRole('combobox'))
  fireEvent.click(screen.getByText('Area'))
  const input = screen.getByRole('textbox', { name: 'Area' })
  fireEvent.change(input, { target: { value: 'e' } })
  view.rerender(menu(area.slice(1)))
  expect(screen.getByRole('option', { name: 'Blue' })).toHaveAttribute('aria-selected', 'true')
  expect(choose).not.toHaveBeenCalled()
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(choose).toHaveBeenCalledExactlyOnceWith('blue')
})

it('keeps the focused group query when another user moves it to selected', () => {
  const draw = (selectedIds: string[]) => <I18nProvider><PropertyMenu multiple label="Labels"
    options={area} selectedIds={selectedIds}/></I18nProvider>
  const view = render(draw([]))
  fireEvent.click(screen.getByRole('combobox'))
  fireEvent.click(screen.getByText('Area'))
  const input = () => screen.getByRole('textbox', { name: 'Area' })
  act(() => input().focus())
  fireEvent.change(input(), { target: { value: 're' } })
  for (const ids of [['blue'], []]) {
    view.rerender(draw(ids))
    expect(input()).toHaveValue('re')
    expect(input()).toHaveFocus()
    expect(screen.getByRole('option', { name: 'Red' })).toHaveAttribute('aria-selected', 'true')
  }
})
