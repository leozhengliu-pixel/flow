import * as Tooltip from '@radix-ui/react-tooltip'
import { act, fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { teammate } from '@/test/fixtures'
import { PeopleProvider } from './people-provider'
import { PersonHover } from './person-info'

vi.mock('@radix-ui/react-tooltip', async original => {
  const tooltip = await original<typeof Tooltip>()
  return { ...tooltip, Root: vi.fn(tooltip.Root) }
})

beforeEach(() => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.clearAllMocks()
})
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals() })

it('builds no tooltip trees for untouched people while typing', () => {
  const options = (query: string) => <I18nProvider>{Array.from({ length: 20 }, (_, id) =>
    <PersonHover key={id} person={teammate}><button>{query} {id}</button></PersonHover>)}</I18nProvider>
  const { rerender } = render(options(''))
  for (const letter of 'Viewer') rerender(options(letter))
  expect(Tooltip.Root).not.toHaveBeenCalled()
})

it('keeps the focused trigger and uses the renamed person on first keyboard use', async () => {
  const choose = vi.fn()
  const view = (displayName: string) => <I18nProvider><PeopleProvider users={[{ ...teammate, displayName }]}>
    <PersonHover userId={teammate.id}><button aria-label="Choose member" onClick={choose}>{displayName}</button></PersonHover>
  </PeopleProvider></I18nProvider>
  const { rerender } = render(view('Original'))
  const button = screen.getByRole('button', { name: 'Choose member' })
  rerender(view('Renamed'))
  const user = userEvent.setup()
  await user.tab()
  expect(await screen.findByRole('tooltip')).toHaveTextContent('Renamed')
  expect(button).toHaveFocus()
  expect(button).toHaveAccessibleName('Choose member')
  await user.keyboard('{Enter}')
  expect(choose).toHaveBeenCalledOnce()
  expect(screen.queryByRole('tooltip')).toBeNull()
})

it.each([false, true])('ignores touch and delays a single pointer move (Strict Mode %s)', reactStrictMode => {
  vi.useFakeTimers()
  const choose = vi.fn()
  render(<I18nProvider><PersonHover person={teammate}><button onClick={choose}>Member</button></PersonHover></I18nProvider>, { reactStrictMode })
  const button = screen.getByRole('button')
  fireEvent.pointerMove(button, { pointerType: 'touch' })
  fireEvent.pointerDown(button, { pointerType: 'touch' })
  fireEvent.focus(button)
  fireEvent.pointerUp(button, { pointerType: 'touch' })
  expect(Tooltip.Root).not.toHaveBeenCalled()
  fireEvent.pointerMove(button, { pointerType: 'mouse' })
  act(() => vi.advanceTimersByTime(349))
  expect(screen.queryByRole('tooltip')).toBeNull()
  act(() => vi.advanceTimersByTime(1))
  expect(screen.getByRole('tooltip')).toHaveTextContent(teammate.displayName)
  expect(button).toHaveAttribute('aria-describedby', screen.getByRole('tooltip').id)
  fireEvent.click(button)
  expect(choose).toHaveBeenCalledOnce()
  expect(screen.queryByRole('tooltip')).toBeNull()
})

it.each(['cancel', 'blur'])('restores a warm preview after touch %s and accepts Enter', async end => {
  const choose = vi.fn()
  render(<I18nProvider><PersonHover person={teammate}><button onClick={choose}>Member</button></PersonHover></I18nProvider>)
  const button = screen.getByRole('button')
  const user = userEvent.setup()
  await user.tab()
  expect(screen.getByRole('tooltip')).toBeVisible()
  await user.tab()
  fireEvent.pointerDown(button, { pointerType: 'touch' })
  if (end === 'cancel') fireEvent.pointerCancel(button, { pointerType: 'touch' })
  else fireEvent(window, new Event('blur'))
  await user.tab()
  expect(button).toHaveFocus()
  expect(screen.queryByRole('tooltip')).toHaveTextContent(teammate.displayName)
  await user.keyboard('{Enter}')
  expect(choose).toHaveBeenCalledOnce()
  expect(screen.queryByRole('tooltip')).toBeNull()
})

it('discards the first pending profile when focus moves in the same turn', () => {
  render(<I18nProvider>
    <PersonHover person={teammate}><button>Member</button></PersonHover>
    <button>Next</button>
  </I18nProvider>, { reactStrictMode: true })
  const button = screen.getByText('Member'), next = screen.getByText('Next')
  act(() => { button.focus(); next.focus() })
  expect(next).toHaveFocus()
  expect(button).not.toHaveAttribute('aria-describedby')
  expect(screen.queryByRole('tooltip')).toBeNull()
})

it('keeps a released touch from opening a profile between focus and click', () => {
  render(<I18nProvider><PersonHover person={teammate}><button>Member</button></PersonHover></I18nProvider>)
  const button = screen.getByRole('button')
  fireEvent.pointerDown(button, { pointerType: 'touch' })
  fireEvent.pointerUp(button, { pointerType: 'touch' })
  act(() => button.focus())
  expect(screen.queryByRole('tooltip')).toBeNull()
})
