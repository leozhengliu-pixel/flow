import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi, onTestFinished } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import * as hints from '@/components/ui/tooltip'
import { TooltipProvider } from '@/components/ui/tooltip'
import { SidebarIssuesTooltip } from './sidebar-issues-tooltip'

describe('sidebar issue shortcuts', () => {
  it('skips idle shortcuts and follows a renamed team on first hover and click', async () => {
    const tips = vi.spyOn(hints, 'FlowTooltip')
    onTestFinished(() => tips.mockRestore())
    const open = vi.fn()
    const page = (key: string) => <I18nProvider><TooltipProvider delayDuration={0}>
      <SidebarIssuesTooltip><a href={`/acme/team/${key}/all`} onClick={event => { event.preventDefault(); open(key) }}>{key}</a></SidebarIssuesTooltip>
    </TooltipProvider></I18nProvider>
    const view = render(page('OLD'))
    view.rerender(page('NEW'))
    expect.soft(tips).not.toHaveBeenCalled()
    const link = screen.getByRole('link', { name: 'NEW' })
    await userEvent.hover(link)
    expect(await screen.findByRole('tooltip')).toHaveTextContent('All issues')
    await userEvent.click(link)
    expect(open).toHaveBeenCalledWith('NEW')
  })

  it('exposes the three shortcuts on focus and dismisses with Escape without navigating', async () => {
    const user = userEvent.setup()
    render(<I18nProvider><TooltipProvider><SidebarIssuesTooltip><a href="/acme/team/ENG/all">Issues</a></SidebarIssuesTooltip></TooltipProvider></I18nProvider>)
    await user.tab()
    const tooltip = await screen.findByRole('tooltip')
    expect(tooltip).toHaveTextContent('All issuesGthenEActiveGthenABacklogGthenB')
    expect(screen.getByRole('link')).toHaveFocus()
    expect(tooltip.querySelector('a,button')).toBeNull()
    await user.keyboard('{Escape}')
    expect(screen.queryByRole('tooltip')).not.toBeInTheDocument()
    expect(screen.getByRole('link')).toHaveFocus()
  })
})
