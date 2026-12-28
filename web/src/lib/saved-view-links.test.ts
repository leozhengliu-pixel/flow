import { buildEntityDirectory } from '@/store/entity-directory'
import { navigationOptions } from '@/components/command/navigation-commands'
import { expect, it, vi } from 'vitest'
import { agentEntityPath } from '@/components/agent/agent-entity-refs'
import { favoriteDescriptor } from '@/components/layout/sidebar'
import { makeBootstrap, project } from '@/test/fixtures'
import type { Initiative, SavedView } from '@/types/flow'
import { parseAppRoute } from './app-routes'
import { searchResultLink } from './search-result-link'

const view: SavedView = {
  id: 'view-1', slugId: 'filtered', name: 'Filtered', description: '', scope: 'workspace',
  view: 'all', filters: [], display: {}, createdAt: '', updatedAt: '',
}
const viewId = view.slugId
const favorite = { id: 'favorite', userId: 'user-1', position: 1, createdAt: '', resourceType: 'view', resourceId: view.id }

it.each([
  [{ ...view, resource: 'projects', scope: 'team', teamId: 'team-1' }, { kind: 'team-projects-saved-view', teamKey: 'TST', viewId }],
  [{ ...view, resource: 'issues', projectId: project.id }, { kind: 'project-saved-view', projectSlugId: project.slugId, viewId }],
  [{ ...view, resource: 'pulse' }, { kind: 'pulse', viewId: view.id }],
  [{ ...view, resource: 'initiativeProjects', filters: [{ field: 'initiative', values: ['i1'] }] }, { kind: 'initiative', initiativeSlugId: 'i1', tab: 'view', viewId: view.id }],
] as [SavedView, Record<string, unknown>][])('opens $resource views from search, commands, favorites and agent chips', (saved, expected) => {
  const data = makeBootstrap({ projects: [project], savedViews: [saved], initiatives: [{ id: 'i1', slugId: 'i1' } as Initiative] })
  const result = { type: 'view' as const, title: saved.name, id: saved.id, score: 1 }
  const views = buildEntityDirectory(data).savedView
  const scan = vi.spyOn(data.savedViews, 'find')
  const navigate = vi.fn()
  navigationOptions(data, { id: 'viewOpen', label: 'Open view' }, [], navigate, vi.fn())[0].select?.()
  const links = [
    navigate.mock.lastCall?.[0],
    searchResultLink(data, result, views),
    searchResultLink(data, { ...result, url: '/workspace/view/filtered' }, views),
    agentEntityPath(data, { kind: 'view', view: saved }),
  ]
  expect(scan).not.toHaveBeenCalled()
  links.push(favoriteDescriptor(data, favorite, data.workspace.urlKey)?.href)
  for (const address of links) expect.soft(parseAppRoute(new URL(address!, location.origin).pathname)).toMatchObject(expected)
})

it.each(['null', '{}', '[{"field":"initiative","values":["missing"]}]'])('keeps a generic favorite when initiative filters are %s', raw => {
  const saved: SavedView = { ...view, resource: 'initiativeProjects', filters: JSON.parse(raw) }
  const data = makeBootstrap({ savedViews: [saved] })
  const href = favoriteDescriptor(data, favorite, data.workspace.urlKey)?.href
  expect(parseAppRoute(new URL(href!, location.origin).pathname)).toMatchObject({ kind: 'workspace-saved-view', viewId })
})
