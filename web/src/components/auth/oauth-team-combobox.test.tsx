import { fireEvent, render, screen } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap } from '@/test/fixtures'
import { TeamCombobox } from './oauth-team-combobox'

it('keeps team chips and the open list during composition', () => {
  const onChange = vi.fn()
  const [team] = makeBootstrap().teams
  const teams = [team, { ...team, id: 'second', name: '東京' }]
  render(<I18nProvider><TeamCombobox teams={teams} value={[team.id]} onChange={onChange} t={text => text}/></I18nProvider>)
  const input = screen.getByRole('combobox')
  fireEvent.focus(input)
  fireEvent.keyDown(input, { key: 'Backspace', isComposing: true })
  fireEvent.change(input, { target: { value: '東' } })
  fireEvent.keyDown(input, { key: 'Enter', keyCode: 229, isComposing: true })
  expect(onChange).not.toHaveBeenCalled()
  fireEvent.keyDown(input, { key: 'Escape', isComposing: true })
  expect(input).toHaveValue('東')
  expect(screen.getByRole('listbox')).toBeVisible()
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(onChange).toHaveBeenCalledExactlyOnceWith([team.id, 'second'])
})
