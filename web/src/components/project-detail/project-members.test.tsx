import type { ComponentProps } from 'react'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { PeopleProvider } from '@/components/property/people-provider'
import { TooltipProvider } from '@/components/ui/tooltip'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, project, teammate, viewer } from '@/test/fixtures'
import { ProjectOverview } from './project-overview'
import { ProjectDetailsSidebar } from './project-details-sidebar'

vi.mock('@/components/issue/issue-description-editor', () => ({ IssueDescriptionEditor: () => null }))

it.each(['overview', 'sidebar', 'more'])('checks current workspace membership in the %s project menu', async surface => {
  const user = userEvent.setup()
  const save = vi.fn().mockResolvedValue(undefined)
  const former = { ...teammate, id: 'former', displayName: 'Former', active: false }
  const users = [viewer, teammate, former]
  const props = { ...makeBootstrap(), users, viewer, project: { ...project, createdAt: '2026-09-27T00:00:00.000Z', updatedAt: '2026-09-27T00:00:00.000Z', memberIds: surface === 'more' ? [] : [former.id], milestones: [], resources: [] },
    projectIssues: [], projectUpdates: [], projectStatuses: [project.status], projectRelations: [], save, onUpdate: save,
    onTabChange: vi.fn(), integrationConnections: [] } as unknown as ComponentProps<typeof ProjectOverview> & ComponentProps<typeof ProjectDetailsSidebar>
  const view = (suspended: boolean) => <I18nProvider><TooltipProvider>
    <PeopleProvider users={users} members={[former, ...(suspended ? [teammate] : [])].map(user => ({ user, status: 'suspended', role: 'member', joinedAt: '' }))}>
      {surface === 'sidebar' ? <ProjectDetailsSidebar {...props}/> : <ProjectOverview {...props}/>}
    </PeopleProvider>
  </TooltipProvider></I18nProvider>
  const { rerender } = render(view(false))
  if (surface === 'more') {
    await user.click(screen.getByRole('button', { name: 'More project properties' }))
    await user.hover(screen.getByRole('menuitem', { name: /Members/ }))
  } else await user.click(screen.getByRole('combobox', { name: /Change Members/ }))
  const choice = () => screen.getByRole('option', { name: /Teammate/ })
  expect(await screen.findByRole('option', { name: /Teammate/ })).toBeEnabled()
  rerender(view(true))
  await user.click(choice())
  expect(save).not.toHaveBeenCalled()
  expect(choice()).toBeDisabled()
  const existing = screen.getByRole('option', { name: /Former/ })
  expect(existing).not.toHaveTextContent('Invited')
  if (surface === 'more') expect(existing).toBeDisabled()
  else {
    await user.click(existing)
    expect(save).toHaveBeenCalledWith({ memberIds: [] })
  }
})

it('clears a suspended lead selected through More properties', async () => {
  const user = userEvent.setup()
  const save = vi.fn().mockResolvedValue(undefined)
  const lead = { ...teammate, active: false }
  const users = [viewer, lead]
  const props = { ...makeBootstrap(), users, viewer, project: { ...project, lead, memberIds: [], milestones: [], resources: [] },
    projectIssues: [], projectUpdates: [], projectStatuses: [project.status], projectRelations: [], save, onUpdate: save,
    onTabChange: vi.fn(), integrationConnections: [] } as unknown as ComponentProps<typeof ProjectOverview>
  render(<I18nProvider><TooltipProvider>
    <PeopleProvider users={users} members={[{ user: lead, status: 'suspended', role: 'member', joinedAt: '' }]}>
      <ProjectOverview {...props}/>
    </PeopleProvider>
  </TooltipProvider></I18nProvider>)
  await user.click(screen.getByRole('button', { name: 'More project properties' }))
  await user.hover(screen.getByRole('menuitem', { name: /Members/ }))
  await user.click(await screen.findByRole('option', { name: /Teammate/ }))
  expect(save).toHaveBeenCalledWith({ memberIds: [], leadId: '' })
})
