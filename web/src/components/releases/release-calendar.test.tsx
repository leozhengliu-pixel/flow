import { fireEvent, render, screen } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { ReleaseDateMenu } from './release-date-menu'

afterEach(() => { vi.useRealTimers() })

it('keeps a typed release date in the current year late on the autumn clock change', () => {
  vi.setSystemTime(new Date(2026, 10, 1, 23, 30))
  const change = vi.fn()
  render(<I18nProvider><ReleaseDateMenu open trigger={<button>Pick</button>} onChange={change}/></I18nProvider>)
  const input = screen.getByPlaceholderText('Try: 24h, 7 days, Feb 9')
  fireEvent.change(input, { target: { value: 'Nov 1' } })
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(change).toHaveBeenCalledWith('2026-11-01')
})

it('keeps an out-of-range typed duration out of the release suggestions', () => {
  const change = vi.fn()
  render(<I18nProvider><ReleaseDateMenu open trigger={<button>Pick</button>} onChange={change}/></I18nProvider>)
  const input = screen.getByPlaceholderText('Try: 24h, 7 days, Feb 9')
  fireEvent.change(input, { target: { value: '999999999 days' } })
  expect(screen.getByText('No results')).toBeVisible()
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(change).not.toHaveBeenCalled()
})
