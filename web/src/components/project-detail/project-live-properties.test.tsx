import { fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { TooltipProvider } from '@/components/ui/tooltip'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, makeIssue, project, teammate, viewer } from '@/test/fixtures'
import { ProjectDetailPage } from './project-detail-page'
import type { ProjectDetailProps } from './project-detail-types'
import { useProjectMemberOptions } from './project-member-options'

vi.mock('./project-member-options', { spy: true })
vi.mock('./project-issues', () => ({
  ProjectIssueFilterMenu: () => null, ProjectIssueDisplayMenu: () => null, ProjectIssues: () => null,
}))

beforeEach(() => {
  localStorage.clear()
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
})

afterEach(() => vi.unstubAllGlobals())

function issuesPage() {
  const data = makeBootstrap()
  const props = {
    ...data, project: { ...project, createdAt: '2026-09-27T00:00:00Z', updatedAt: '2026-09-27T00:00:00Z' },
    tab: 'issues', projectUpdates: [], savedViews: [], integrationConnections: [], activities: [], onTabChange: vi.fn(),
  } as unknown as ProjectDetailProps
  return (version: number, changes: Partial<ProjectDetailProps> = {}) => {
    const issues = [makeIssue({ title: 'Other edit ' + version, version, creator: teammate })]
    return <I18nProvider><TooltipProvider><ProjectDetailPage {...props} issues={issues} issueData={{ ...data, issues }}
      onCreateLabel={vi.fn()} onUpdate={vi.fn()} {...changes}/></TooltipProvider></I18nProvider>
  }
}

it('keeps project properties idle on Issues during unrelated edits', () => {
  const view = issuesPage()
  const { rerender } = render(view(1))
  expect(useProjectMemberOptions).toHaveBeenCalled()
  vi.mocked(useProjectMemberOptions).mockClear()
  for (let version = 2; version <= 6; version++) rerender(view(version))
  expect(useProjectMemberOptions).not.toHaveBeenCalled()
})

it('opens the lead picker with a remote rename and keeps its query and latest action', async () => {
  const view = issuesPage()
  const { rerender } = render(view(1))
  const users = [viewer, { ...teammate, displayName: 'Renamed colleague' }]
  rerender(view(2, { users }))
  const user = userEvent.setup()
  await user.click(screen.getByRole('combobox', { name: /Change Lead/ }))
  const input = screen.getByPlaceholderText('Set lead…')
  fireEvent.change(input, { target: { value: 'Renamed' } })
  const onUpdate = vi.fn()
  rerender(view(3, { users, onUpdate }))
  expect(input).toHaveFocus()
  expect(input).toHaveValue('Renamed')
  await user.click(screen.getByRole('option', { name: /Renamed colleague/ }))
  expect(onUpdate).toHaveBeenCalledWith(project.id, { leadId: teammate.id })
})

it('shows directory status and lead names and saves the next status', async () => {
  const view = issuesPage()
  const { rerender } = render(view(1))
  const status = { ...project.status, name: 'Renamed status', color: '#135790' }
  const users = [{ ...viewer, displayName: 'Renamed lead' }, teammate]
  const onUpdate = vi.fn().mockResolvedValue(undefined)
  const changes = { users, projectStatuses: [status, { ...status, id: 'next', name: 'Next status' }], onUpdate }
  rerender(view(2, changes))
  expect.soft(screen.queryByRole('combobox', { name: /Change Status.*Renamed status/ })).toBeVisible()
  expect.soft(screen.queryByRole('combobox', { name: /Change Lead.*Renamed lead/ })).toBeVisible()
  const user = userEvent.setup()
  await user.click(screen.getByRole('combobox', { name: /Change Status/ }))
  await user.click(await screen.findByRole('option', { name: /Next status/ }))
  expect(onUpdate).toHaveBeenCalledWith(project.id, { statusId: 'next' })
})
