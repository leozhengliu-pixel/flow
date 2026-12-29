import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import * as Popover from '@radix-ui/react-popover'
import * as Tooltip from '@radix-ui/react-tooltip'
import { beforeEach, expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { TooltipProvider } from '@/components/ui/tooltip'
import { PropertyMenu } from './property-menu'

vi.mock('@radix-ui/react-popover', async original => {
  const actual = await original<typeof import('@radix-ui/react-popover')>()
  return { ...actual, Root: vi.fn(actual.Root) }
})
vi.mock('@radix-ui/react-tooltip', async original => {
  const actual = await original<typeof import('@radix-ui/react-tooltip')>()
  return { ...actual, Provider: vi.fn(actual.Provider), Root: vi.fn(actual.Root) }
})

beforeEach(() => { vi.clearAllMocks() })
const options = () => [{ id: '1', label: 'High' }]
const picker = (open?: boolean) => <PropertyMenu label="Priority" tooltip="Set priority" options={options} open={open}/>
function setup(reactStrictMode = false) {
  render(<I18nProvider>{picker()}</I18nProvider>, { reactStrictMode })
  return screen.getByRole('combobox')
}

it('renders no closed picker or tooltip roots and activates only the requested control', () => {
  render(<I18nProvider>{picker()}{picker()}</I18nProvider>)
  const [first, second] = screen.getAllByRole('combobox')
  const markup = first.outerHTML
  expect(Popover.Root).toHaveBeenCalledTimes(0)
  expect(Tooltip.Root).toHaveBeenCalledTimes(0)
  fireEvent.pointerEnter(first)
  expect(Popover.Root).toHaveBeenCalledTimes(1)
  expect(Tooltip.Provider).toHaveBeenCalledTimes(1)
  // The tooltip renders again when its trigger ref attaches. Both renders belong to one picker.
  expect(new Set(vi.mocked(Tooltip.Root).mock.calls.map(([props]) => props.onOpenChange)).size).toBe(1)
  expect(first.outerHTML).toBe(markup)
  expect(second.outerHTML).toBe(markup)
})

it.each(['click', 'touch', 'pen', 'Enter', 'Space'])('opens on the first %s and returns focus to the original button', async input => {
  const button = setup()
  if (input === 'Enter' || input === 'Space') {
    act(() => button.focus())
    expect(button).toHaveFocus()
    await userEvent.keyboard(input === 'Enter' ? '{Enter}' : ' ')
  } else {
    if (input !== 'click') {
      fireEvent.pointerDown(button, { pointerType: input })
      fireEvent.pointerUp(button, { pointerType: input })
    }
    fireEvent.click(button)
  }
  const dialog = screen.getByRole('dialog')
  expect(button).toHaveAttribute('aria-controls', dialog.id)
  expect(button).toHaveAttribute('data-state', 'open')
  await waitFor(() => expect(screen.getByRole('textbox')).toHaveFocus())
  await userEvent.keyboard('{Escape}')
  await waitFor(() => expect(button).toHaveFocus())
  expect(button).toHaveAttribute('aria-expanded', 'false')
  expect(button).not.toHaveAttribute('aria-controls')
})

it.each([false, true])('starts the first tooltip delay on entry even without a subsequent move (Strict Mode %s)', strict => {
  vi.useFakeTimers()
  onTestFinished(() => { vi.useRealTimers() })
  const button = setup(strict)
  fireEvent.pointerEnter(button, { pointerType: 'mouse' })
  act(() => vi.advanceTimersByTime(449))
  expect(screen.queryByRole('tooltip')).toBeNull()
  act(() => vi.advanceTimersByTime(1))
  expect(button).toHaveAttribute('aria-describedby', screen.getByRole('tooltip').id)
})

it('opens on an external command before any pointer or focus event', () => {
  const { rerender } = render(<I18nProvider>{picker(false)}</I18nProvider>)
  const button = screen.getByRole('combobox')
  rerender(<I18nProvider>{picker(true)}</I18nProvider>)
  expect(button).toHaveAttribute('aria-controls', screen.getByRole('dialog').id)
})

it('shares the 400 ms skip with a newly entered neighbour and dismisses on scroll and press', () => {
  vi.useFakeTimers()
  onTestFinished(() => { vi.useRealTimers() })
  render(<I18nProvider><TooltipProvider>{picker()}{picker()}{picker()}</TooltipProvider></I18nProvider>)
  const [first, second, third] = screen.getAllByRole('combobox')
  fireEvent.pointerEnter(first)
  act(() => vi.advanceTimersByTime(450))
  expect(first).toHaveAttribute('aria-describedby', screen.getByRole('tooltip').id)
  fireEvent.scroll(document)
  expect(screen.queryByRole('tooltip')).toBeNull()
  act(() => vi.advanceTimersByTime(399))
  fireEvent.pointerEnter(second)
  expect(second).toHaveAttribute('aria-describedby', screen.getByRole('tooltip').id)
  fireEvent.pointerDown(second)
  fireEvent.pointerUp(second)
  expect(screen.queryByRole('tooltip')).toBeNull()
  act(() => vi.advanceTimersByTime(400))
  fireEvent.pointerEnter(third)
  act(() => vi.advanceTimersByTime(449))
  expect(screen.queryByRole('tooltip')).toBeNull()
  act(() => vi.advanceTimersByTime(1))
  expect(third).toHaveAttribute('aria-describedby', screen.getByRole('tooltip').id)
})

it('keeps only the current tooltip when focus moves twice before binding', () => {
  render(<I18nProvider>{picker()}{picker()}</I18nProvider>)
  const [first, second] = screen.getAllByRole('combobox')
  act(() => { first.focus(); second.focus() })
  expect(first).not.toHaveAttribute('aria-describedby')
  expect(second).toHaveAttribute('aria-describedby', screen.getByRole('tooltip').id)
})

it('updates a bound button and drops its dialog and id when removed', async () => {
  const change = vi.fn()
  const menu = (value: string, disabled = false) => <I18nProvider>{value &&
    <PropertyMenu label="Priority" value={value} disabled={disabled} options={options}
      trigger={<span style={{ color: disabled ? 'red' : 'blue' }}>{value}</span>} onChange={change}/>}
  </I18nProvider>
  const view = render(menu('High'))
  const button = screen.getByRole('combobox')
  fireEvent.pointerEnter(button)
  view.rerender(menu('Low', true))
  expect(button).toBeDisabled()
  expect(button).toHaveAccessibleName(/Low/)
  expect(button.firstElementChild).toHaveStyle({ color: 'rgb(255, 0, 0)' })
  button.click()
  expect(screen.queryByRole('dialog')).toBeNull()
  view.rerender(menu('Low'))
  fireEvent.click(button)
  const id = screen.getByRole('dialog').id
  expect(button).toHaveAttribute('aria-controls', id)
  view.rerender(menu(''))
  expect(document.getElementById(id)).toBeNull()
  view.rerender(menu('High'))
  const next = screen.getByRole('combobox')
  expect(next).not.toBe(button)
  expect(next).not.toHaveAttribute('aria-controls')
  fireEvent.click(next)
  expect(screen.getByRole('dialog').id).not.toBe(id)
  expect(next).toHaveAttribute('aria-controls', screen.getByRole('dialog').id)
  await userEvent.click(screen.getByRole('option'))
  expect(change).toHaveBeenCalledWith('1')
})

it('mounts the label picker already open on first keyboard activation', async () => {
  render(<I18nProvider><PropertyMenu kind="labels" label="Labels" options={options} trigger="High"/></I18nProvider>)
  await userEvent.tab()
  await userEvent.keyboard('{Enter}')
  expect(screen.getByRole('dialog')).toBeVisible()
  expect(vi.mocked(Popover.Root).mock.calls[0][0].open).toBe(true)
})
