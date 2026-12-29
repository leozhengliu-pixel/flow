import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { createIssueDisplayOptions } from '@/components/my-issues/my-issues-display-defaults'
import { ProjectIssueFilterMenu } from '@/components/project-detail/project-issues'
import { TooltipProvider } from '@/components/ui/tooltip'
import { I18nProvider } from '@/i18n/i18n'
import * as api from '@/lib/api'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { makeBootstrap, makeIssue, project } from '@/test/fixtures'
import { explorerFilterOptions, explorerPropertyOptions } from './issue-explorer-model'
import { IssueExplorerSurface } from './issue-explorer-surface'
import { ISSUE_QUERY_INVALIDATED } from './paged-issue-invalidation'

describe.each(['saved view', 'project'])('%s closed filter', host => {
  it.each([
    ['Priority', 'force'], ['Priority', 'reset'],
    ['Subscribers', 'force'], ['Subscribers', 'reset'],
  ])('clears %s counts after a closed-menu %s', async (field, event) => {
    const label = field === 'Priority' ? /^High/ : /^No subscribers/
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
    const user = userEvent.setup()
    const data = makeBootstrap({ issueCollectionPaged: true, issues: [] })
    const options = explorerPropertyOptions(data, [])
    let release!: () => void
    const pending = new Promise<void>(resolve => { release = resolve })
    const groups = vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValueOnce({ groups: [{ value: '2', count: 5 }] })
      .mockImplementation(async () => { await pending; return { groups: [{ value: '2', count: 2 }] } })
    const page = (total: number) => ({ total, hasMore: false, items: Array.from({ length: total }, (_, i) => makeIssue({ id: String(i), subscriberIds: [] })) })
    const records = vi.spyOn(api, 'listIssueRecords').mockResolvedValueOnce(page(5))
      .mockImplementation(async () => { await pending; return page(2) })
    const read = field === 'Priority' ? groups : records
    try {
      render(<I18nProvider><TooltipProvider>{host === 'project'
        ? <ProjectIssueFilterMenu issueData={data} projectId={project.id} issues={[]} filters={[]} onChange={vi.fn()}/>
        : <IssueExplorerSurface scopeName="Workspace" activeView="all" viewHref={() => '#'} filters={[]}
            savedView={{ id: 'saved', name: 'Saved issues', description: '', scope: 'personal', resource: 'issues',
              view: 'all', filters: [], display: {}, createdAt: '', updatedAt: '' }}
            displayOptions={createIssueDisplayOptions()} detailsOpen={false} onFilterToggle={vi.fn()}
            onDisplayOptionsChange={vi.fn()} onDetailsOpenChange={vi.fn()} onNavigateView={vi.fn()}
            filterOptions={key => explorerFilterOptions(key, options)} issueCountScope={{ data, query: {} }}>Issues</IssueExplorerSurface>
      }</TooltipProvider></I18nProvider>)
      const trigger = screen.getByRole('button', { name: 'Add filter' })
      const open = async () => {
        await user.click(trigger)
        fireEvent.mouseMove(await screen.findByRole('option', { name: field }))
        return screen.findByRole('option', { name: label })
      }
      const first = await open()
      await waitFor(() => expect(first).toHaveTextContent('5 issues'))
      await user.keyboard('{Escape}{Escape}')
      await waitFor(() => expect(trigger).toHaveAttribute('aria-expanded', 'false'))
      act(() => {
        const workspaceKey = data.workspace.urlKey
        if (event === 'force') window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey, force: true } }))
        else clearSessionCaches(data.viewer.id, workspaceKey)
      })
      expect(read).toHaveBeenCalledTimes(1)
      const next = await open()
      expect(read).toHaveBeenCalledTimes(2)
      expect(next).not.toHaveTextContent('5 issues')
      await act(async () => release())
      await waitFor(() => expect(screen.getByRole('option', { name: label })).toHaveTextContent('2 issues'))
      expect(field === 'Priority' ? records : groups).not.toHaveBeenCalled()
    } finally {
      release()
      groups.mockRestore()
      records.mockRestore()
      vi.unstubAllGlobals()
    }
  })
})
