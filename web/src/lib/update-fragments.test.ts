import { expect, it } from 'vitest'
import { headingLink, headingSlug } from '@/components/issue/editor/heading-links'
import { makeBootstrap, project } from '@/test/fixtures'
import type { ProjectUpdate } from '@/types/flow'
import { initiativePath, parseAppRoute, projectPath } from './app-routes'

it.each([projectPath, initiativePath])('leaves an Update heading on its overview', path => {
  const page = new URL(path('workspace', project), location.origin)
  const address = new URL(headingLink(headingSlug('Update plan'), page))
  expect(parseAppRoute(address.pathname, address.search, address.hash)).toMatchObject({ tab: 'overview' })
})

it('only selects a legacy update loaded under the linked project', () => {
  const data = makeBootstrap({ projects: [project], projectUpdates: { [project.id]: [{ id: 'older' } as ProjectUpdate] } })
  const path = projectPath('workspace', project)
  expect(parseAppRoute(path, '', '#update-older', data)).toMatchObject({ tab: 'activity', updateId: 'older' })
  expect(parseAppRoute(projectPath('workspace', { slugId: 'other' }), '', '#update-older', data)).toMatchObject({ tab: 'overview' })
})
