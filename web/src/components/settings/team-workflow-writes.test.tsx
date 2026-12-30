import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { INTEGRATION_CATALOG } from '@/lib/integration-catalog'
import type { IntegrationConnection } from '@/types/flow'
import { makeBootstrap, viewer } from '@/test/fixtures'
import { TeamWorkflowSettings } from './team-workflow-settings'

const api = vi.hoisted(() => ({
  createEmailIntakeAddress: vi.fn(), upsertGitAutomation: vi.fn(), updateStructuredTeamSettings: vi.fn(),
}))
vi.mock('@/lib/api', async original => ({ ...await original<typeof import('@/lib/api')>(), ...api }))

const settings = { prAutomations: {}, releaseAutomations: [], autoCloseParents: false, autoCloseSubIssues: false, autoCloseStale: false, autoArchiveMonths: 6 }

function mount(connected = false) {
  vi.clearAllMocks()
  api.updateStructuredTeamSettings.mockResolvedValue(settings)
  const data = makeBootstrap({
    viewerRole: 'admin', teamMembers: [], emailIntakeAddresses: [], gitAutomationStates: [], targetBranches: [],
    integrationConnections: connected ? INTEGRATION_CATALOG.map(entry => ({ provider: entry.service, status: 'connected' } as IntegrationConnection)) : [],
  })
  render(<MemoryRouter><I18nProvider><TeamWorkflowSettings data={data} team={data.teams[0]} section="workflow" onNavigate={vi.fn()} onReload={async () => {}}/></I18nProvider></MemoryRouter>)
  return userEvent.setup()
}

it('checks the session after creating the team email address', async () => {
  const user = mount()
  api.createEmailIntakeAddress.mockImplementationOnce(async () => clearSessionCaches(viewer.id))
  await user.click(screen.getByLabelText('Enable issue creation by email'))
  expect(api.createEmailIntakeAddress).toHaveBeenCalledOnce()
  expect(api.updateStructuredTeamSettings).not.toHaveBeenCalled()
})

it('checks the session before applying a pull request automation', async () => {
  const user = mount(true)
  api.updateStructuredTeamSettings.mockImplementationOnce(async (teamId, patch) => {
    clearSessionCaches(viewer.id)
    return { teamId, ...settings, ...patch }
  })
  await user.click(screen.getByRole('combobox', { name: 'On PR open, move to…' }))
  await user.click(await screen.findByRole('option', { name: 'In progress' }))
  expect(api.updateStructuredTeamSettings).toHaveBeenCalledOnce()
  expect(api.upsertGitAutomation).not.toHaveBeenCalled()
})
