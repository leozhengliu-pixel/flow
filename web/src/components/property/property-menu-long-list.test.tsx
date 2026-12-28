import { act, fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { VirtuosoMockContext } from 'react-virtuoso'
import { PropertyMenu } from './property-menu'

const projects = Array.from({ length: 240 }, (_, i) => ({ id: `p${i}`, label: `Project ${i}` }))

function expectChoices(list: HTMLElement, count: number) {
  const buttons = list.querySelectorAll('button')
  if (count <= 80) {
    expect(buttons).toHaveLength(count)
    expect(list.querySelectorAll(':scope > button')).toHaveLength(count)
    expect(list.querySelector('[aria-posinset], [data-skipped]')).toBeNull()
    return
  }
  expect(buttons.length).toBeLessThanOrEqual(32)
  expect(buttons[0]).toHaveAttribute('aria-posinset', '1')
  expect(buttons[buttons.length - 1]).toHaveAttribute('aria-posinset', String(count))
  let position = 0
  for (const row of list.querySelectorAll<HTMLElement>('[data-skipped], button')) {
    if (row.dataset.skipped) {
      expect(row.style.height).toBe(Number(row.dataset.skipped) * 32 + 'px')
      position += Number(row.dataset.skipped)
    } else {
      expect(row).toHaveAttribute('aria-posinset', String(++position))
      expect(row).toHaveAttribute('aria-setsize', String(count))
    }
  }
  expect(position).toBe(count)
}

function printList() {
  act(() => { window.dispatchEvent(new Event('beforeprint')) })
  onTestFinished(() => { act(() => { window.dispatchEvent(new Event('afterprint')) }) })
}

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
  expectChoices(screen.getByRole('listbox'), projects.length)
  expect(counts[0]).toBe(0)
})

it.each(['Project', 'Labels'])('shows every %s choice in order across scroll, print and live threshold changes', label => {
  const menu = (count: number) => <I18nProvider><PropertyMenu embedded label={label} multiple={label === 'Labels'} options={projects.slice(0, count)}/></I18nProvider>
  const { rerender } = render(menu(80))
  const list = screen.getByRole('listbox')
  expectChoices(list, 80)
  for (const count of [81, 199, 200]) {
    rerender(menu(count))
    expectChoices(list, count)
  }
  const seen = new Set<string>()
  for (let index = 0; index < 200; index += 14) {
    fireEvent.scroll(list, { target: { scrollTop: index * 32 } })
    expectChoices(list, 200)
    for (const button of list.querySelectorAll('button')) {
      const name = projects[Number(button.ariaPosInSet) - 1].label
      expect(button.textContent).toBe(name)
      seen.add(name)
    }
  }
  expect(seen.size).toBe(200)
  printList()
  expect(list.querySelectorAll('button')).toHaveLength(200)
  act(() => { window.dispatchEvent(new Event('afterprint')) })
  expectChoices(list, 200)
  rerender(menu(80))
  expectChoices(list, 80)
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
  const { rerender } = render(menu(79))
  fireEvent.click(screen.getByText('Color'))
  fireEvent.change(screen.getByRole('textbox', { name: 'Color' }), { target: { value: 're' } })
  for (const count of [80, 198, 199]) {
    rerender(menu(count))
    fireEvent.scroll(screen.getByRole('listbox', { name: 'Labels' }), { target: { scrollTop: 32 * 52 } })
    expect(screen.getByRole('textbox', { name: 'Color' })).toHaveValue('re')
  }
})

it.each([[20, 40], [240, 240]])('opens %i projects with at most %i project row renders', (count, budget) => {
  const rendered = vi.fn()
  const options = projects.slice(0, count).map(project => ({ ...project, get icon() { rendered(); return null } }))
  render(<I18nProvider><PropertyMenu label="Project" selectedId="p0" options={options}/></I18nProvider>)
  fireEvent.click(screen.getByRole('combobox'))
  expect(rendered.mock.calls.length).toBeLessThanOrEqual(budget)
  expectChoices(screen.getByRole('listbox'), count)
})

