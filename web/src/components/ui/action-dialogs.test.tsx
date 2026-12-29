import { I18nProvider } from '@/i18n/i18n'
import { controlAnimationFrames } from '@/test/animation-frames'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import * as dialog from './dialog'
import { afterEach, describe, expect, it, vi, onTestFinished } from 'vitest'
import { ActionDialogHost } from './action-dialogs'
import {
  completeActionDialog,
  confirmAction,
  currentActionDialog,
  promptAction,
  promptDateAction,
  promptDateOrIntervalAction,
  promptDiffAction,
  promptDropdownAction,
  promptValidatedStringAction,
  validatePromptString,
} from './action-dialog-service'

afterEach(() => {
  cleanup()
  while (currentActionDialog()) completeActionDialog(null)
})

describe('ActionDialogHost', () => {
  it('skips idle dialog content and resolves the first request with its current title', async () => {
    const content = vi.spyOn(dialog, 'DialogContent')
    onTestFinished(() => content.mockRestore())
    render(<ActionDialogHost/>)
    expect.soft(content).not.toHaveBeenCalled()
    const result = confirmAction('Archive renamed issue?', { confirmLabel: 'Archive' })
    expect(await screen.findByRole('heading', { name: 'Archive renamed issue?' })).toBeVisible()
    await userEvent.click(screen.getByRole('button', { name: 'Archive' }))
    await expect(result).resolves.toBe(true)
  })

  it('keeps a newer focus choice when opening a prompt', async () => {
    const nextFrame = controlAnimationFrames()
    render(<ActionDialogHost/>)
    const answer = promptAction('Rename view', 'Draft')
    const cancel = await screen.findByRole('button', { name: 'Cancel' })
    cancel.focus()
    nextFrame()
    expect(cancel).toHaveFocus()
    await userEvent.setup().keyboard('{Enter}')
    await expect(answer).resolves.toBeNull()
  })

  it('resolves confirmation and destructive emphasis', async () => {
    const user = userEvent.setup()
    render(<ActionDialogHost/>)
    const result = confirmAction('Delete project?', { description: 'This cannot be undone.', confirmLabel: 'Delete', danger: true })
    expect(await screen.findByRole('heading', { name: 'Delete project?' })).toBeVisible()
    expect(screen.getByText('This cannot be undone.')).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Delete' }))
    await expect(result).resolves.toBe(true)
  })

  it('renders confirmations as the shared confirm card with the action focused', async () => {
    render(<ActionDialogHost/>)
    void confirmAction('Archive this environment?', { description: 'Archived environments can’t be used for new coding sessions.', confirmLabel: 'Archive environment' })
    const title = await screen.findByRole('heading', { name: 'Archive this environment?' })
    const dialog = title.closest('.action-dialog')!
    expect(dialog).toHaveClass('action-dialog-confirm')
    const action = screen.getByRole('button', { name: 'Archive environment' })
    expect(action).toHaveClass('danger')
    expect(action).toHaveFocus()
    expect(document.querySelector('.action-dialog-confirm-overlay')).not.toBeNull()
    completeActionDialog(false)
  })

  it('keeps prompts on the plain dialog chrome', async () => {
    render(<ActionDialogHost/>)
    void promptAction('Rename view', 'Draft')
    const title = await screen.findByRole('heading', { name: 'Rename view' })
    expect(title.closest('.action-dialog')).not.toHaveClass('action-dialog-confirm')
  })

  it('keeps the rename prompt open during composition', async () => {
    render(<I18nProvider><ActionDialogHost/></I18nProvider>)
    const result = promptAction('Rename view', '名前')
    const input = await screen.findByRole('textbox', { name: 'Rename view' })
    fireEvent.keyDown(input, { key: 'Enter', isComposing: true })
    fireEvent.keyDown(input, { key: 'Escape', keyCode: 229, isComposing: true })
    expect(currentActionDialog()).toBeTruthy()
    fireEvent.keyDown(input, { key: 'Enter' })
    await expect(result).resolves.toBe('名前')
  })

  it('trims prompt values submitted with Enter', async () => {
    const user = userEvent.setup()
    render(<ActionDialogHost/>)
    const result = promptAction('Rename view', ' Draft ', { confirmLabel: 'Save' })
    const input = await screen.findByRole('textbox', { name: 'Rename view' })
    await user.clear(input)
    await user.type(input, '  Roadmap  {Enter}')
    await expect(result).resolves.toBe('Roadmap')
  })

  it('resolves cancellation without applying the action', async () => {
    const user = userEvent.setup()
    render(<ActionDialogHost/>)
    const result = confirmAction('Archive issue?')
    await user.click(await screen.findByRole('button', { name: 'Cancel' }))
    await expect(result).resolves.toBe(false)
  })

  it('prompts a date via DateTimeControl (LS-0501)', async () => {
    const user = userEvent.setup()
    render(<ActionDialogHost/>)
    const result = promptDateAction('Set due date', '2026-09-20', { confirmLabel: 'Set date' })
    expect(await screen.findByRole('heading', { name: 'Set due date' })).toBeVisible()
    expect(screen.getByRole('button', { name: 'Set due date' })).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Set date' }))
    await expect(result).resolves.toBe('2026-09-20')
  })

  it('validates string prompts with Required / Invalid value (LS-0501)', async () => {
    const user = userEvent.setup()
    render(<ActionDialogHost/>)
    const result = promptValidatedStringAction('Team key', '', {
      pattern: /^[A-Z]{2,6}$/,
      patternMessage: 'Invalid value.',
      confirmLabel: 'Save key',
    })
    const input = await screen.findByRole('textbox', { name: 'Team key' })
    await user.type(input, 'ab')
    await user.click(screen.getByRole('button', { name: 'Save key' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('Invalid value.')
    await user.clear(input)
    await user.type(input, 'FLOW')
    await user.click(screen.getByRole('button', { name: 'Save key' }))
    await expect(result).resolves.toBe('FLOW')
  })

  it('returns date + compare option from dateOrInterval (LS-0501)', async () => {
    const user = userEvent.setup()
    render(<ActionDialogHost/>)
    const result = promptDateOrIntervalAction('Filter by date', '2026-01-15', { initialCompare: 'before' })
    expect(await screen.findByRole('tab', { name: 'Before' })).toHaveAttribute('aria-selected', 'true')
    await user.click(screen.getByRole('tab', { name: 'On' }))
    await user.click(screen.getByRole('button', { name: 'Confirm' }))
    await expect(result).resolves.toEqual({ date: '2026-01-15', compare: 'on' })
  })

  it('resolves dropdown selection (LS-0501)', async () => {
    const user = userEvent.setup()
    render(<ActionDialogHost/>)
    const result = promptDropdownAction('Move to status', [
      { id: 'todo', label: 'Todo', value: 'todo' },
      { id: 'done', label: 'Done', value: 'done' },
    ], { selectedId: 'todo', confirmLabel: 'Move' })
    expect(await screen.findByRole('heading', { name: 'Move to status' })).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Move' }))
    await expect(result).resolves.toBe('todo')
  })

  it('resolves diff accept / reject / cancel (LS-0501)', async () => {
    const user = userEvent.setup()
    render(<ActionDialogHost/>)
    const result = promptDiffAction('Apply agent patch?', ['- old line', '+ new line'], {
      confirmLabel: 'Accept',
      rejectLabel: 'Reject',
    })
    expect(await screen.findByText('- old line')).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Accept' }))
    await expect(result).resolves.toBe('accept')
  })
})

describe('validatePromptString', () => {
  it('returns Required for empty non-optional input', () => {
    expect(validatePromptString('  ', {})).toBe('Required')
  })
})

it('focuses the second queued confirmation for its first keyboard action', async () => {
  const user = userEvent.setup()
  render(<ActionDialogHost/>, { reactStrictMode: true })
  const first = confirmAction('First request', { confirmLabel: 'Continue' })
  const second = confirmAction('Second request', { confirmLabel: 'Finish' })
  expect(await screen.findByRole('button', { name: 'Continue' })).toHaveFocus()
  await user.keyboard('{Enter}')
  await expect(first).resolves.toBe(true)
  const finish = await screen.findByRole('button', { name: 'Finish' })
  await vi.waitFor(() => expect(finish).toHaveFocus())
  await user.keyboard('{Escape}')
  await expect(second).resolves.toBe(false)
})
