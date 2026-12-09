import { describe, expect, it } from 'vitest'
import { makeBootstrap, makeIssue, project } from '@/test/fixtures'
import { issueBreadcrumbs, issueListContextPath, issueReturnPath } from './issue-navigation-context'
import { parseAppRoute, teamIssuesPath } from './app-routes'

describe('issue navigation context', () => {
  const issue = makeIssue()
  const data = makeBootstrap({ savedViews: [] })

  it('treats the reported team URL as a team route, not a personal route', () => {
    expect(parseAppRoute('/haier/team/HAI/all')).toEqual({ kind: 'team-issues', workspaceSlug: 'haier', teamKey: 'HAI', view: 'all' })
    expect(teamIssuesPath('haier', 'HAI')).toBe('/haier/team/HAI/all')
  })

  it('retains team context and filters even when the issue belongs to a project', () => {
    const path = '/workspace/team/TST/backlog?status=state-backlog'
    const linked = { ...issue, project }
    expect(issueReturnPath({ returnTo: path }, 'workspace', linked)).toBe(path)
    expect(issueBreadcrumbs(data, linked, path)).toEqual([
      { label: 'Test team', href: '/workspace/team/TST/overview', entity: true, team: expect.objectContaining({ color: expect.any(String) }) },
      { label: 'Issues', href: path },
    ])
  })

  it('shows only the project for an issue opened from a project opened from a projects list, linking back to the tab it came from', () => {
    const linked = { ...issue, project }
    const tab = '/workspace/project/project-one/issues?projectMilestoneId=milestone-1'
    const trail = ['/workspace/projects/all', tab]
    expect(issueReturnPath({ navigationTrail: trail, returnTo: tab }, 'workspace', linked)).toBe(tab)
    expect(issueBreadcrumbs(data, linked, trail)).toEqual([
      { label: 'Project one', href: tab, entity: true, project },
    ])
  })

  it('shows only the project crumb when the project page was itself opened directly', () => {
    expect(issueBreadcrumbs(data, issue, '/workspace/project/project-one/overview')).toEqual([
      { label: 'Project one', href: '/workspace/project/project-one/overview', entity: true, project },
    ])
    expect(issueBreadcrumbs(data, issue, ['/workspace/my-issues/assigned', '/workspace/project/project-one/issues'])).toEqual([
      { label: 'Project one', href: '/workspace/project/project-one/issues', entity: true, project },
    ])
  })

  it('shows the issue a sub-issue was opened from after the root crumb, collapsing the middle like the reference', () => {
    const parent = makeIssue({ id: 'issue-2', identifier: 'TST-2', title: 'Parent issue' })
    const withParent = { ...data, issues: [...data.issues, parent] }
    const parentPath = '/workspace/issue/TST-2/parent-issue'
    const parentCrumb = { label: 'TST-2', href: parentPath, entity: true, tooltip: 'Parent issue', issue: parent }
    expect(issueBreadcrumbs(withParent, issue, ['/workspace/projects/all', '/workspace/project/project-one/issues', parentPath])).toEqual([
      { label: 'Project one', href: '/workspace/project/project-one/issues', entity: true, project }, parentCrumb,
    ])
    expect(issueBreadcrumbs(withParent, issue, ['/workspace/project/project-one/issues', parentPath])).toEqual([
      { label: 'Project one', href: '/workspace/project/project-one/issues', entity: true, project }, parentCrumb,
    ])
    expect(issueBreadcrumbs(withParent, issue, ['/workspace/team/TST/all', parentPath])).toEqual([
      expect.objectContaining({ label: 'Test team', href: '/workspace/team/TST/overview' }), parentCrumb,
    ])
    expect(issueBreadcrumbs(withParent, issue, [parentPath])).toEqual([parentCrumb])
    // Esc and the last crumb go back to the parent.
    expect(issueReturnPath({ navigationTrail: ['/workspace/team/TST/all', parentPath] }, 'workspace', issue)).toBe(parentPath)
  })

  it('ignores trail entries for the issue itself (reloads, canonical slugs)', () => {
    expect(issueBreadcrumbs(data, issue, ['/workspace/team/TST/all', '/workspace/issue/TST-1/old-title'])).toEqual([
      expect.objectContaining({ label: 'Test team' }), { label: 'Issues', href: '/workspace/team/TST/all' },
    ])
    expect(issueReturnPath({ returnTo: '/workspace/issue/TST-1/old-title' }, 'workspace', issue)).toBe('/workspace/team/TST/all')
  })

  describe('ancestor chains read outermost first', () => {
    const root = makeIssue({ id: 'issue-a', identifier: 'TST-10', title: 'Root' })
    const child = makeIssue({ id: 'issue-b', identifier: 'TST-11', title: 'Child', parentId: 'issue-a' })
    const grand = makeIssue({ id: 'issue-c', identifier: 'TST-12', title: 'Grandchild', parentId: 'issue-b' })
    const great = makeIssue({ id: 'issue-d', identifier: 'TST-13', title: 'Great-grandchild', parentId: 'issue-c' })
    const chain = { ...data, issues: [root, child, grand, great] }
    const path = (item: { identifier: string; title: string }) => `/workspace/issue/${item.identifier}/${item.title.toLowerCase()}`
    const labels = (current: typeof root, trail: string[]) => issueBreadcrumbs(chain, current, trail).map(crumb => crumb.label)

    it('1 level: a direct child of a top-level issue shows the parent only', () => {
      expect(labels(child, [path(root)])).toEqual(['TST-10'])
    })

    it('2 levels: root before parent', () => {
      expect(labels(grand, [path(root), path(child)])).toEqual(['TST-10', 'TST-11'])
    })

    it('3 levels: the middle collapses, root stays before the parent', () => {
      expect(labels(great, [path(root), path(child), path(grand)])).toEqual(['TST-10', 'TST-12'])
      expect(labels(great, ['/workspace/team/TST/all', path(root), path(child), path(grand)])).toEqual(['Test team', 'TST-12'])
    })

    it('keeps a trail entry whose issue is not loaded', () => {
      const unloaded = '/workspace/issue/TST-99/elsewhere'
      expect(labels(child, [unloaded])).toEqual(['TST-99'])
      expect(labels(child, [unloaded, path(grand)])).toEqual(['TST-99'])
    })

    it('going up to a parent never puts the child it came from before it', () => {
      expect(labels(child, [path(grand)])).toEqual([])
      expect(labels(root, [path(child)])).toEqual([])
      expect(labels(child, [path(root), path(child), path(grand)])).toEqual(['TST-10'])
      expect(labels(child, ['/workspace/team/TST/all', path(grand)])).toEqual(['Test team', 'Issues'])
      expect(issueBreadcrumbs(chain, child, [path(grand)]).some(crumb => crumb.issue?.identifier === 'TST-12')).toBe(false)
    })
  })

  it('keeps personal navigation only for an actual personal list origin', () => {
    expect(issueBreadcrumbs(data, issue, '/workspace/my-issues/created')).toEqual([{ label: 'My issues', href: '/workspace/my-issues/created' }])
    expect(issueReturnPath(undefined, 'workspace', issue)).toBe('/workspace/team/TST/all')
    expect(issueBreadcrumbs(data, issue)).not.toContainEqual(expect.objectContaining({ label: 'My issues' }))
  })

  it('opened directly by URL, shows only the issue’s project (its overview), and nothing for an issue without one or in Triage', () => {
    expect(issueListContextPath(undefined, 'workspace')).toBeUndefined()
    expect(issueListContextPath({ returnTo: '/workspace/issue/TST-2/other' }, 'workspace')).toBeUndefined()
    expect(issueListContextPath({ returnTo: '/workspace/team/TST/all' }, 'workspace')).toBe('/workspace/team/TST/all')
    expect(issueBreadcrumbs(data, issue)).toEqual([])
    expect(issueBreadcrumbs(data, { ...issue, project }, undefined)).toEqual([
      { label: 'Project one', href: '/workspace/project/project-one/overview', entity: true, project },
    ])
    expect(issueBreadcrumbs(data, { ...issue, project }, ['/workspace/issue/TST-1/old-title'])).toEqual([
      expect.objectContaining({ label: 'Project one', href: '/workspace/project/project-one/overview' }),
    ])
    const triage = { ...data, teamSettings: { ...data.teamSettings, [issue.team.id]: { ...data.teamSettings?.[issue.team.id], triageEnabled: true } } }
    const inTriage = { ...issue, project, state: { ...issue.state, type: 'backlog' as const }, triagedAt: undefined }
    expect(issueBreadcrumbs(triage as typeof data, inTriage)).toEqual([])
  })

  it('rejects external, other-workspace and unknown return targets', () => {
    for (const returnTo of ['https://example.com', '//example.com', '/other/team/TST/all', '/workspace/../other/team/TST/all', '/workspace/missing']) {
      expect(issueReturnPath({ returnTo }, 'workspace', issue)).toBe('/workspace/team/TST/all')
    }
  })

  it('retains saved view names and return paths', () => {
    const saved = { id: 'view-1', slugId: 'planned-work', name: 'Planned work' } as BootstrapDataView
    expect(issueBreadcrumbs({ ...data, savedViews: [saved] }, issue, '/workspace/view/planned-work')).toEqual([{ label: 'Planned work', href: '/workspace/view/planned-work', entity: true }])
  })
})

type BootstrapDataView = ReturnType<typeof makeBootstrap>['savedViews'][number]
