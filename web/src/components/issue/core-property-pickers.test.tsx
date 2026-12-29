import { fireEvent, render, screen, within } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'

import { StatusPicker, PersonHoverPreview, type PersonPickerOption } from './core-property-pickers'

const person = (overrides: Partial<PersonPickerOption> = {}): PersonPickerOption => ({
  id: 'user-1',
  label: 'Zheng Liu',
  name: 'zheng.liu',
  email: 'zheng@example.com',
  active: true,
  ...overrides,
})

function renderPreview(overrides: Partial<PersonPickerOption> = {}) {
  return render(
    <I18nProvider>
      <PersonHoverPreview person={person(overrides)} workspaceName="Workspace" />
    </I18nProvider>,
  )
}

describe('PersonHoverPreview presence status', () => {
  it('does not infer online from an active account', () => {
    renderPreview({ active: true })

    expect(screen.queryByText('Offline')).not.toBeInTheDocument()
    expect(screen.queryByText('Online')).not.toBeInTheDocument()
    expect(screen.queryByText('local time')).not.toBeInTheDocument()
    expect(screen.queryByText('No project')).not.toBeInTheDocument()
  })

  it('shows online only when the picker option carries explicit presence', () => {
    renderPreview({ active: true, online: true })

    const details = screen.getByText('Online').closest('.assignee-hover-preview__details') as HTMLElement | null
    expect(details).not.toBeNull()
    expect(within(details!).getByText('Online')).toBeVisible()
    expect(within(details!).queryByText('Offline')).not.toBeInTheDocument()
  })

  it('shows inactive account status instead of stale presence', () => {
    renderPreview({ active: false, online: true })

    expect(screen.getByText('Inactive')).toBeVisible()
    expect(screen.queryByText('Online')).not.toBeInTheDocument()
  })

  it('gives pending invitations precedence over stale presence', () => {
    renderPreview({ active: true, online: true, invited: true, end: 'Invited' })

    const details = screen.getByText('Invited').closest('.assignee-hover-preview__details') as HTMLElement | null
    expect(details).not.toBeNull()
    expect(within(details!).getByText('Invited')).toBeVisible()
    expect(within(details!).getByText('Invitation pending')).toBeVisible()
    expect(within(details!).queryByText('Online')).not.toBeInTheDocument()
    expect(within(details!).queryByText('Offline')).not.toBeInTheDocument()
  })
})

it('keeps custom status names in the issue property picker', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const state = { id: 'custom', name: 'Review', type: 'started', position: 0, color: '#888' } as const
  render(<I18nProvider><StatusPicker value={state} states={[state]} onChange={vi.fn()}/></I18nProvider>)
  const trigger = screen.getByRole('combobox')
  expect.soft(trigger).toHaveTextContent('Review')
  expect(trigger).toHaveAccessibleName('更改状态。当前状态为Review')
})

it('localizes built-in issue choices with both search names', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const state = { id: 'todo', name: 'Todo', type: 'unstarted', position: 0, color: '#888' } as const
  render(<I18nProvider><StatusPicker value={state} states={[state]} onChange={vi.fn()}/></I18nProvider>)
  fireEvent.click(screen.getByRole('combobox'))
  for (const value of ['待办', 'Todo']) {
    fireEvent.change(document.querySelector('input')!, { target: { value } })
    expect(screen.queryByRole('option', { name: /待办/ })).toBeInTheDocument()
  }
})
