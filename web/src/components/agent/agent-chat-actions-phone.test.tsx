import { loadStyleRules, testLocalizedStyle } from '@/test/localized-styles'
import pageStyles from './agent-page.module.css'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { AgentChatMenu } from './agent-chat-actions'

vi.mock('@/hooks/use-phone-layout', () => ({ usePhoneLayout: () => true }))

beforeEach(() => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
})
afterEach(() => vi.unstubAllGlobals())

describe('phone chat actions', () => {
  it('keeps feedback reachable and closes the menu when choosing a filtered action', async () => {
    const user = userEvent.setup()
    const onFeedback = vi.fn(), onCopy = vi.fn(), onMoveToToolbar = vi.fn()
    render(<I18nProvider><AgentChatMenu onCopy={onCopy} onDelete={vi.fn()} onFeedback={onFeedback} onRename={vi.fn()} onMoveToToolbar={onMoveToToolbar}/></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Chat options' }))
    expect(screen.getAllByRole('option').map(row => row.textContent)).toEqual(['Rename…', 'Copy as markdown', 'Delete', 'Leave feedback…', 'Move to toolbar'])
    expect(screen.getAllByRole('option').every(row => row.getAttribute('data-selected') === 'false')).toBe(true)
    await user.click(screen.getByRole('option', { name: 'Leave feedback…' }))
    expect(onFeedback).toHaveBeenCalledOnce()
    expect(screen.queryByRole('dialog', { name: 'Chat options' })).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Chat options' }))
    await user.click(screen.getByRole('option', { name: 'Move to toolbar' }))
    expect(onMoveToToolbar).toHaveBeenCalledOnce()
    await user.click(screen.getByRole('button', { name: 'Chat options' }))
    await user.type(screen.getByRole('combobox'), 'Copy')
    expect(screen.getAllByRole('option')).toHaveLength(1)
    await user.click(screen.getByRole('option', { name: 'Copy as markdown' }))
    expect(onCopy).toHaveBeenCalledOnce()
    expect(screen.queryByRole('dialog', { name: 'Chat options' })).not.toBeInTheDocument()
  })
})

testLocalizedStyle('open chat options', async t => {
  render(<I18nProvider><main className={pageStyles.page}><header><div className={pageStyles.headerRow}>
    <AgentChatMenu className={pageStyles.headerIcon} onCopy={vi.fn()} onDelete={vi.fn()} onFeedback={vi.fn()} onRename={vi.fn()}/>
  </div></header></main></I18nProvider>)
  const button = screen.getByRole('button', { name: t('Chat options') })
  await userEvent.click(button)
  loadStyleRules('components/agent/agent-page.module', '[class*="headerIcon"]', pageStyles)
  expect(getComputedStyle(button).color).toBe('var(--cs-agent-toggle-on-fg)')
  expect(getComputedStyle(button.querySelector('svg')!).color).toBe('var(--cs-agent-toggle-on-fg)')
  await userEvent.keyboard('{Escape}')
  await waitFor(() => expect(button).toHaveFocus())
  expect(button).toHaveAttribute('aria-expanded', 'false')
})
