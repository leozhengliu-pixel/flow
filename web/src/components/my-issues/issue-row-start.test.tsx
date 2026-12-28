import { fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { label, makeIssue } from '@/test/fixtures'
import { issueToExplorerRow } from '@/components/issue-explorer/issue-explorer-model'
import * as actions from './use-issue-row-actions'
import { MyIssuesList } from './my-issues-list'

afterEach(() => { vi.restoreAllMocks(); vi.clearAllMocks() })

const row = issueToExplorerRow(makeIssue({ labels: [label] }), 'flow')
const edited = { ...row, title: 'Edited elsewhere', version: 2 }
function list(issue: typeof row, action: () => void) {
  return <I18nProvider><MyIssuesList hideGroupHeaders groups={[{ id: 'all', label: 'All', issues: [issue] }]}
    onContextAction={action} onOpenIssue={action} onSelectIssue={action} onRetryMutation={action}/></I18nProvider>
}

it('skips retained rows when only list callbacks change and calls the latest action', async () => {
  const reads = vi.spyOn(actions, 'useTeamEstimateSettings')
  const old = vi.fn(), next = vi.fn()
  const view = render(list(row, old))
  expect(reads).toHaveBeenCalledOnce()
  view.rerender(list(row, next))
  expect.soft(reads).toHaveBeenCalledOnce()
  view.rerender(list(edited, old))
  view.rerender(list(edited, next))
  fireEvent.contextMenu(screen.getByText(edited.title))
  await userEvent.click(await screen.findByText('Delete'))
  expect(old).not.toHaveBeenCalled()
  expect(next).toHaveBeenCalledWith(edited, 'delete')
})
