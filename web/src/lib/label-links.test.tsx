import { I18nProvider } from '@/i18n/i18n'
import { render, screen } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { agentEntityPath, parseAgentEntityUrl } from '@/components/agent/agent-entity-refs'
import { favoriteDescriptor } from '@/components/layout/sidebar'
import { WorkspaceSecondaryPage } from '@/components/workspace/workspace-secondary-page'
import { makeBootstrap, project } from '@/test/fixtures'
import { parseAppRoute } from './app-routes'

const label = { id: 'chosen', name: 'Stage', scope: 'team-2', color: '#123456', resourceType: 'project' as const }
const data = makeBootstrap({
  labels: [{ ...label, id: 'other', scope: 'team-1' }, label],
  projects: [{ ...project, labelIds: [label.id] }],
})

it('opens the label selected in favorites', () => {
  const favorite = { id: 'f', userId: 'user-1', position: 1, createdAt: '', resourceType: 'label', resourceId: label.id }
  const address = favoriteDescriptor(data, favorite, data.workspace.urlKey)!.href
  expect(parseAppRoute(address)).toMatchObject({ kind: 'label', resourceType: 'project', resourceId: label.id })
})

it('opens a label chip in its own team when names repeat', () => {
  const address = agentEntityPath(data, { kind: 'label', label })
  expect(parseAgentEntityUrl(address, data)?.id).toBe(label.id)
  const route = parseAppRoute(address)
  if (route.kind !== 'label') throw Error(address)
  render(<I18nProvider><WorkspaceSecondaryPage {...route} data={data} onNavigate={vi.fn()} onReload={vi.fn()} /></I18nProvider>)
  expect(screen.getByText(project.name)).toBeInTheDocument()
})

it('shows the missing label state when a linked label has gone', () => {
  const address = agentEntityPath(data, { kind: 'label', label: { ...label, name: 'Gone', id: 'gone' } })
  const route = parseAppRoute(address)
  if (route.kind !== 'label') throw Error(address)
  render(<I18nProvider><WorkspaceSecondaryPage {...route} data={data} onNavigate={vi.fn()} onReload={vi.fn()} /></I18nProvider>)
  expect(screen.getByText('Label not found')).toBeInTheDocument()
})
