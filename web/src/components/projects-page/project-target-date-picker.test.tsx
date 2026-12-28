import userEvent from '@testing-library/user-event'
import { controlAnimationFrames } from '@/test/animation-frames'
import { fireEvent, render, screen, within } from '@testing-library/react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { setRuntimePreferences } from '@/lib/runtime-preferences'
import { ProjectDatePicker } from './project-target-date-picker'

beforeEach(() => localStorage.setItem('flow:locale', 'en-US'))
afterEach(() => { vi.useRealTimers(); setRuntimePreferences({}) })

function renderPicker(value?: string, onChange = vi.fn()) {
  render(<I18nProvider><ProjectDatePicker label="Target date" onChange={onChange} value={value}><span>Target</span></ProjectDatePicker></I18nProvider>)
  fireEvent.click(screen.getByRole('button', { name: /Change project target date/ }))
  return onChange
}

it('keeps the month scroll position until the saved target changes', () => {
  vi.useFakeTimers({ toFake: ['Date'] })
  vi.setSystemTime(new Date(2026, 11, 1))
  const picker = (value: string) => <I18nProvider><ProjectDatePicker label="Target date" resolution="month" onChange={vi.fn()} value={value}>Target</ProjectDatePicker></I18nProvider>
  const { rerender } = render(picker('2027-03-31'))
  fireEvent.click(screen.getByRole('button', { name: /Change project target date/ }))
  const selected = () => screen.getByRole('dialog').querySelector('[data-selected="true"]')!
  expect(selected()).toHaveTextContent('Mar')
  const scroller = selected().closest('section')!.parentElement!
  Object.defineProperty(scroller, 'clientHeight', { value: 100 })
  scroller.scrollTop = 35
  rerender(picker('2027-03-31'))
  expect(scroller.scrollTop).toBe(35)
  rerender(picker('2027-04-30'))
  expect(selected()).toHaveTextContent('Apr')
  expect(scroller.scrollTop).toBe(0)
})

it('keeps a newer focus choice when date precision changes', () => {
  const nextFrame = controlAnimationFrames()
  renderPicker()
  const day = screen.getByRole('tab', { name: 'Day' })
  day.focus()
  fireEvent.keyDown(day, { key: 'ArrowRight' })
  nextFrame()
  const month = screen.getByRole('tab', { name: 'Month' })
  expect(month).toHaveFocus()
  fireEvent.keyDown(month, { key: 'ArrowRight' })
  const field = screen.getByRole('textbox')
  field.focus()
  nextFrame()
  expect(field).toHaveFocus()
  expect(screen.getByRole('tab', { name: 'Quarter' })).toHaveAttribute('aria-selected', 'true')
})

it('shows the selected day as MM/DD/YYYY and parses typed US dates', () => {
  const onChange = renderPicker('2026-09-28')
  const input = screen.getByRole('textbox')
  expect(input).toHaveValue('09/28/2026')
  fireEvent.change(input, { target: { value: '10/05/2026' } })
  fireEvent.keyDown(input, { key: 'Enter' })
  return vi.waitFor(() => expect(onChange).toHaveBeenCalledWith('2026-10-05', undefined))
})

it('clears a set date from the input clear button', () => {
  const onChange = renderPicker('2026-09-28')
  fireEvent.click(screen.getByRole('button', { name: 'Clear date' }))
  expect(onChange).toHaveBeenCalledWith('')
})

it('hides the clear button while no date is set', () => {
  renderPicker()
  expect(screen.queryByRole('button', { name: 'Clear date' })).not.toBeInTheDocument()
})

it('shades weekend columns, rings today, and keeps the first-day preference', () => {
  vi.useFakeTimers({ toFake: ['Date'] })
  vi.setSystemTime(new Date(2026, 8, 27, 12))
  setRuntimePreferences({ firstDay: 'Sunday' })
  renderPicker('2026-09-28')
  const grid = screen.getByRole('grid')
  const cells = within(grid).getAllByRole('gridcell')
  expect(cells[0]).toHaveTextContent('30')
  expect(cells[0]).toHaveAttribute('data-weekend', 'true')
  expect(cells[1]).not.toHaveAttribute('data-weekend')
  expect(cells[6]).toHaveAttribute('data-weekend', 'true')
  expect(grid.querySelectorAll('[aria-hidden=true]')).toHaveLength(2)
  const today = cells.filter(cell => cell.getAttribute('data-today') === 'true')
  expect(today).toHaveLength(1)
  expect(today[0]).toHaveTextContent('27')
})

it('starts the week on Monday when that is the preference', () => {
  setRuntimePreferences({ firstDay: 'Monday' })
  renderPicker('2026-09-28')
  const cells = within(screen.getByRole('grid')).getAllByRole('gridcell')
  expect(cells[0]).not.toHaveAttribute('data-weekend')
  expect(cells[5]).toHaveAttribute('data-weekend', 'true')
  expect(cells[6]).toHaveAttribute('data-weekend', 'true')
})

it('uses the reference app English placeholder', () => {
  renderPicker()
  expect(screen.getByRole('textbox')).toHaveAttribute('placeholder', 'Try: May 2027, Q4, 05/20/2027')
})

it('starts the week on Sunday for English when no first day is chosen', () => {
  renderPicker('2026-09-28')
  const cells = within(screen.getByRole('grid')).getAllByRole('gridcell')
  expect(cells[0]).toHaveTextContent('30')
  expect(cells[0]).toHaveAttribute('data-weekend', 'true')
})

it('starts the week on Monday for zh-CN when no first day is chosen, and keeps the zh placeholder', () => {
  localStorage.setItem('flow:locale', 'zh-CN')
  render(<I18nProvider><ProjectDatePicker label="Target date" onChange={vi.fn()} value="2026-09-28"><span>Target</span></ProjectDatePicker></I18nProvider>)
  fireEvent.click(screen.getByRole('button'))
  expect(screen.getByRole('textbox')).toHaveAttribute('placeholder', '例如：2027/05/20、2027 年第 4 季度')
  const cells = within(screen.getByRole('grid')).getAllByRole('gridcell')
  expect(cells[0]).toHaveTextContent('31')
  expect(cells[0]).not.toHaveAttribute('data-weekend')
})

it('opens the compact target date combobox with ArrowDown', () => {
  render(<I18nProvider><ProjectDatePicker compactPeriods defaultMode="quarter" triggerRole="combobox"
    label="Target date" onChange={vi.fn()}>Target</ProjectDatePicker></I18nProvider>)
  const trigger = screen.getByRole('combobox')
  trigger.focus()
  fireEvent.keyDown(trigger, { key: 'ArrowDown' })
  expect(trigger).toHaveAttribute('aria-expanded', 'true')
  expect(screen.getByRole('dialog')).toBeVisible()
})

it('returns focus to the compact date trigger on Escape after a first keyboard opening', async () => {
  const onChange = vi.fn()
  render(<I18nProvider><ProjectDatePicker compactPeriods defaultMode="quarter" label="Target date"
    onChange={onChange}>Target</ProjectDatePicker></I18nProvider>, { reactStrictMode: true })
  const user = userEvent.setup()
  const trigger = screen.getByRole('button')
  await user.tab()
  expect(trigger).toHaveFocus()
  await user.keyboard('{Enter}')
  expect(screen.getByRole('textbox')).toHaveFocus()
  await user.keyboard('{Escape}')
  expect(screen.queryByRole('dialog')).toBeNull()
  expect(onChange).not.toHaveBeenCalled()
  await vi.waitFor(() => expect(trigger).toHaveFocus())
})
