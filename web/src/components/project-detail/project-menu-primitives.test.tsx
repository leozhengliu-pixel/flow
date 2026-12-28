import { fireEvent, render, screen } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { ProjectMenuSearch } from './project-menu-primitives'

it('keeps project actions pending during composition', () => {
  const choose = vi.fn()
  render(<I18nProvider><div role="menu">
    <ProjectMenuSearch query="项目" label="Filter" onChange={vi.fn()}/>
    <button role="menuitem" onClick={choose}>项目</button>
  </div></I18nProvider>)
  const input = screen.getByRole('textbox')
  fireEvent.keyDown(input, { key: 'Enter', keyCode: 229, isComposing: true })
  expect(choose).not.toHaveBeenCalled()
  fireEvent.keyDown(input, { key: 'ArrowDown', isComposing: true })
  expect(input).toHaveFocus()
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(choose).toHaveBeenCalledOnce()
})
