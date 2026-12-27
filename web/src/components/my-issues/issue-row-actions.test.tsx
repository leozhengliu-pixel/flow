import { MemoryRouter } from 'react-router-dom'
import { backlog, started } from '@/test/fixtures'
import type { UserSettings } from '@/types/flow'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { StrictMode } from 'react'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { I18nProvider } from '@/i18n/i18n'
import * as api from '@/lib/api'
import { reportIssueUpdateError } from '@/lib/issue-update-errors'
import { toast } from '@/lib/toast'
import type { TeamSettings } from '@/types/flow'
import { makeBootstrap, makeIssue } from '@/test/fixtures'
import { issueToExplorerRow } from '@/components/issue-explorer/issue-explorer-model'
import { IssueRowActionsProvider } from './issue-row-actions'
import { MyIssuesList } from './my-issues-list'
const layout=vi.hoisted(()=>({desktop:false}))
vi.mock('@/hooks/use-desktop-layout',()=>({useDesktopLayout:()=>layout.desktop}))

describe('row context menu', () => {
  it('offers estimates when the row inherits its scale', async () => {
    const issue = makeIssue()
    const data = makeBootstrap({ issues: [issue], teamSettings: {
      [issue.team.id]: { estimateType: 'notUsed', inheritIssueEstimation: true, parentTeamId: 'parent' } as TeamSettings,
      parent: { estimateType: 'fibonacci', estimateAllowZero: true } as TeamSettings,
    } })
    const row = issueToExplorerRow(issue, data.workspace.urlKey, data.issues, data)
    render(<I18nProvider><IssueRowActionsProvider value={{ data, onUpdateIssue: vi.fn() }}>
      <MyIssuesList groups={[{ id: 'all', label: 'All', issues: [row] }]} onPropertyChange={vi.fn()} onContextAction={vi.fn()}/>
    </IssueRowActionsProvider></I18nProvider>)
    fireEvent.contextMenu(screen.getByRole('link', { name: new RegExp(row.identifier) }))
    expect(await screen.findByRole('menuitem', { name: /^Estimate/ })).toBeInTheDocument()
  })

  it('opens searchable Team choices from a focused row shortcut and filters forbidden teams', async () => {
    layout.desktop = true
    const issue = makeIssue()
    const target = { ...issue.team, id: 'target', name: 'Destination', key: 'DST' }
    const privateTeam = { ...issue.team, id: 'private', name: 'Private', private: true }
    const data = makeBootstrap({ issues: [issue], teams: [issue.team, target, privateTeam] })
    const onUpdateIssue = vi.fn().mockResolvedValue(issue)
    const row = issueToExplorerRow(issue, data.workspace.urlKey, data.issues, data)
    render(<StrictMode><I18nProvider><IssueRowActionsProvider value={{ data, onUpdateIssue }}><MyIssuesList groups={[{ id: 'all', label: 'All', issues: [row] }]} onPropertyChange={vi.fn()}/></IssueRowActionsProvider></I18nProvider></StrictMode>)
    const link = screen.getByRole('link', { name: new RegExp(issue.identifier) })
    link.focus()
    fireEvent.keyDown(link, { key: 'M', code: 'KeyM', ctrlKey: true, shiftKey: true })
    const search = await screen.findByPlaceholderText('Move to team…')
    expect(screen.queryByText('Private TST')).not.toBeInTheDocument()
    fireEvent.change(search, { target: { value: 'DST' } })
    fireEvent.keyDown(search, { key: 'ArrowDown' })
    fireEvent.keyDown(search, { key: 'Enter' })
    await waitFor(() => expect(onUpdateIssue).toHaveBeenCalledExactlyOnceWith(issue.id, { teamId: target.id }))
  })

  it('fetches issue detail for a local store summary even when the list is complete', async () => {
    layout.desktop = true
    const issue = makeIssue({ isSummary: true, description: '' })
    const data = makeBootstrap({ issues: [issue], issueCollectionPaged: false })
    const row = issueToExplorerRow(issue, data.workspace.urlKey, data.issues, data)
    const fetchRecord = vi.spyOn(api, 'fetchIssueRecord').mockResolvedValue({ ...issue, isSummary: false, description: 'Full description' })
    try {
      render(<I18nProvider><IssueRowActionsProvider value={{ data, onUpdateIssue: vi.fn() }}>
        <MyIssuesList groups={[{ id: 'all', label: 'All', issues: [row] }]} onPropertyChange={vi.fn()}/>
      </IssueRowActionsProvider></I18nProvider>)
      fireEvent.contextMenu(screen.getByRole('link', { name: new RegExp(row.identifier) }))
      await waitFor(() => expect(fetchRecord).toHaveBeenCalledExactlyOnceWith(issue.id, expect.any(AbortSignal), data.workspace.urlKey))
    } finally { fetchRecord.mockRestore() }
  })

  it.each([false,true])('keeps subscription and relation removal after the standard actions: %s', async desktop => {
    layout.desktop=desktop
    const issue = makeIssue({ assignee: undefined, parentId: 'parent', subscriberIds: [] })
    const otherTeam = { ...issue.team, id: 'team-2', key: 'NEXT', name: 'Next team' }
    const data = makeBootstrap({ issues: [issue], teams: [issue.team, otherTeam] })
    const onUpdateIssue = vi.fn(async () => data.issues[0])
    const onConvertIssue = vi.fn(async () => undefined)
    const row = issueToExplorerRow(issue, data.workspace.urlKey, data.issues, data)
    render(<I18nProvider><IssueRowActionsProvider value={{ data, onUpdateIssue, onConvertIssue }}>
      <MyIssuesList groups={[{ id: 'all', label: 'All', issues: [row] }]} onPropertyChange={vi.fn()} onContextAction={vi.fn()}/>
    </IssueRowActionsProvider></I18nProvider>)
    fireEvent.contextMenu(screen.getByRole('link', { name: new RegExp(row.identifier) }))
    expect(await screen.findByText(/^(Subscribe|Unsubscribe)$/)).toBeInTheDocument()
    for (const label of ['More properties', 'Mark as', 'Copy', 'Convert to', 'Make a copy…', 'Move', 'Open in', 'Favorite', 'Remind me', 'Delete']) expect(await screen.findByText(label)).toBeInTheDocument()
    for (const label of ['Assign to me', 'Archive', 'Relations']) expect(screen.queryByText(label)).not.toBeInTheDocument()
    const labels = screen.getAllByRole('menuitem').map(item => item.querySelector('span:not([aria-hidden])')?.textContent)
    expect(labels.slice(labels.indexOf('Mark as'))).toEqual(['Mark as', 'Remove', 'Copy', 'Convert to', 'Make a copy…', 'Move', 'Open in', 'Favorite', 'Subscribe', 'Remind me', 'Delete'])
    fireEvent.click(screen.getByText(/^(Subscribe|Unsubscribe)$/))
    expect(onUpdateIssue).toHaveBeenCalledWith(row.id, expect.objectContaining({ subscriberIds: expect.any(Array) }))
  })

  it('does not offer to remove a sub-issue that the viewer cannot edit, and says why a removal is refused', async () => {
    layout.desktop = true
    const issue = makeIssue()
    const own = makeIssue({ id: 'own', identifier: 'TST-91' })
    const other = makeIssue({ id: 'other', identifier: 'OTH-92', team: { ...issue.team, id: 'other-team' }, creator: { ...issue.creator!, id: 'somebody' } })
    const inherited = { ...other, id: 'inherited', identifier: 'OTH-93', parentId: 'not-loaded' }
    issue.relations = [own, other, inherited].map(item => ({ id: `to-${item.id}`, type: 'parent_of', issueId: issue.id, relatedIssueId: item.id }))
    const data = makeBootstrap({ issues: [issue, own, other, inherited], viewerRole: 'member' })
    data.teamMembers = [{ teamId: issue.team.id, userId: data.viewer.id } as (typeof data.teamMembers)[number]]
    const row = issueToExplorerRow(issue, data.workspace.urlKey, data.issues, data)
    const remove = vi.spyOn(api, 'deleteRelation').mockRejectedValue(new Error('Refused by the server'))
    const refused = vi.spyOn(toast, 'error')
    try {
      render(<I18nProvider><IssueRowActionsProvider value={{ data, onUpdateIssue: vi.fn() }}>
        <MyIssuesList groups={[{ id: 'all', label: 'All', issues: [row] }]} onPropertyChange={vi.fn()} onContextAction={vi.fn()}/>
      </IssueRowActionsProvider></I18nProvider>)
      fireEvent.contextMenu(screen.getByRole('link', { name: new RegExp(row.identifier) }))
      const menu = await screen.findByText('Remove')
      fireEvent.keyDown(menu.closest('[role=menuitem]')!, { key: 'ArrowRight' })
      const item = await screen.findByText('Parent of TST-91')
      expect(screen.getByText('Parent of OTH-93')).toBeInTheDocument()
      expect(screen.queryByText('Parent of OTH-92')).not.toBeInTheDocument()
      fireEvent.click(item)
      await waitFor(() => expect(refused).toHaveBeenCalledWith('Could not remove relation', { description: 'Refused by the server' }))
    } finally { remove.mockRestore(); refused.mockRestore() }
  })
})

