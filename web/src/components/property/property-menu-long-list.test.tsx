import { act, fireEvent, render, screen } from '@testing-library/react'
import { expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { VirtuosoMockContext } from 'react-virtuoso'
import { PropertyMenu } from './property-menu'

const projects = Array.from({ length: 240 }, (_, i) => ({ id: `p${i}`, label: `Project ${i}` }))

it.each(['Project', 'Labels'])('measures the %s popover before mounting a long list', label => {
  const read = window.getComputedStyle
  const counts: number[] = []
  const style = vi.spyOn(window, 'getComputedStyle').mockImplementation((element, pseudo) => {
    if (element.classList.contains('property-command-surface')) counts.push(element.querySelectorAll('[role=option]').length)
    return read(element, pseudo)
  })
  onTestFinished(() => { style.mockRestore() })
  render(<I18nProvider><PropertyMenu label={label} multiple={label === 'Labels'} options={projects}/></I18nProvider>)
  fireEvent.click(screen.getByRole('combobox'))
  expect(screen.getByRole('listbox').querySelectorAll('[role=option]')).toHaveLength(projects.length)
  expect(counts[0]).toBe(0)
})

it.each(['Project', 'Labels'])('keeps every %s button in bounded layout blocks starting at 200 rows', label => {
  const menu = (count: number) => <I18nProvider><PropertyMenu embedded label={label} multiple={label === 'Labels'} options={projects.slice(0, count)}/></I18nProvider>
  const { rerender } = render(menu(199))
  const list = screen.getByRole('listbox')
  expect(list.querySelectorAll(':scope > button')).toHaveLength(199)
  rerender(menu(200))
  const blocks = Array.from(list.querySelectorAll<HTMLElement>(':scope > [role=presentation]'))
  expect(blocks.length).toBeGreaterThan(1)
  expect(list.querySelectorAll('button')).toHaveLength(200)
  for (const block of blocks) {
    expect(block.childElementCount).toBeLessThanOrEqual(32)
    expect(block.style.contentVisibility).toBe('auto')
    expect(block.style.containIntrinsicBlockSize).toBe(`${block.childElementCount * 32}px`)
  }
})

it('keeps the selection, focus and keyboard order through live changes and search', () => {
  const choose = vi.fn()
  const create = vi.fn()
  const menu = (rows: typeof projects) => <I18nProvider><PropertyMenu embedded label="Project" selectedId="p42" teamName="Test"
    options={[{ id: '', label: 'No project' }, ...rows]} onChange={choose} onCreate={create}/></I18nProvider>
  const { rerender } = render(menu(projects))
  const list = screen.getByRole('listbox')
  const input = screen.getByRole('textbox')
  const active = () => document.getElementById(input.getAttribute('aria-activedescendant')!)
  expect(list.firstElementChild).toHaveTextContent('No project')
  expect(active()).toHaveAttribute('aria-checked', 'true')
  expect(active()?.nextElementSibling).toHaveTextContent('Projects in Test team')
  fireEvent.keyDown(input, { key: 'End' })
  expect(active()).toHaveTextContent('Project 239')
  fireEvent.keyDown(input, { key: 'Home' })
  fireEvent.keyDown(input, { key: 'ArrowDown' })
  expect(active()).toHaveTextContent(/^Project 0$/)
  const first = list.querySelector<HTMLButtonElement>('[aria-selected=true]')!
  fireEvent.pointerMove(first.nextElementSibling!)
  expect(active()).toHaveTextContent(/^Project 1$/)
  act(() => first.focus())
  rerender(menu(projects.slice(0, 198)))
  expect(document.activeElement).toHaveTextContent(/^Project 0$/)
  rerender(menu(projects))
  expect(document.activeElement).toHaveTextContent(/^Project 0$/)
  act(() => input.focus())
  fireEvent.change(input, { target: { value: 'Project 218' } })
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(choose).toHaveBeenCalledWith('p218')
  fireEvent.click(screen.getByRole('option', { name: 'Create new project…' }))
  expect(create).toHaveBeenCalledWith('')
})

it('retains an open label group and its search when a live update crosses the threshold', () => {
  const group = { id: 'red', label: 'Red', groupLabel: 'Color', groupId: 'color' }
  const menu = (count: number) => <I18nProvider><PropertyMenu embedded label="Labels" multiple options={[group, ...projects.slice(0, count)]}/></I18nProvider>
  const { rerender } = render(menu(198))
  fireEvent.click(screen.getByText('Color'))
  fireEvent.change(screen.getByRole('textbox', { name: 'Color' }), { target: { value: 're' } })
  rerender(menu(199))
  expect(screen.getByRole('textbox', { name: 'Color' })).toHaveValue('re')
})

it.each([[20, 40], [240, 240]])('opens %i projects with at most %i project row renders', (count, budget) => {
  const rendered = vi.fn()
  const options = projects.slice(0, count).map(project => ({ ...project, get icon() { rendered(); return null } }))
  render(<I18nProvider><PropertyMenu label="Project" selectedId="p0" options={options}/></I18nProvider>)
  fireEvent.click(screen.getByRole('combobox'))
  expect(rendered.mock.calls.length).toBeLessThanOrEqual(budget)
  expect(screen.getByRole('listbox').querySelectorAll('button')).toHaveLength(count)
})

it.each([['Project', 2000], ['Labels', 300]] as const)('keeps the %s list mounted across search and measures again on reopening', (label, count) => {
  const options = Array.from({ length: count }, (_, i) => ({ id: String(i), label: `${i < 3 ? 'Quartz' : label} ${i}` }))
  render(<I18nProvider><PropertyMenu label={label} multiple={label === 'Labels'}
    options={label === 'Project' ? present => present ? options : [] : options}/></I18nProvider>)
  const trigger = screen.getByRole('combobox')
  fireEvent.click(trigger)
  const list = screen.getByRole('listbox')
  const input = screen.getByRole('textbox')
  expect(list.querySelectorAll('button')).toHaveLength(count)
  fireEvent.change(input, { target: { value: 'Quartz' } })
  expect(list.querySelectorAll('button')).toHaveLength(3)
  fireEvent.change(input, { target: { value: '' } })
  // Another sizing pass would replace the listbox with the empty viewport.
  expect(screen.getByRole('listbox')).toBe(list)
  expect(list.querySelectorAll('button')).toHaveLength(count)
  fireEvent.keyDown(input, { key: 'Escape' })
  expect(list).not.toBeInTheDocument()
  fireEvent.click(trigger)
  expect(screen.getByRole('listbox').querySelectorAll('button')).toHaveLength(count)
})

it('shows projects that arrive after the popover opened with a short list', () => {
  const menu = (count: number) => <I18nProvider><PropertyMenu label="Project" options={projects.slice(0, count)}/></I18nProvider>
  const { rerender } = render(menu(20))
  fireEvent.click(screen.getByRole('combobox'))
  const list = screen.getByRole('listbox')
  rerender(menu(240))
  expect(list.querySelectorAll('button')).toHaveLength(240)
})

it('keeps the first five project blocks in normal flow and defers layout farther down', () => {
  render(<I18nProvider><PropertyMenu embedded label="Project" options={projects}/></I18nProvider>)
  const list = screen.getByRole('listbox')
  expect(list.querySelectorAll(':scope > button')).toHaveLength(160)
  expect(list.querySelectorAll(':scope > [role=presentation] > button')).toHaveLength(80)
})

it.each([[60, 61], [61, 60]])('keeps the focused standard option from %i to %i', (before, after) => {
  const menu = (count: number) => <I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 320, itemHeight: 32 }}>
    <PropertyMenu embedded label="Status" options={projects.slice(0, count)}/>
  </VirtuosoMockContext.Provider></I18nProvider>
  const { rerender } = render(menu(before))
  const row = screen.getByText('Project 2').closest('button')!
  act(() => row.focus())
  rerender(menu(after))
  expect(row).toHaveFocus()
})

