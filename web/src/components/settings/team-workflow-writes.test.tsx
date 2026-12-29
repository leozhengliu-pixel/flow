import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { makeBootstrap, viewer } from '@/test/fixtures'
import { TeamWorkflowSettings } from './team-workflow-settings'

const api = vi.hoisted(() => ({
  createEmailIntakeAddress: vi.fn(), updateStructuredTeamSettings: vi.fn(),
}))
vi.mock('@/lib/api', async original => ({ ...await original<typeof import('@/lib/api')>(), ...api }))

function mount() {
  vi.clearAllMocks()
  api.updateStructuredTeamSettings.mockImplementation(async (teamId, patch) => ({ teamId, prAutomations: {}, releaseAutomations: [], ...patch }))
  const data = makeBootstrap({
    viewerRole: 'admin', teamMembers: [], emailIntakeAddresses: [], gitAutomationStates: [], targetBranches: [],
    integrationConnections: [],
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
