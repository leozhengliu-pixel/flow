import { myIssuesPath, parseAppRoute, projectPath, teamHomePath, teamIssuesPath } from './app-routes'
import type { BootstrapData, Issue, Project } from '@/types/flow'
import { isIssueInTriage } from '@/components/triage/triage-model'
import { findBySlugRef } from './resource-slug'
import { navigationReturnPath, navigationTrail, workspacePath } from './navigation-context'

/** `team` / `project`: the crumb is drawn with that entity's icon like the reference header.
 * `issue`: an issue page this one was opened from (shown as its identifier, its title in a tooltip).
 * `tooltip`: hover label (the reference titles "Projects" as "All projects"). */
export interface IssueBreadcrumb { label: string; href: string; entity?: boolean; tooltip?: string; team?: { color?: string; icon?: string }; project?: Project; issue?: Pick<Issue, 'identifier' | 'title'>
  /** The project crumb of an issue page that started the trail (no list origin): drawn icon-only when issue crumbs follow it. */
  origin?: boolean; compact?: boolean }

/** The list (or other page) the issue was opened from, or undefined when it was opened directly by URL
 * or from another issue: the reference header then shows only "<ID> <title>", no "Team › Issues". */
export function issueListContextPath(state: unknown, workspace: string): string | undefined {
  const value = workspacePath(navigationReturnPath(state, workspace, ''), workspace)
  if (!value) return undefined
  const url = new URL(value, 'https://flow.invalid')
  const route = parseAppRoute(url.pathname, url.search)
  return 'workspaceSlug' in route && route.workspaceSlug === workspace && route.kind !== 'issue' && route.kind !== 'not-found' ? value : undefined
}

/** Where Esc / the last crumb leads: the page the issue was opened from — a list, a project, or the issue
 * (e.g. the parent) it was opened from — else the issue's team list. */
export function issueReturnPath(state: unknown, workspace: string, issue?: Issue) {
  return issueListContextPath(state, workspace) ?? previousIssuePath(state, workspace, issue) ?? (issue ? teamIssuesPath(workspace, issue.team.key) : myIssuesPath(workspace))
}

function previousIssuePath(state: unknown, workspace: string, issue?: Issue) {
  const value = navigationTrail(state, workspace).at(-1)
  if (!value) return
  const route = parseAppRoute(new URL(value, 'https://flow.invalid').pathname)
  return route.kind === 'issue' && route.identifier.toUpperCase() !== issue?.identifier.toUpperCase() ? value : undefined
}

/**
 * The issue header shows the breadcrumb of the page the issue was opened from, then the issue:
 * - from a project (any tab): `◆ Project › ID title`, the project crumb linking back to the tab the issue came
 *   from (a "Projects" crumb the project page itself showed is not carried over);
 * - from another issue (a sub-issue opened from its parent): that issue's root crumb, then its identifier;
 * - from a list: the list's crumbs (`Team › Issues`, `My issues`, …).
 * More than two crumbs collapse to the first and the last (`◆ Project › FLO-29 › FLO-31`).
 * `context` is the navigation trail (oldest first) or, for older callers, just the list path.
 * Opened directly by URL or by its parent link, an issue in a project shows that project's crumb (its overview)
 * and a sub-issue opened from it then follows the project crumb with its parent; any other issue, and an issue
 * still in Triage, shows no crumbs before the issue.
 */
export function issueBreadcrumbs(data: BootstrapData, issue: Issue, context?: string | string[]): IssueBreadcrumb[] {
  const workspace = data.workspace.urlKey
  const trail = (Array.isArray(context) ? context : context ? [context] : [])
    .map(path => workspacePath(path, workspace)).filter((path): path is string => Boolean(path))
  const current = issue.identifier.toUpperCase()
  // A trail entry for this very issue (a reload, a canonical slug) is not an ancestor, and neither is a
  // descendant it was left from (the parent link of a sub-issue): that would put the child before its parent.
  const keep = trail.filter(path => { const id = issueRouteIdentifier(path); return !id || id !== current && !isDescendantOf(data, issue, id) })
  trail.splice(0, trail.length, ...keep)
  const crumbs = trail.length ? trailCrumbs(data, issue, trail) : directCrumbs(data, issue)
  // The project crumb standing in for a list origin sits in front of the collapse: the reference shows it
  // next to the trail's first and last issue, and draws only its icon once three crumbs are shown.
  const origin = crumbs.filter(crumb => crumb.origin)
  const rest = crumbs.filter(crumb => !crumb.origin)
  const trimmed = rest.length > 2 ? [rest[0], rest.at(-1)!] : rest
  return origin.length && origin.length + trimmed.length > 2 ? [...origin.map(crumb => ({ ...crumb, compact: true })), ...trimmed] : [...origin, ...trimmed]
}

/** Whether the loaded issue `identifier` sits below `issue`: its parent links, walked upward, reach `issue`.
 * Only trail entries are looked up, so the cost is the trail length times the hierarchy depth; an issue that is not loaded is kept. */
