import { fireEvent, render, screen } from '@testing-library/react'
import { expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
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