it.each([['Project', 2000], ['Labels', 300]] as const)('keeps the %s list mounted across search and measures again on reopening', (label, count) => {
  const options = Array.from({ length: count }, (_, i) => ({ id: String(i), label: `${i < 3 ? 'Quartz' : label} ${i}` }))
  render(<I18nProvider><PropertyMenu label={label} multiple={label === 'Labels'}
    options={label === 'Project' ? present => present ? options : [] : options}/></I18nProvider>)
  const trigger = screen.getByRole('combobox')
  fireEvent.click(trigger)
  const list = screen.getByRole('listbox')
  const input = screen.getByRole('textbox')
  expectChoices(list, count)
  fireEvent.change(input, { target: { value: 'Quartz' } })
  expect(list.querySelectorAll('button')).toHaveLength(3)
  fireEvent.change(input, { target: { value: '' } })
  // Another sizing pass would replace the listbox with the empty viewport.
  expect(screen.getByRole('listbox')).toBe(list)
  expectChoices(list, count)
  fireEvent.keyDown(input, { key: 'Escape' })
  expect(list).not.toBeInTheDocument()
  fireEvent.click(trigger)
  expectChoices(screen.getByRole('listbox'), count)
})

it('shows projects that arrive after the popover opened with a short list', () => {
  const menu = (count: number) => <I18nProvider><PropertyMenu label="Project" options={projects.slice(0, count)}/></I18nProvider>
  const { rerender } = render(menu(20))
  fireEvent.click(screen.getByRole('combobox'))
  const list = screen.getByRole('listbox')
  rerender(menu(240))
  expectChoices(list, 240)
})

