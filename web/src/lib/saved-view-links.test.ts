import { expect, it } from 'vitest'
import { agentEntityPath } from '@/components/agent/agent-entity-refs'
import { favoriteDescriptor } from '@/components/layout/sidebar'
import { makeBootstrap, project } from '@/test/fixtures'
import type { SavedView } from '@/types/flow'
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
  [{ ...view, resource: 'initiativeProjects', filters: [{ field: 'initiative', values: ['i1'] }] }, { kind: 'initiative', initiativeSlugId: 'i1', tab: 'view', viewId }],
] as [SavedView, Record<string, unknown>][])('opens $resource views from search, commands, favorites and agent chips', (saved, expected) => {
  const data = makeBootstrap({ projects: [project], savedViews: [saved], initiatives: [] })
  const result = { type: 'view' as const, title: saved.name, id: saved.id, score: 1 }
  const links = [
    searchResultLink(data, result),
    searchResultLink(data, { ...result, url: '/workspace/view/filtered' }),
    favoriteDescriptor(data, favorite, data.workspace.urlKey)?.href,
    agentEntityPath(data, { kind: 'view', view: saved }),
  ]
  for (const address of links) expect.soft(parseAppRoute(new URL(address!, location.origin).pathname)).toMatchObject(expected)
})
