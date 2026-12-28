import { fireEvent, render, screen, waitFor } from '@testing-library/react'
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
  await waitFor(() => expect(input).toHaveFocus())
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

it('shows a removed lead consistently while a status save is pending', async () => {
  const view = issuesPage()
  let release!: () => void
  const onUpdate = vi.fn().mockImplementationOnce(() => new Promise<void>(resolve => { release = resolve }))
  const props = { projectStatuses: [project.status, { ...project.status, id: 'next', name: 'Next status' }], onUpdate }
  const { rerender } = render(view(1, props))
  await userEvent.click(screen.getByRole('combobox', { name: /Change Status/ }))
  await userEvent.click(screen.getByRole('option', { name: /Next status/ }))
  rerender(view(2, { ...props, users: [{ ...viewer, displayName: 'Renamed lead' }, teammate] }))
  const lead = screen.getByRole('combobox', { name: /Change Lead.*Renamed lead/ })
  rerender(view(3, { ...props, users: [teammate] }))
  expect.soft(lead).toHaveTextContent('Add lead')
  expect.soft(lead).toHaveAccessibleName('Change Lead. Current value is none')
  await userEvent.click(lead)
  expect(lead).toHaveTextContent('Add lead')
  expect.soft(lead).toHaveAccessibleName('Change Lead. Current value is none')
  release()
  await userEvent.click(screen.getByRole('option', { name: /Teammate/ }))
  expect(onUpdate).toHaveBeenLastCalledWith(project.id, { leadId: teammate.id })
})
