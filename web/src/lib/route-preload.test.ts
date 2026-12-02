import { describe, expect, it, vi } from 'vitest'
import { parseAppRoute } from './app-routes'
import { clientNavigationTarget, pagesForRoute, preloadRoute } from './route-preload'
import * as pages from './route-pages'

describe('route preloading', () => {
  it.each([
    ['/acme/my-issues/assigned', 'MyIssuesPage'], ['/acme/issues/all', 'IssueExplorerPage'],
    ['/acme/views/issues', 'ViewsPage'], ['/acme/views/projects/new', 'ProjectsPage'],
    ['/acme/team/ENG/views/issues/new', 'IssueExplorerPage'], ['/acme/projects/all', 'ProjectsPage'],
    ['/acme/settings/account/security', 'SettingsPage'], ['/acme/inbox', 'InboxAppPage'],
    ['/acme/documents', 'TeamOverviewPage'], ['/acme/teams', 'WorkspaceDirectoryPage'],
    ['/acme/members', 'WorkspaceDirectoryPage'], ['/acme/reviews', 'ReviewsPage'],
    ['/acme/initiatives', 'InitiativesPage'], ['/acme/agent', 'AgentPage'],
  ])('maps %s to the module rendered by the route', (path, module) => {
    expect(pagesForRoute(parseAppRoute(path, ''))).toContain(module)
  })
  it.each([
    ['/acme/team/ENG/overview', ['TeamOverviewPage']],
    ['/acme/team/ENG/documents', ['TeamOverviewPage']],
    ['/acme/team/ENG/loops', ['TeamOverviewPage', 'LoopsDirectory']],
  ])('loads the Loops directory only on the team Loops route (%s)', (path, modules) => {
    expect(pagesForRoute(parseAppRoute(path, ''))).toEqual(modules)
  })
  it('keeps query parameters and cross-workspace routes', () => {
    const a = document.createElement('a'); a.href = '/other/issues/all?status=active'
    expect(clientNavigationTarget(a, new URL('http://localhost/acme/projects/all'))).toBe('/other/issues/all?status=active')
  })
  it.each(['https://example.com/acme/issues/all', 'mailto:hello@example.com', '/api/export', '/login', '#section', 'http://[invalid'])('leaves native destination %s alone', href => {
    const a = document.createElement('a'); a.setAttribute('href', href)
    expect(clientNavigationTarget(a, new URL('http://localhost/acme/projects/all'))).toBeUndefined()
  })
  it.each(['download', 'data-native-navigation'])('respects %s', attribute => {
    const a = document.createElement('a'); a.href = '/acme/issues/all'; a.setAttribute(attribute, '')
    expect(clientNavigationTarget(a, new URL('http://localhost/acme/projects/all'))).toBeUndefined()
  })
  it('respects new-tab targets', () => {
    const a = document.createElement('a'); a.href = '/acme/issues/all'; a.target = '_blank'
    expect(clientNavigationTarget(a, new URL('http://localhost/acme/projects/all'))).toBeUndefined()
  })
  it('preloads only the page for the requested route', async () => {
    const preload = vi.spyOn(pages.IssueExplorerPage, 'preload').mockResolvedValue()
    const other = vi.spyOn(pages.ProjectsPage, 'preload').mockResolvedValue()
    await preloadRoute('/acme/team/ENG/all')
    expect(preload).toHaveBeenCalledTimes(1)
    expect(other).not.toHaveBeenCalled()
    preload.mockRestore(); other.mockRestore()
  })
})
