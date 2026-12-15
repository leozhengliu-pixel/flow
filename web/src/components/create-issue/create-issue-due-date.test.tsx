import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { readFileSync } from 'node:fs'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { BootstrapData, Issue } from '@/types/flow'

const api = vi.hoisted(() => ({ fetchIssueSuggestionPreview: vi.fn(), createDraft: vi.fn(), updateDraft: vi.fn(), deleteDraft: vi.fn(), listIssueRecords: vi.fn() }))
vi.mock('@/lib/api', async importOriginal => ({ ...(await importOriginal<typeof import('@/lib/api')>()), ...api, realtimeClientId: () => 'create-issue-due-date-test' }))

import { DueDateDialogHost } from '@/components/issue/due-date-dialog'
import { Shell } from '@/components/settings/mention-field-shell'
import { stubEditorDom } from '@/components/settings/mention-field-test-kit'
import { makeBootstrap, makeIssue } from '@/test/fixtures'
import { CreateIssueDialog } from './create-issue-dialog'

const settle = async () => {
  await waitFor(() => expect(screen.getByLabelText('Issue title')).toHaveFocus())
  await act(() => new Promise<void>(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))))
}

beforeEach(() => {
  localStorage.clear()
  localStorage.setItem('flow:locale', 'en-US')
  for (const mock of Object.values(api)) mock.mockReset()
  api.fetchIssueSuggestionPreview.mockResolvedValue({ suggestions: [] })
  api.listIssueRecords.mockResolvedValue({ items: [], hasMore: false, total: 0 })
  stubEditorDom()
})
afterEach(() => { vi.unstubAllGlobals() })

describe('create issue: custom due date picker', () => {
  it('opens from the due date menu, closes the menus, applies the picked date and keeps the dialog open', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const data = makeBootstrap({ issueTemplates: [], teamSettings: {}, cycleSettings: {}, teamMembers: [] } as unknown as Partial<BootstrapData>)
    const onOpenChange = vi.fn()
    render(<Shell data={data}><DueDateDialogHost/><CreateIssueDialog open data={data} initialTeamId="team-1" onOpenChange={onOpenChange} onCreate={vi.fn().mockResolvedValue(makeIssue() as Issue)}/></Shell>)
    await settle()
    await user.click(screen.getByRole('button', { name: 'More actions' }))
    await user.click(await screen.findByRole('menuitem', { name: /Set due date/ }))
    fireEvent.click(await screen.findByRole('option', { name: 'Custom…' }))
    await waitFor(() => expect(document.querySelector('.flow-due-dialog')).not.toBeNull())
    expect(await screen.findByRole('heading', { name: 'Set due date' })).toBeInTheDocument()
    // The menus close before the picker shows, so nothing of them can sit over it.
    await waitFor(() => expect(screen.queryByRole('menu')).not.toBeInTheDocument())
    await user.type(screen.getByLabelText('Due date'), '2030-01-15')
    await user.click(screen.getByRole('button', { name: 'Save due date' }))
    await waitFor(() => expect(screen.queryByRole('heading', { name: 'Set due date' })).not.toBeInTheDocument())
    expect(screen.getByLabelText('Issue title')).toBeInTheDocument()
    expect(onOpenChange).not.toHaveBeenCalledWith(false)
    await user.click(screen.getByRole('button', { name: 'More actions' }))
    await user.click(await screen.findByRole('menuitem', { name: /Set due date/ }))
    expect(await within(await screen.findByRole('dialog', { name: 'Due date' })).findByRole('option', { name: /Remove due date/ })).toBeInTheDocument()
  })

  it('layers the picker above the create dialog and its menus', () => {
    const css = (path: string) => readFileSync(new URL(path, import.meta.url), 'utf8')
    const tokens = css('../../styles/tokens.css')
    const create = css('./create-issue-dialog.module.css')
    const due = css('../issue/due-date-dialog.css')
    const layer = (name: string) => Number(new RegExp(`--layer-${name}:(\\d+)`).exec(tokens)?.[1])
    const highestCreate = Math.max(...[...create.matchAll(/z-index:\s*(\d+)/g)].map(match => Number(match[1])).filter(value => value < 1100))
    expect(layer('nested-dialog-overlay')).toBeGreaterThan(highestCreate)
    expect(layer('nested-dialog')).toBeGreaterThan(layer('nested-dialog-overlay'))
    expect(due).toContain('z-index: var(--layer-nested-dialog-overlay)')
    expect(due).toContain('z-index: var(--layer-nested-dialog)')
  })
})
