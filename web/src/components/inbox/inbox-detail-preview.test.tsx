import { toast } from '@/lib/toast'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, makeIssue } from '@/test/fixtures'
import { InboxDetailPreview } from './inbox-detail-preview'
import type { InboxNotificationRowData } from './notification-row'

it('copies the selected issue through the canonical link callback', async () => {
  const issue = makeIssue()
  const notification: InboxNotificationRowData = { id: 'notification', actor: 'Teammate', kind: 'comment', identifier: issue.identifier, title: issue.title, body: '', timeLabel: '', timestamp: '', read: true, href: '/workspace/issue/ENG-1/test' }
  const onCopyLink = vi.fn()
  render(<InboxDetailPreview notification={notification} issue={issue} onBack={vi.fn()} onOpenIssue={vi.fn()} onFavoriteChange={vi.fn()} onReadChange={vi.fn()} onSnooze={vi.fn()} onDelete={vi.fn()} onCopyLink={onCopyLink}><div>Issue</div></InboxDetailPreview>)
  await userEvent.setup().click(screen.getByRole('button', { name: 'Copy issue URL' }))
  expect(onCopyLink).toHaveBeenCalledWith(notification)
})

it('uses the notification issue path when no copy callback is supplied', async () => {
  const user = userEvent.setup()
  const copy = vi.spyOn(navigator.clipboard, 'writeText').mockResolvedValue(undefined)
  const issue = makeIssue()
  const notification: InboxNotificationRowData = { id: 'notification', actor: 'Teammate', kind: 'comment', identifier: issue.identifier, title: issue.title, body: '', timeLabel: '', timestamp: '', read: true, href: '/workspace/issue/TST-1/test' }
  render(<InboxDetailPreview notification={notification} issue={issue} onBack={vi.fn()} onOpenIssue={vi.fn()} onFavoriteChange={vi.fn()} onReadChange={vi.fn()} onSnooze={vi.fn()} onDelete={vi.fn()}><div>Issue</div></InboxDetailPreview>)
  await user.click(screen.getByRole('button', { name: 'Copy issue URL' }))
  expect(copy).toHaveBeenCalledWith(`${window.location.origin}${notification.href}`)
  copy.mockRestore()
})

it('leaves out sub-issues that the viewer cannot edit', async () => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  const user = userEvent.setup()
  const issue = makeIssue()
  const own = makeIssue({ id: 'own', title: 'Own issue' })
  const other = makeIssue({ id: 'other', title: 'Other issue', team: { ...issue.team, id: 'other-team' }, creator: { ...issue.creator!, id: 'somebody' } })
  const data = makeBootstrap({ issues: [issue, own, other], viewerRole: 'member' })
  data.teamMembers = [{ teamId: issue.team.id, userId: data.viewer.id } as (typeof data.teamMembers)[number]]
  const notification: InboxNotificationRowData = { id: 'notification', actor: 'Teammate', kind: 'comment', identifier: issue.identifier, title: issue.title, body: '', timeLabel: '', timestamp: '', read: true, href: '/workspace/issue/ENG-1/test' }
  render(<I18nProvider><InboxDetailPreview notification={notification} issue={issue} issues={data.issues} data={data} onBack={vi.fn()} onOpenIssue={vi.fn()} onFavoriteChange={vi.fn()} onReadChange={vi.fn()} onSnooze={vi.fn()} onDelete={vi.fn()} onUpdateIssue={vi.fn()} onDeleteIssue={vi.fn()} onCreateRelation={vi.fn()}><div>Issue</div></InboxDetailPreview></I18nProvider>)
  await user.click(screen.getByRole('button', { name: 'Issue options' }))
  await user.hover(screen.getByRole('option', { name: 'Mark as' }))
  await user.click(await screen.findByRole('option', { name: /^Parent of/ }))
  expect(await screen.findByText('Own issue')).toBeInTheDocument()
  expect(screen.queryByText('Other issue')).not.toBeInTheDocument()
  vi.unstubAllGlobals()
})

function renderBranchCopy() {
  const user = userEvent.setup()
  const copy = vi.spyOn(navigator.clipboard, 'writeText').mockResolvedValue()
  const data = makeBootstrap()
  const issue = makeIssue({ state: data.states.find(state => state.type === 'backlog')! })
  data.userSettings = { [data.viewer.id]: { branchFormat: 'identifier', gitBranchMoveStarted: true } as typeof data.userSettings[string] }
  const notification: InboxNotificationRowData = { id: 'notification', actor: 'Teammate', kind: 'comment', identifier: issue.identifier, title: issue.title, body: '', timeLabel: '', timestamp: '', read: true }
  const update = vi.fn().mockResolvedValue(undefined)
  render(<InboxDetailPreview notification={notification} issue={issue} data={data} onUpdateIssue={update} onBack={vi.fn()} onOpenIssue={vi.fn()} onFavoriteChange={vi.fn()} onReadChange={vi.fn()} onSnooze={vi.fn()} onDelete={vi.fn()}><div>Issue</div></InboxDetailPreview>)
  return { copy, update, data, issue, click: () => user.click(screen.getByRole('button', { name: 'Copy branch name' })) }
}

it('uses the selected branch format and starts work from the inbox', async () => {
  const { copy, update, data, issue, click } = renderBranchCopy()
  await click()
  expect(copy).toHaveBeenCalledWith(issue.identifier.toLowerCase())
  expect(update).toHaveBeenCalledExactlyOnceWith({ stateId: data.states.find(state => state.type === 'started')!.id })
  copy.mockRestore()
})

it('reports a branch copy in Inbox before the edit settles and reports a failed edit once', async () => {
  const { copy, update, click } = renderBranchCopy()
  const success = vi.spyOn(toast, 'success').mockReturnValue(0)
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  try {
    let reject!: (error: Error) => void
    update.mockReturnValueOnce(new Promise<void>((_, fail) => { reject = fail }))
    await click()
    expect(success).toHaveBeenCalledExactlyOnceWith('Copied to clipboard')
    expect(error).not.toHaveBeenCalled()
    reject(new Error('Edit failed'))
    await Promise.resolve()
    expect(error).toHaveBeenCalledExactlyOnceWith('Could not update issue')
    expect(success).toHaveBeenCalledOnce()
  } finally { copy.mockRestore(); success.mockRestore(); error.mockRestore() }
})

it('reports a failed clipboard write in Inbox without starting work', async () => {
  const { copy, update, click } = renderBranchCopy()
  const success = vi.spyOn(toast, 'success').mockReturnValue(0)
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  try {
    copy.mockRejectedValueOnce(new Error('Denied'))
    await click()
    expect(error).toHaveBeenCalledExactlyOnceWith('Could not write to clipboard')
    expect(success).not.toHaveBeenCalled()
    expect(update).not.toHaveBeenCalled()
  } finally { copy.mockRestore(); success.mockRestore(); error.mockRestore() }
})