it.each([
  ['Copy', 'Copy git branch name', 'copied'],
  ['Copy', 'Copy as prompt', 'copied'],
  ['Copy', 'Copy as prompt', 'copied before failed edit'],
  ['Open in', 'Custom link', 'copied'],
  ['Open in', 'Custom link', 'denied'],
  ['Open in', 'Custom link', 'unavailable'],
])('honors the start preference from the row menu for %s / %s with clipboard %s', async (menu, action, clipboard) => {
  layout.desktop = true
  userEvent.setup()
  const copy = vi.spyOn(navigator.clipboard, 'writeText').mockResolvedValue()
  const launch = vi.spyOn(window, 'open').mockReturnValue(null)
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  const success = vi.spyOn(toast, 'success').mockReturnValue(0)
  try {
    const issue = makeIssue({ state: backlog })
    const data = makeBootstrap({ issues: [issue] })
    const branch = action === 'Copy git branch name'
    data.userSettings = { [data.viewer.id]: {
      gitBranchMoveStarted: branch, codingToolMoveStarted: !branch,
      enabledCodingTools: ['customUrl'], customDeepLinkUrlTemplate: 'https://example.test/?q={{prompt}}',
    } as UserSettings }
    const onUpdateIssue = vi.fn().mockResolvedValue(issue)
    if (clipboard === 'copied before failed edit') onUpdateIssue.mockImplementationOnce(async () => {
      const failure = new Error('Conflict')
      reportIssueUpdateError(failure, 'Issue changed in another session')
      throw failure
    })
    const row = issueToExplorerRow(issue, data.workspace.urlKey, data.issues, data)
    render(<MemoryRouter><I18nProvider><IssueRowActionsProvider value={{ data, onUpdateIssue }}>
      <MyIssuesList groups={[{ id: 'all', label: 'All', issues: [row] }]} onPropertyChange={vi.fn()}/>
    </IssueRowActionsProvider></I18nProvider></MemoryRouter>)
    fireEvent.contextMenu(screen.getByRole('link', { name: new RegExp(row.identifier) }))
    fireEvent.keyDown((await screen.findByText(menu)).closest('[role=menuitem]')!, { key: 'ArrowRight' })
    const item = await screen.findByText(action)
    if (clipboard === 'denied') copy.mockRejectedValueOnce(new Error('Clipboard denied'))
    const original = Object.getOwnPropertyDescriptor(navigator, 'clipboard')!
    if (clipboard === 'unavailable') Object.defineProperty(navigator, 'clipboard', { configurable: true, value: undefined })
    try { await act(async () => { fireEvent.click(item) }) }
    finally { Object.defineProperty(navigator, 'clipboard', original) }
    if (menu === 'Open in') expect(launch).toHaveBeenCalledOnce()
    if (clipboard !== 'unavailable') expect(copy).toHaveBeenCalledOnce()
    if (clipboard === 'denied' || clipboard === 'unavailable') {
      expect(onUpdateIssue).not.toHaveBeenCalled()
      return
    }
    await waitFor(() => expect(onUpdateIssue).toHaveBeenCalledExactlyOnceWith(issue.id, { stateId: started.id }))
    if (clipboard === 'copied before failed edit') {
      expect(success).toHaveBeenCalledExactlyOnceWith('Prompt copied')
      expect(error).toHaveBeenCalledExactlyOnceWith('Issue changed in another session')
    }
  } finally { copy.mockRestore(); launch.mockRestore(); error.mockRestore(); success.mockRestore() }
})