it('retains the focused project and its tab neighbours across a long scroll', () => {
  render(<I18nProvider><PropertyMenu embedded label="Project" options={projects}/></I18nProvider>)
  const list = screen.getByRole('listbox')
  const button = screen.getByText('Project 3').closest('button')!
  act(() => button.focus())
  fireEvent.scroll(list, { target: { scrollTop: 180 * 32 } })
  expect(button).toHaveFocus()
  expect(button.previousElementSibling).toHaveTextContent('Project 2')
  expect(button.nextElementSibling).toHaveTextContent('Project 4')
  expect(screen.getByText('Project 180')).toBeInTheDocument()
  expectChoices(list, 240)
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
  // Printing includes every row, so this also counts updates outside the viewport.
  printList()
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

it('bounds mounted choices and row renders when opening and choosing among 1,000 labels', () => {
  const rendered = vi.fn()
  const options = Array.from({ length: 1000 }, (_, i) => {
    const option = { id: 'choice-' + i, label: 'Choice ' + i, color: '#555555' }
    return { ...option, renderRow: () => { rendered(); return option } }
  })
  const choose = vi.fn()
  const menu = (selectedIds: string[]) => <I18nProvider><PropertyMenu label="Labels" multiple options={options} selectedIds={selectedIds} onChange={choose}/></I18nProvider>
  const { rerender } = render(menu([]))
  fireEvent.click(screen.getByRole('combobox'))
  const list = screen.getByRole('listbox')
  expect(list.querySelectorAll('[role=option]').length).toBeLessThanOrEqual(32)
  expect(rendered.mock.calls.length).toBeLessThanOrEqual(32)
  rendered.mockClear()
  onTestFinished(() => localStorage.removeItem('flow:label-usage'))
  fireEvent.click(screen.getByText('Choice 0'))
  expect(choose).toHaveBeenCalledExactlyOnceWith('choice-0')
  rerender(menu(['choice-0']))
  expect(screen.getByText('Choice 0').closest('button')).toHaveAttribute('aria-checked', 'true')
  expect(rendered.mock.calls.length).toBeLessThanOrEqual(3)
})

it('opens a distant label group on first use with a teammate’s latest edits and the current action', () => {
  const before = vi.fn(), after = vi.fn()
  const menu = (name: string, onChange: (id: string) => void) => <I18nProvider><PropertyMenu embedded label="Labels" multiple
    options={projects.map((p, i) => ({ ...p, groupId: 'g' + i, groupLabel: 'Group ' + i, label: i === 238 ? name : p.label }))}
    onChange={onChange}/></I18nProvider>
  const { rerender } = render(menu('Old name', before))
  const input = screen.getByRole('textbox')
  fireEvent.keyDown(input, { key: 'End' })
  fireEvent.keyDown(input, { key: 'ArrowUp' })
  rerender(menu('New name', after))
  const group = document.getElementById(input.getAttribute('aria-activedescendant')!)!
  expect(group).toHaveTextContent('Group 238')
  expect(group).toHaveAttribute('aria-posinset', '239')
  expect(group).toHaveAttribute('aria-setsize', '240')
  fireEvent.keyDown(input, { key: 'Enter' })
  onTestFinished(() => localStorage.removeItem('flow:label-usage'))
  fireEvent.click(screen.getByRole('option', { name: 'New name' }))
  expect(before).not.toHaveBeenCalled()
  expect(after).toHaveBeenCalledExactlyOnceWith('p238')
})

it('uses sheet row heights and keeps numbered choices, full search and creation available', () => {
  const media = window.matchMedia
  const phone = vi.spyOn(window, 'matchMedia').mockImplementation(query => ({ ...media(query), matches: query === '(max-width: 767px)' }))
  onTestFinished(() => { phone.mockRestore(); localStorage.removeItem('flow:label-usage') })
  const choose = vi.fn(), create = vi.fn()
  const options = projects.map((row, i) => i === 157 ? { ...row, label: 'Quartz', shortcut: '7' } : row)
  render(<I18nProvider><PropertyMenu label="Labels" multiple options={options} onChange={choose} onCreate={create}/></I18nProvider>)
  fireEvent.click(screen.getByRole('combobox'))
  const list = screen.getByRole('listbox')
  expect(list.closest('.phone-menu-surface')).toBeInTheDocument()
  const gap = list.querySelector<HTMLElement>('[data-skipped]')!
  expect(gap.style.height).toBe(Number(gap.dataset.skipped) * 46 + 'px')
  expect(screen.queryByText('Quartz')).toBeNull()
  const input = screen.getByRole('textbox')
  fireEvent.keyDown(input, { key: '7' })
  expect(choose).toHaveBeenCalledExactlyOnceWith('p157')
  fireEvent.change(input, { target: { value: 'Quartz' } })
  expect(screen.getByText('Quartz').closest('button')).toHaveAttribute('aria-selected', 'true')
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(choose).toHaveBeenCalledTimes(2)
  fireEvent.change(input, { target: { value: 'Unlisted' } })
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(create).toHaveBeenCalledExactlyOnceWith('Unlisted')
})

it('shows a changed name, color and permission when scrolling to a previously hidden row', () => {
  const before = vi.fn(), after = vi.fn()
  const menu = (name: string, disabled: boolean, onChange: (id: string) => void) => <I18nProvider>
    <PropertyMenu embedded label="Labels" multiple onChange={onChange} options={projects.map((row, i) => i === 170
      ? { ...row, label: name, disabled, color: disabled ? '#999999' : '#445566' } : row)}/>
  </I18nProvider>
  const { rerender } = render(menu('Old', false, before))
  expect(screen.queryByText('Old')).toBeNull()
  rerender(menu('Renamed', true, after))
  fireEvent.scroll(screen.getByRole('listbox'), { target: { scrollTop: 165 * 32 } })
  const button = screen.getByText('Renamed').closest('button')!
  expect(button).toBeDisabled()
  const dot = button.querySelector<HTMLElement>('.option-dot')!
  const original = dot.style.background
  rerender(menu('Current', false, after))
  expect(button).toHaveTextContent('Current')
  expect(button).toBeEnabled()
  expect(dot.style.background).not.toBe(original)
  onTestFinished(() => localStorage.removeItem('flow:label-usage'))
  fireEvent.click(button)
  expect(after).toHaveBeenCalledExactlyOnceWith('p170')
  expect(before).not.toHaveBeenCalled()
})

it('counts choices without headings in a long standard menu and prints every section', async () => {
  const options = projects.map((row, index) => ({ ...row, groupLabel: index === 0 ? undefined : index < 120 ? 'First' : 'Second' }))
  render(<I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 320, itemHeight: 32 }}>
    <PropertyMenu embedded label="Cycle" options={options}/>
  </VirtuosoMockContext.Provider></I18nProvider>)
  const first = (await screen.findByText('Project 0')).closest('button')
  expect(first).toHaveAttribute('aria-posinset', '1')
  expect(first).toHaveAttribute('aria-setsize', '240')
  expect(screen.getByText('First')).toBeInTheDocument()
  expect(screen.getByText('Project 1').closest('button')).toHaveAttribute('aria-posinset', '2')
  printList()
  expect(screen.getByRole('listbox').querySelectorAll('button')).toHaveLength(240)
  expect(screen.getByText('Second')).toBeInTheDocument()
})

