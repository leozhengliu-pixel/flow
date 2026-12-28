import * as tips from '@/components/ui/tooltip'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { MyIssuesSurface } from './my-issues-surface'

it('keeps assigned controls idle and follows new permissions and latest actions on first use', async () => {
  const tip = vi.spyOn(tips, 'FlowTooltip')
  try {
    const create = vi.fn(), toggle = vi.fn()
    const page = (title: string, onCreateIssue?: () => void, onDetailsOpenChange = vi.fn()) =>
      <I18nProvider><MyIssuesSurface onCreateIssue={onCreateIssue} onDetailsOpenChange={onDetailsOpenChange}>{title}</MyIssuesSurface></I18nProvider>
    const view = render(page('Before', vi.fn()))
    const labels = () => tip.mock.calls.map(([props]) => props.label)
    expect(labels()).toContain('Open details')
    tip.mockClear()
    view.rerender(page('After', vi.fn()))
    expect.soft(labels()).not.toContain('Create new issue')
    expect.soft(labels()).not.toContain('Open details')
    expect(screen.getByText('After')).toBeVisible()
    view.rerender(page('After'))
    expect(screen.queryByText('New issue')).toBeNull()
    view.rerender(page('After', vi.fn()))
    view.rerender(page('After', create, toggle))
    await userEvent.click(screen.getByText('New issue'))
    expect(create).toHaveBeenCalledOnce()
    await userEvent.click(screen.getByLabelText('Open details'))
    expect(toggle).toHaveBeenCalledWith(true)
  } finally { tip.mockRestore() }
})

it('keeps keyboard focus on the current sidebar action when callbacks change', async () => {
  const previous = vi.fn(), current = vi.fn()
  const page = (open?: () => void) => <I18nProvider>
    <MyIssuesSurface onOpenSidebar={open}>Assigned</MyIssuesSurface>
  </I18nProvider>
  const view = render(page(previous), { reactStrictMode: true })
  const trigger = screen.getByRole('button', { name: 'Open sidebar' })
  trigger.focus()
  view.rerender(page(current))
  expect(trigger).toHaveFocus()
  await userEvent.keyboard(' ')
  expect(current).toHaveBeenCalledOnce()
  expect(previous).not.toHaveBeenCalled()
  view.rerender(page())
  expect(trigger).not.toBeInTheDocument()
})
