import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import * as Popover from '@radix-ui/react-popover'
import * as Tooltip from '@radix-ui/react-tooltip'
import { beforeEach, expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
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
function setup() {
  render(<I18nProvider>{picker()}</I18nProvider>)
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

it('starts the first tooltip delay on entry even without a subsequent move', () => {
  vi.useFakeTimers()
  onTestFinished(() => { vi.useRealTimers() })
  const button = setup()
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