it.each([[60, 61], [61, 60]])('retains the nested standard search from %i to %i', (before, after) => {
  const submenu = { placeholder: 'Find team', heading: 'Teams', selectedId: '', options: projects.slice(1, 3), onChoose: vi.fn() }
  const menu = (count: number) => <I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 320, itemHeight: 32 }}>
    <PropertyMenu embedded label="Team" options={[{ ...projects[0], submenu }, ...projects.slice(1, count)]}/>
  </VirtuosoMockContext.Provider></I18nProvider>
  const { rerender } = render(menu(before))
  fireEvent.click(screen.getByText('Project 0'))
  const input = screen.getByPlaceholderText('Find team')
  act(() => input.focus())
  fireEvent.change(input, { target: { value: 'Project' } })
  rerender(menu(after))
  expect(input).toHaveFocus()
  expect(input).toHaveValue('Project')
  expect(fireEvent.keyDown(input, { key: 'Enter', isComposing: true })).toBe(true)
  expect(submenu.onChoose).not.toHaveBeenCalled()
})

it.each(['Project', 'Assignee', 'Status'])('keeps a live %s choice by ID and waits after removal', label => {
  const choose = vi.fn()
  const menu = (rows: typeof projects) => <I18nProvider><PropertyMenu embedded label={label} selectedId="p0"
    options={[...(label === 'Status' ? [] : [{ id: '', label: 'No ' + label.toLowerCase() }]), ...rows]} onChange={choose}/></I18nProvider>
  const { rerender } = render(menu(projects.slice(0, 3)))
  const input = screen.getByRole('textbox')
  fireEvent.keyDown(input, { key: 'End' })
  rerender(menu([projects[4], projects[0], { ...projects[2], label: 'Renamed' }]))
  expect(screen.getByText('Renamed').closest('button')).toHaveAttribute('aria-selected', 'true')
  rerender(menu([projects[4], projects[0]]))
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(choose).not.toHaveBeenCalled()
  fireEvent.keyDown(input, { key: 'Home' })
  fireEvent.keyDown(input, { key: 'Enter', isComposing: true })
  expect(choose).not.toHaveBeenCalled()
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(choose).toHaveBeenCalledExactlyOnceWith(label === 'Status' ? 'p4' : '')
})

