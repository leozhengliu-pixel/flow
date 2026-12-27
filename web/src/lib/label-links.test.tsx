import { I18nProvider } from '@/i18n/i18n'
import { render, screen } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { agentEntityPath } from '@/components/agent/agent-entity-refs'
import { WorkspaceSecondaryPage } from '@/components/workspace/workspace-secondary-page'
import { makeBootstrap, project } from '@/test/fixtures'
import { parseAppRoute } from './app-routes'

const label = { id: 'chosen', name: 'Stage', scope: 'team-2', color: '#123456', resourceType: 'project' as const }
const data = makeBootstrap({
  labels: [{ ...label, id: 'other', scope: 'team-1' }, label],
  projects: [{ ...project, labelIds: [label.id] }],
})

it('shows the missing label state when a linked label has gone', () => {
  const address = agentEntityPath(data, { kind: 'label', label: { ...label, name: 'Gone', id: 'gone' } })
  const route = parseAppRoute(address)
  if (route.kind !== 'label') throw Error(address)
  render(<I18nProvider><WorkspaceSecondaryPage {...route} data={data} onNavigate={vi.fn()} onReload={vi.fn()} /></I18nProvider>)
  expect(screen.getByText('Label not found')).toBeInTheDocument()
})