it.each(['Labels', 'Project', 'Milestone'])('retains a scrolled %s viewport across live length changes in both directions', label => {
  const menu = (count: number) => <I18nProvider><PropertyMenu embedded label={label} multiple={label === 'Labels'}
    kind={label === 'Milestone' ? 'milestone' : undefined} options={projects.slice(0, count)}/></I18nProvider>
  const { rerender } = render(menu(80))
  const list = screen.getByRole('listbox')
  act(() => screen.getByRole('textbox').focus())
  fireEvent.scroll(list, { target: { scrollTop: 1500 } })
  rerender(menu(81))
  expect(screen.getByText('Project 50')).toBeVisible()
  fireEvent.scroll(list, { target: { scrollTop: 500 } })
  rerender(menu(79))
  const row = screen.getByText('Project 17').closest('button')!
  act(() => row.focus())
  fireEvent.scroll(list, { target: { scrollTop: 1700 } })
  rerender(menu(81))
  expect(row).toHaveFocus()
  expect(row.nextElementSibling).toHaveTextContent('Project 18')
  expect(screen.getByText('Project 56')).toBeVisible()
  expect(list.scrollTop).toBe(1700)
})

it('reveals a keyboard target but keeps the offset through hover and a live selection', () => {
  const scroll = vi.spyOn(Element.prototype, 'scrollIntoView')
  onTestFinished(() => { scroll.mockRestore() })
  const menu = (selectedIds: string[]) => <I18nProvider><PropertyMenu embedded label="Labels" multiple selectedIds={selectedIds} options={projects}/></I18nProvider>
  const { rerender } = render(menu([]))
  const input = screen.getByRole('textbox')
  fireEvent.scroll(screen.getByRole('listbox'), { target: { scrollTop: 2750 } })
  scroll.mockClear()
  fireEvent.pointerMove(screen.getByText('Project 90'))
  rerender(menu(['p90']))
  expect(scroll).not.toHaveBeenCalled()
  fireEvent.keyDown(input, { key: 'ArrowDown' })
  expect(scroll).toHaveBeenCalledWith({ block: 'nearest' })
  fireEvent.change(input, { target: { value: 'Project 1' } })
  expect(scroll).toHaveBeenCalledTimes(2)
})

