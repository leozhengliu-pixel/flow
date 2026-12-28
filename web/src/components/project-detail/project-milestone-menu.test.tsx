import { act, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, project } from '@/test/fixtures'
import { setRuntimePreferences } from '@/lib/runtime-preferences'
import { ProjectDetailsSidebar } from './project-details-sidebar'

beforeEach(() => { localStorage.clear(); vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} }) })
afterEach(() => vi.unstubAllGlobals())

function renderSidebar(projectIssues: unknown[] = []) {
  const data = makeBootstrap()
  const current = { ...project, id: 'project-menu', lead: undefined, memberIds: [], initiatives: [], milestones: [{ id: 'milestone-alpha', projectId: 'project-menu', name: 'Alpha', description: '', createdAt: '2026-09-27T00:00:00.000Z', updatedAt: '2026-09-27T00:00:00.000Z' }], createdAt: '2026-09-27T00:00:00.000Z', updatedAt: '2026-09-27T00:00:00.000Z' } as typeof project
  render(<I18nProvider><ProjectDetailsSidebar
    initiatives={[]} integrationConnections={[]} labelGroups={[]} labels={[]}
    onConvertMilestone={vi.fn()} onCreateMilestone={vi.fn()} onDeleteMilestone={vi.fn()} onMoveMilestone={vi.fn()}
    onOpenIssueFilter={vi.fn()} onOpenMilestoneIssues={vi.fn()} onReorderMilestones={vi.fn()} onTabChange={vi.fn()}
    onUpdate={vi.fn().mockResolvedValue(undefined)} onUpdateProject={vi.fn().mockResolvedValue(current)} onUpdateMilestone={vi.fn()}
    project={current} projectIssues={projectIssues as never} projectRelations={[]} projects={[current]} projectStatuses={[current.status]} projectUpdates={[]}
    teams={data.teams} users={data.users} viewer={data.viewer}
  /></I18nProvider>)
}

it('matches the reference app milestone actions with a type-to-filter search', async () => {
  const user = userEvent.setup()
  renderSidebar()
  await user.click(screen.getByRole('button', { name: 'Alpha actions' }))
  const menu = await screen.findByRole('menu')
  const filter = within(menu).getByRole('textbox', { name: 'Filter milestone actions' })
  // The reference app keeps the filter input visually hidden until you type.
  expect(filter.closest('.project-action-menu__search')).toHaveClass('is-hidden')
  const labels = within(menu).getAllByRole('menuitem').map(item => item.textContent?.replace(/⌘ ⌫$|▶$/, ''))
  // The reference app's menu for a milestone without issues has no "Open milestone issues" row.
  expect(labels).toEqual(['Edit…', 'Set target date…', 'Copy', 'Move milestone to', 'Convert to project', 'Delete'])
  expect(within(menu).getAllByRole('separator')).toHaveLength(2)
  expect(within(menu).getByRole('menuitem', { name: /Delete/ })).not.toHaveClass('is-danger')
  expect(menu).not.toHaveTextContent('No date')
  expect(menu).not.toHaveTextContent('Edit target date')

  await user.type(filter, 'conv')
  expect(within(menu).getAllByRole('menuitem').map(item => item.textContent)).toEqual(['Convert to project'])
  expect(within(menu).queryByRole('separator')).toBeNull()
  await user.clear(filter)
  await user.type(filter, 'zzz')
  expect(within(menu).queryAllByRole('menuitem')).toHaveLength(0)
  expect(within(menu).getByText('No results')).toBeVisible()
})

it('offers Open milestone issues first once the milestone has issues', async () => {
  const user = userEvent.setup()
  const data = makeBootstrap()
  renderSidebar([{ ...data.issues[0], projectId: 'project-menu', projectMilestoneId: 'milestone-alpha' }])
  await user.click(screen.getByRole('button', { name: 'Alpha actions' }))
  const menu = await screen.findByRole('menu')
  expect(within(menu).getAllByRole('menuitem')[0]).toHaveTextContent('Open milestone issues')
})

it('starts the milestone target calendar on the chosen weekday', async () => {
  const user = userEvent.setup()
  setRuntimePreferences({ firstDay: 'Friday' })
  try {
    renderSidebar()
    await user.click(screen.getByRole('button', { name: 'Alpha actions' }))
    await user.click(await screen.findByRole('menuitem', { name: /Set target date/ }))
    const dialog = within(await screen.findByRole('dialog'))
    for (const grid of dialog.getAllByRole('grid')) {
      expect(within(grid).getAllByRole('columnheader')[0]).toHaveTextContent('Fr')
      const cells = within(grid).getAllByRole('gridcell', { hidden: true })
      expect(cells.filter((_, i) => i % 7 === 0).find(cell => cell.textContent)).toHaveAccessibleName(/^Friday/)
    }
  } finally { act(() => setRuntimePreferences({})) }
})