it('reveals the last of 240 labels from the keyboard', () => {
  render(<I18nProvider><PropertyMenu embedded label="Labels" multiple options={projects}/></I18nProvider>)
  const last = screen.getByText('Project 239').closest('button')!
  const scroll = vi.fn()
  Object.defineProperty(last, 'scrollIntoView', { configurable: true, value: scroll })
  fireEvent.keyDown(screen.getByRole('textbox'), { key: 'End' })
  expect(last).toHaveAttribute('aria-selected', 'true')
  expect(scroll).toHaveBeenCalledWith({ block: 'nearest' })
})

it.each([30, 200, 201, 3000])('reveals the last of %i projects from the keyboard', count => {
  const options = Array.from({ length: count }, (_, id) => ({ id: String(id), label: 'Row ' + id }))
  render(<I18nProvider><PropertyMenu embedded label="Project" options={options}/></I18nProvider>)
  const last = screen.getByText('Row ' + (count - 1)).closest('button')!
  const scroll = vi.fn()
  Object.defineProperty(last, 'scrollIntoView', { configurable: true, value: scroll })
  fireEvent.keyDown(screen.getByRole('textbox'), { key: 'End' })
  expect(last).toHaveAttribute('aria-selected', 'true')
  expect(scroll).toHaveBeenCalledWith({ block: 'nearest' })
})

it('keeps unchanged label buttons stable while selection and callbacks change', () => {
  const renderRow = vi.fn((option: typeof projects[number]) => option)
  const choices = projects.map(p => ({ ...p, color: '#333', renderRow: () => renderRow(p) }))
  const menu = (selectedIds: string[], onChange: (id: string) => void) => <I18nProvider>
    <PropertyMenu embedded label="Labels" multiple options={choices.map(choice => ({ ...choice }))} selectedIds={selectedIds} onChange={onChange}/>
  </I18nProvider>
  const before = vi.fn(), after = vi.fn()
  const { rerender } = render(menu(['p1'], before))
  const option = (id: string) => document.querySelector<HTMLButtonElement>(`button[role=option][id$="-${id}"]`)!
  const unchanged = option('p200')
  expect(renderRow).toHaveBeenCalled()
  renderRow.mockClear()
  rerender(menu(['p1', 'p239'], after))
  expect(option('p239')).toHaveAttribute('aria-checked', 'true')
  expect(renderRow).toHaveBeenCalledTimes(1)
  expect(option('p200')).toBe(unchanged)
  fireEvent.click(unchanged)
  expect(after).toHaveBeenCalledWith('p200')
  expect(before).not.toHaveBeenCalled()
})