it('restores a moved pointer choice without scrolling before the second pick', () => {
  const choose = vi.fn()
  onTestFinished(() => localStorage.removeItem('flow:label-usage'))
  const menu = (selectedIds: string[]) => <I18nProvider><PropertyMenu embedded label="Labels" multiple selectedIds={selectedIds} options={projects} onChange={choose}/></I18nProvider>
  const { rerender } = render(menu([]))
  fireEvent.scroll(screen.getByRole('listbox'), { target: { scrollTop: 2750 } })
  const first = screen.getByText('Project 90').closest('button')!
  act(() => first.focus())
  const focus = vi.spyOn(HTMLElement.prototype, 'focus')
  onTestFinished(() => { focus.mockRestore() })
  fireEvent.click(first)
  rerender(menu(['p90']))
  expect(focus).toHaveBeenCalledWith({ preventScroll: true })
  expect(screen.getByText('Project 90').closest('button')).toHaveFocus()
  fireEvent.click(screen.getByText('Project 91'))
  expect(choose.mock.calls).toEqual([['p90'], ['p91']])
})

it('highlights the nearest enabled label after deletion and waits for Enter', () => {
  const choose = vi.fn(), create = vi.fn()
  onTestFinished(() => localStorage.removeItem('flow:label-usage'))
  const menu = (count: number) => <I18nProvider><PropertyMenu embedded multiple label="Labels" onChange={choose} onCreate={create}
    options={projects.slice(0, count).map((row, i) => ({ ...row, disabled: i === 158 }))}/></I18nProvider>
  const { rerender } = render(menu(160))
  const input = screen.getByRole('textbox')
  fireEvent.keyDown(input, { key: 'End' })
  rerender(menu(159))
  const current = document.getElementById(input.getAttribute('aria-activedescendant')!)
  expect(current).toHaveTextContent('Project 157')
  expect(current).toHaveAttribute('aria-selected', 'true')
  expect(choose).not.toHaveBeenCalled()
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(choose).toHaveBeenCalledExactlyOnceWith('p157')
  fireEvent.change(input, { target: { value: 'Project 157' } })
  rerender(menu(0))
  expect(input).not.toHaveAttribute('aria-activedescendant')
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(create).not.toHaveBeenCalled()
  fireEvent.change(input, { target: { value: 'New name' } })
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(create).toHaveBeenCalledExactlyOnceWith('New name')
})

it('keeps a repeated Home from scrolling the next hover or anchoring a second selection', () => {
  const scroll = vi.spyOn(Element.prototype, 'scrollIntoView')
  onTestFinished(() => { scroll.mockRestore() })
  const menu = (selectedIds: string[]) => <I18nProvider><PropertyMenu embedded multiple label="Labels" options={projects} selectedIds={selectedIds}/></I18nProvider>
  const { rerender } = render(menu(['p90']))
  const input = screen.getByRole('textbox')
  const list = screen.getByRole('listbox')
  fireEvent.keyDown(input, { key: 'Home' })
  fireEvent.scroll(list, { target: { scrollTop: 2750 } })
  scroll.mockClear()
  fireEvent.keyDown(input, { key: 'Home' })
  expect(scroll).toHaveBeenCalledOnce()
  fireEvent.scroll(list, { target: { scrollTop: 2750 } })
  scroll.mockClear()
  fireEvent.pointerMove(screen.getByText('Project 88'))
  rerender(menu(['p90', 'p88']))
  expect(scroll).not.toHaveBeenCalled()
  expect(list).toHaveStyle({ overflowAnchor: 'none' })
  expect(list.scrollTop).toBe(2750)
})

