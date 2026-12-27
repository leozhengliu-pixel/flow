import { fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { PropertyMenu } from './property-menu'

it('bounds mounted projects and row renders on ArrowDown while retaining the active option', async () => {
  let renders = 0
  const options = [{ id: '', label: 'No project' }, ...Array.from({ length: 2500 }, (_, i) => ({
    id: `p${i}`, label: `Project ${i}`, get icon() { renders++; return null },
  }))]
  const change = vi.fn()
  const create = vi.fn()
  const user = userEvent.setup()
  render(<I18nProvider><PropertyMenu embedded label="Project" teamName="Test" selectedId="p42" options={options} onChange={change} onCreate={create}/></I18nProvider>)
  const list = screen.getByRole('listbox', { name: 'Project' })
  const input = screen.getByRole('textbox')
  const mounted = () => list.querySelectorAll('[role=option]')
  const count = mounted().length
  renders = 0
  fireEvent.keyDown(input, { key: 'ArrowDown' })
  expect.soft(count).toBeLessThanOrEqual(32)
  expect.soft(renders).toBeLessThanOrEqual(32)
  expect(document.getElementById(input.getAttribute('aria-activedescendant')!)).toHaveTextContent('Project 43')
  expect(Array.from(mounted()).slice(0, 3).map(row => row.textContent)).toEqual(['No project', 'Project 42', 'Project 0'])
  expect(screen.getByText('Projects in Test team')).toBeInTheDocument()
  fireEvent.keyDown(input, { key: 'End' })
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(change).toHaveBeenCalledWith('p2499')
  fireEvent.scroll(list, { target: { scrollTop: 32000 } })
  expect(screen.getByText('Project 1000')).toBeInTheDocument()
  expect(mounted().length).toBeLessThanOrEqual(32)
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