function isDescendantOf(data: BootstrapData, issue: Issue, identifier: string): boolean {
  const start = data.issues.find(item => item.identifier.toUpperCase() === identifier)
  const seen = new Set<string>()
  for (let parentId = start?.parentId; parentId && !seen.has(parentId); parentId = data.issues.find(item => item.id === parentId)?.parentId) {
    if (parentId === issue.id) return true
    seen.add(parentId)
  }
  return false
}

function directCrumbs(data: BootstrapData, issue: Issue): IssueBreadcrumb[] {
  if (!issue.project || isIssueInTriage(issue, data.teamSettings)) return []
  const project = data.projects.find(item => item.id === issue.project?.id)
  return project ? [{ label: project.name, href: projectPath(data.workspace.urlKey, project), entity: true, project }] : []
}

function issueRouteIdentifier(path: string) {
  const route = parseAppRoute(new URL(path, 'https://flow.invalid').pathname)
  return route.kind === 'issue' ? route.identifier.toUpperCase() : undefined
}

function trailCrumbs(data: BootstrapData, issue: Issue, trail: string[]): IssueBreadcrumb[] {
  const href = trail.at(-1)
  if (!href) return []
  const url = new URL(href, 'https://flow.invalid')
  const route = parseAppRoute(url.pathname, url.search)
  if (route.kind === 'issue') {
    const source = data.issues.find(item => item.identifier.toUpperCase() === route.identifier.toUpperCase())
    // The first issue of a trail has no list behind it: an issue of a project then starts the trail with its project.
    const before = trail.length > 1 ? trailCrumbs(data, issue, trail.slice(0, -1)) : source ? directCrumbs(data, source).map(crumb => ({ ...crumb, origin: true })) : []
    return [...before, { label: source?.identifier ?? route.identifier.toUpperCase(), href, entity: true, tooltip: source?.title, issue: source }]
  }
  if (route.kind === 'project') {
    const project = findBySlugRef(data.projects, route.projectSlugId)
    if (project) return [{ label: project.name, href, entity: true, project }]
  }
  return listCrumbs(data, issue, href, route)
}

function listCrumbs(data: BootstrapData, issue: Issue, href: string, route: ReturnType<typeof parseAppRoute>): IssueBreadcrumb[] {
  const workspace = data.workspace.urlKey
  const fallback = teamIssuesPath(workspace, issue.team.key)
  if (route.kind === 'team-issues' || route.kind === 'team-board' || route.kind === 'team-triage') {
    const team = data.teams.find(team => team.key.toLowerCase() === route.teamKey.toLowerCase()) ?? issue.team
    return [{ label: team.name, href: teamHomePath(workspace, team.key), entity: true, team: { color: team.color, icon: team.icon } }, { label: route.kind === 'team-triage' ? 'Triage' : 'Issues', href }]
  }
  if (route.kind === 'my-issues') return [{ label: 'My issues', href }]
  if (route.kind === 'inbox') return [{ label: 'Inbox', href }]
  if (route.kind === 'search') return [{ label: 'Search', href }]
  if (route.kind === 'workspace-issues') return [{ label: 'Issues', href }]
  if (route.kind === 'cycle' || route.kind === 'cycle-upcoming' || route.kind === 'team-cycles') {
    const team = data.teams.find(team => team.key.toLowerCase() === route.teamKey.toLowerCase()) ?? issue.team
    const cycle = route.kind === 'cycle' ? data.cycles.find(cycle =>
      cycle.teamId === team.id && (String(cycle.number) === route.cycleId || cycle.id === route.cycleId || route.cycleId === 'active' && cycle.status === 'current')) : undefined
    return [{ label: team.name, href: teamHomePath(workspace, team.key), entity: true, team: { color: team.color, icon: team.icon } }, { label: cycle?.name || 'Cycles', href, entity: Boolean(cycle?.name) }]
  }
  if (route.kind === 'team-archive') return [{ label: 'Archive', href }]
  if (route.kind === 'customer') {
    const customer = data.customers.find(customer => route.customerSlugId.endsWith(customer.id.slice(-12)))
    if (customer) return [{ label: customer.name, href, entity: true }]
  }
  if (route.kind === 'review') {
    const review = data.reviews.find(review => review.slugId === route.reviewSlug)
    if (review) return [{ label: review.title, href, entity: true }]
  }
  if (route.kind === 'member-profile') {
    const user = data.users.find(user => user.name === route.username || user.id === route.username)
    if (user) return [{ label: user.displayName, href, entity: true }]
  }
  if (route.kind === 'release') {
    const release = data.releases.find(release => release.slugId === route.releaseSlug || release.id === route.releaseSlug)
    if (release) return [{ label: release.name, href, entity: true }]
  }
  if (route.kind === 'document') {
    const document = data.documents.find(document => document.slugId === route.documentSlugId)
    if (document) return [{ label: document.title, href, entity: true }]
  }
  if (route.kind === 'workspace-saved-view' || route.kind === 'team-saved-view' || route.kind === 'project-saved-view') {
    const view = data.savedViews.find(view => view.id === route.viewId || view.slugId === route.viewId)
    if (view) return [{ label: view.name, href, entity: true }]
  }
  return [{ label: issue.team.name, href: teamHomePath(workspace, issue.team.key), entity: true }, { label: 'Issues', href: fallback }]
}
