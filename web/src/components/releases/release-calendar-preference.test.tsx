import { act, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { setRuntimePreferences } from '@/lib/runtime-preferences'
import { ReleaseCalendar } from './release-date-menu'

it('uses the chosen first weekday for the release date grid', async () => {
  const save = vi.fn()
  setRuntimePreferences({ firstDay: 'Wednesday' })
  try {
    render(<I18nProvider><ReleaseCalendar value="2026-10-22" onSave={save} onCancel={vi.fn()}/></I18nProvider>)
    const days = screen.getAllByRole('button', { name: /2026$/ })
    expect(days[0]).toHaveAccessibleName('September 30, 2026')
    expect(days.at(-1)).toHaveAccessibleName('November 3, 2026')
    await userEvent.click(days[1])
    await userEvent.click(screen.getByRole('button', { name: 'Save target date' }))
    expect(save).toHaveBeenCalledWith('2026-10-01')
  } finally { act(() => setRuntimePreferences({})) }
})
