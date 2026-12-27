import { fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, onTestFinished, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import * as sections from '@/lib/group-options'
import { PropertyMenu } from './property-menu'

it('keeps all projects mounted and reuses sections and unchanged rows on keyboard and pointer moves', async () => {
  const partition = vi.spyOn(sections, 'projectOptionSections')
  onTestFinished(() => { partition.mockRestore() })
  const rendered: string[] = []
  const options = [{ id: '', label: 'No project', get icon() { rendered.push(''); return null } }, ...Array.from({ length: 2500 }, (_, i) => ({
    id: `p${i}`, label: `Project ${i}`, get icon() { rendered.push(this.id); return null },
  }))]
  const change = vi.fn()
  const create = vi.fn()
  const user = userEvent.setup()
  render(<I18nProvider><PropertyMenu embedded label="Project" teamName="Test" selectedId="p42" options={options} onChange={change} onCreate={create}/></I18nProvider>)
  const list = screen.getByRole('listbox', { name: 'Project' })
  const input = screen.getByRole('textbox')
  const mounted = () => list.querySelectorAll('[role=option]')
  const rows = mounted()
  expect.soft(rows.length).toBe(2502)
  expect.soft(list.textContent).toContain('Project 1000')
  expect(partition).toHaveBeenCalledOnce()
  const checkMove = (from: string, to: string, move: () => void) => {
    partition.mockClear()
    rendered.length = 0
    move()
    expect(partition).not.toHaveBeenCalled()
    expect(rendered.sort()).toEqual([from, to].sort())
  }
  checkMove('p42', 'p43', () => fireEvent.keyDown(input, { key: 'ArrowDown' }))
  expect(document.getElementById(input.getAttribute('aria-activedescendant')!)).toHaveTextContent('Project 43')
  checkMove('p43', 'p0', () => fireEvent.pointerMove(rows[2], { pointerType: 'mouse' }))
  expect(document.getElementById(input.getAttribute('aria-activedescendant')!)).toHaveTextContent(/^Project 0$/)
  expect(Array.from(mounted()).slice(0, 3).map(row => row.textContent)).toEqual(['No project', 'Project 42', 'Project 0'])
  expect(screen.getByText('Projects in Test team')).toBeInTheDocument()
  fireEvent.keyDown(input, { key: 'End' })
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(change).toHaveBeenCalledWith('p2499')
  fireEvent.scroll(list, { target: { scrollTop: 32000 } })
  expect(screen.getByText('Project 1000')).toBeInTheDocument()
  expect(mounted().length).toBe(2502)
  await user.click(input)
  await user.tab()
  expect(screen.getByText('No project').closest('button')).toHaveFocus()
  await user.tab()
  expect(screen.getByText('Project 42').closest('button')).toHaveFocus()
  await user.tab()
  expect(screen.getByText('Project 0').closest('button')).toHaveFocus()
  await user.tab()
  expect(screen.getByText('Project 1').closest('button')).toHaveFocus()
  await user.tab({ shift: true })
  expect(screen.getByText('Project 0').closest('button')).toHaveFocus()
  await user.click(input)
  fireEvent.change(input, { target: { value: 'Project 1234' } })
  expect(screen.getByText('Project 1234')).toBeInTheDocument()
  await user.click(screen.getByRole('option', { name: 'Create new project…' }))
  expect(create).toHaveBeenCalledWith('')
})

it('keeps the focused project and uses the current selection callback across live project updates', async () => {
  const options = Array.from({ length: 61 }, (_, i) => ({ id: `p${i}`, label: `Project ${i}` }))
  const change = vi.fn()
  const initial = options.slice(0, 60)
  const menu = (projects: typeof options, onChange: (id: string) => void) => <I18nProvider><PropertyMenu embedded label="Project" selectedId="" options={projects} onChange={onChange}/></I18nProvider>
  const user = userEvent.setup()
  const { rerender } = render(menu(initial, vi.fn()))
  await user.click(screen.getByRole('textbox'))
  await user.tab()
  const first = screen.getByText('Project 0').closest('button')!
  expect(first).toHaveFocus()
  rerender(menu(options, vi.fn()))
  expect(first).toHaveFocus()
  rerender(menu(initial, vi.fn()))
  expect(first).toHaveFocus()
  rerender(menu(initial, change))
  expect(first).toHaveFocus()
  await user.click(first)
  expect(change).toHaveBeenCalledWith('p0')
})
