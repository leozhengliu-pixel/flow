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

it.each(['Workspace', 'team-1'])('uses the short name for a unique %s label in its resource', scope => {
  const only = { ...label, scope }
  const directory = makeBootstrap({ labels: [only, { ...label, resourceType: 'issue', id: 'issue' }] })
  const address = agentEntityPath(directory, { kind: 'label', label: only })
  expect(address).toBe('/workspace/project-label/Stage')
  expect(parseAgentEntityUrl(address, directory)?.id).toBe(only.id)
})

it('opens the workspace label from an older name link and each duplicate from its own chip', () => {
  const workspace = { ...label, scope: 'Workspace', id: 'workspace' }
  const directory = makeBootstrap({ labels: [label, workspace] })
  expect(parseAgentEntityUrl('/workspace/project-label/Stage', directory)?.id).toBe(workspace.id)
  for (const item of directory.labels) {
    expect(parseAgentEntityUrl(agentEntityPath(directory, { kind: 'label', label: item }), directory)?.id).toBe(item.id)
  }
})

it.each(['.', '..'])('keeps %s as a label name through browser navigation', name => {
  const only = { ...label, name }
  const directory = makeBootstrap({ labels: [only] })
  const href = new URL(agentEntityPath(directory, { kind: 'label', label: only }), location.origin)
  expect(parseAppRoute(href.pathname)).toMatchObject({ kind: 'label', resourceName: name })
  expect(parseAgentEntityUrl(href.pathname, directory)?.id).toBe(only.id)
})
