import { render, screen } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import * as api from '@/lib/api'
import { makeBootstrap, project } from '@/test/fixtures'
import type { ProjectMilestone } from '@/types/flow'
import { AgentEntityCardBody } from './agent-entity-hover'

afterEach(() => vi.restoreAllMocks())

it('uses project-scoped issue counts for milestone mentions in paged workspaces', async () => {
  const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
  const milestone: ProjectMilestone = {
    id: 'milestone-1', projectId: project.id, name: 'Delivery', description: '',
    createdAt: '2026-09-01T00:00:00Z', updatedAt: '2026-09-01T00:00:00Z',
  }
  const groups = vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: [
    { value: 'completed', count: 2 }, { value: 'started', count: 2 },
  ] })
  render(<I18nProvider><AgentEntityCardBody data={data} entity={{ kind: 'milestone', project, milestone }}/></I18nProvider>)
  expect(await screen.findByText('50% of 4 issues')).toBeVisible()
  expect(groups).toHaveBeenCalledWith({
    projectId: project.id, archived: 'all', groupBy: 'statusType',
    filter: { field: 'projectMilestoneId', values: [milestone.id] },
  }, expect.any(AbortSignal), data.workspace.urlKey)
})