it.each(['Labels', 'Project', 'Milestone', 'Status'])('numbers %s on first desktop and sheet open', label => {
  const media = window.matchMedia
  const size = label === 'Status' ? 61 : 81
  for (const phone of [false, true]) {
    const match = vi.spyOn(window, 'matchMedia').mockImplementation(q => ({ ...media(q), matches: phone && q === '(max-width: 767px)' }))
    try {
      const view = render(<VirtuosoMockContext.Provider value={{ viewportHeight: 320, itemHeight: 32 }}>
        <I18nProvider><PropertyMenu label={label} multiple={label === 'Labels'} kind={label === 'Milestone' ? 'milestone' : undefined}
          options={projects.slice(0, size)} onCreate={vi.fn()}/></I18nProvider>
      </VirtuosoMockContext.Provider>)
      fireEvent.click(screen.getByRole('combobox'))
      const rows = screen.getByRole('listbox').querySelectorAll('[role=option]')
      const total = size + Number(label === 'Project')
      expect(rows[0]).toHaveAttribute('aria-posinset', '1')
      for (const row of rows) expect(row).toHaveAttribute('aria-setsize', String(total))
      if (label !== 'Status') expect(rows[rows.length - 1]).toHaveAttribute('aria-posinset', String(total))
      view.unmount()
    } finally { match.mockRestore() }
  }
})

it.each(['Labels', 'Milestone', 'Status'])('counts the %s create row after a broad search', label => {
  const onCreate = vi.fn()
  render(<VirtuosoMockContext.Provider value={{ viewportHeight: 3600, itemHeight: 32 }}>
    <I18nProvider><PropertyMenu label={label} multiple={label === 'Labels'} kind={label === 'Milestone' ? 'milestone' : undefined}
      options={projects.slice(0, 81)} createOptionLabel={name => 'Create ' + name} onCreate={onCreate}/></I18nProvider>
  </VirtuosoMockContext.Provider>)
  fireEvent.click(screen.getByRole('combobox'))
  fireEvent.change(screen.getByRole('textbox'), { target: { value: 'Project' } })
  const list = screen.getByRole('listbox')
  expect(list.querySelector('[role=option]')).toHaveAttribute('aria-setsize', '82')
  const create = list.querySelector('.property-command-create')
  expect(create).toHaveAttribute('aria-posinset', '82')
  expect(create).toHaveAttribute('aria-setsize', '82')
})

it('returns to search without scrolling when the focused label disappears', () => {
  const menu = (count: number) => <I18nProvider><PropertyMenu label="Labels" multiple options={projects.slice(0, count)}/></I18nProvider>
  const view = render(menu(81))
  fireEvent.click(screen.getByRole('combobox'))
  const input = screen.getByRole('textbox')
  const row = screen.getByText('Project 80').closest('button')!
  act(() => row.focus())
  const focus = vi.spyOn(input, 'focus')
  view.rerender(menu(80))
  expect(input).toHaveFocus()
  expect(focus).toHaveBeenCalledWith({ preventScroll: true })
  expect(document.getElementById(input.getAttribute('aria-activedescendant')!)).toHaveTextContent('Project 79')
})

it.each(['edit', 'button'])('waits for a new milestone choice after the focused match disappears (%s)', async action => {
  const user = userEvent.setup()
  const create = vi.fn()
  const milestones = [{ id: '', label: 'No milestone' }, { id: 'launch', label: 'Launch' }]
  const menu = (count: number) => <I18nProvider><PropertyMenu label="Milestone" kind="milestone"
    options={milestones.slice(0, count)} onCreate={create}/></I18nProvider>
  const view = render(menu(2))
  await user.click(screen.getByRole('combobox'))
  const input = screen.getByRole('textbox')
  await user.type(input, 'Launch')
  await user.tab()
  expect(screen.getByRole('option', { name: 'Launch' })).toHaveFocus()
  view.rerender(menu(1))
  expect(input).toHaveFocus()
  await user.keyboard('{Enter}')
  expect(create).not.toHaveBeenCalled()
  if (action === 'edit') await user.keyboard(' 2')
  else {
    await user.tab()
    expect(screen.getByRole('option', { name: 'Create new milestone…' })).toHaveFocus()
  }
  await user.keyboard('{Enter}')
  expect(create).toHaveBeenCalledExactlyOnceWith(action === 'edit' ? 'Launch 2' : 'Launch')
})
