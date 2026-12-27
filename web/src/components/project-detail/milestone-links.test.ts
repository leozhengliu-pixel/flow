import { expect, it } from 'vitest'
import { parseAppRoute, projectPath, projectSavedViewPath } from '@/lib/app-routes'
import { projectMilestoneLink } from './project-detail-helpers'

it.each([projectPath('work', { slugId: 'plan' }, 'requests'), projectSavedViewPath('work', 'plan', 'v1')])('copies the milestone issues from %s', path => {
  const before = location.href
  try {
    history.replaceState(null, '', path)
    const link = new URL(projectMilestoneLink('a&b'))
    expect(parseAppRoute(link.pathname)).toMatchObject({ kind: 'project', projectSlugId: 'plan', tab: 'issues' })
    expect(link.searchParams.get('projectMilestoneId')).toBe('a&b')
  } finally { history.replaceState(null, '', before) }
})
