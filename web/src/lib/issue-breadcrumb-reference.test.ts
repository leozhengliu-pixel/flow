import { describe, expect, it } from 'vitest'
import { makeBootstrap, makeIssue, project } from '@/test/fixtures'
import { issueBreadcrumbs, issueListContextPath } from './issue-navigation-context'
import { navigationAncestorJump, navigationTrail, nextNavigationState } from './navigation-context'

// The reference header measured on a root > child > grandchild hierarchy (rows B1-F of the measurement table).
const workspace = 'workspace'
const root = makeIssue({ id: 'issue-a', identifier: 'TST-10', title: 'Root' })
const child = makeIssue({ id: 'issue-b', identifier: 'TST-11', title: 'Child', parentId: 'issue-a' })
const grand = makeIssue({ id: 'issue-c', identifier: 'TST-12', title: 'Grandchild', parentId: 'issue-b' })
const data = makeBootstrap({ savedViews: [], issues: [root, child, grand] })
const list = '/workspace/team/TST/all'
const path = (item: { identifier: string; title: string }) => `/workspace/issue/${item.identifier}/${item.title.toLowerCase()}`

type Page = { path: string; state: unknown }
const at = (target: string, state?: unknown): Page => ({ path: target, state })
/** Follows a link like `openIssue` does: through nextNavigationState with the options the click passes. */
function go(from: Page, to: string, explicit?: unknown): Page {
  const { pathname, search } = new URL(from.path, 'https://flow.invalid')
  return at(to, nextNavigationState({ pathname, search, hash: '', state: from.state }, to, explicit))
}
/** What the issue header draws before the issue title, as the page wires it (issue-header.tsx + App.tsx). */
function header(page: Page, issue: typeof root): string[] {
  return crumbs(data, page, issue).map(crumb => crumb.label)
}
function crumbs(source: typeof data, page: Page, issue: typeof root) {
  if (navigationAncestorJump(page.state)) return issueBreadcrumbs(source, issue, undefined)
  const trail = navigationTrail(page.state, workspace)
  return issueBreadcrumbs(source, issue, trail.length ? trail : issueListContextPath(page.state, workspace))
}
const parentLink = { issueAncestor: true }

describe('issue header breadcrumb matches the reference', () => {
  const onRoot = go(at(list), path(root), { issueSequence: ['issue-a'] })
  const onChild = go(onRoot, path(child))
  const onGrand = go(onChild, path(grand))

  it('B1: list -> root shows Team | Issues', () => expect(header(onRoot, root)).toEqual(['Test team', 'Issues']))
  it('B2: list -> root -> child shows Team | root', () => expect(header(onChild, child)).toEqual(['Test team', 'TST-10']))
  it('B3: the parent link back to the root shows no crumbs', () => {
    const up = go(onChild, path(root), parentLink)
    expect(header(up, root)).toEqual([])
    expect(navigationTrail(up.state, workspace)).toEqual([])
  })
  it('C: root opened by URL -> child shows root', () => expect(header(go(at(path(root)), path(child)), child)).toEqual(['TST-10']))
  it('D1: list -> root -> child -> grandchild drops the root: Team | child', () => expect(header(onGrand, grand)).toEqual(['Test team', 'TST-11']))
  it('D2: the parent link from the grandchild shows no crumbs', () => expect(header(go(onGrand, path(child), parentLink), child)).toEqual([]))
  it('D3: reloading the grandchild keeps the trail', () => {
    // A reload keeps the history entry's state; the canonical-slug replace keeps it too.
    expect(header(at(path(grand), onGrand.state), grand)).toEqual(['Test team', 'TST-11'])
    expect(header(go(onGrand, `${path(grand)}-renamed`), grand)).toEqual(['Test team', 'TST-11'])
  })
  it('E: grandchild opened by URL in a fresh tab shows no crumbs and no derived parent chain', () => expect(header(at(path(grand)), grand)).toEqual([]))
  it('F: root by URL -> child -> grandchild shows root | child', () => expect(header(go(go(at(path(root)), path(child)), path(grand)), grand)).toEqual(['TST-10', 'TST-11']))

  it('the cleared state survives a tab change and ends at the next issue link', () => {
    const up = go(onChild, path(root), parentLink)
    expect(header(go(up, `${path(root)}?tab=x`), root)).toEqual([])
    const down = go(up, path(child))
    expect(navigationAncestorJump(down.state)).toBe(false)
    expect(header(down, child)).toEqual(['TST-10'])
  })
})

// The same hierarchy with every issue in a project (the reference, measured with a root > child > grandchild
// in "Flow parity project"): the project crumb stands in wherever no list origin is kept.
describe('issue header breadcrumb for issues in a project matches the reference', () => {
  const inProject = (item: typeof root) => ({ ...item, project })
  const pRoot = inProject(root), pChild = inProject(child), pGrand = inProject(grand)
  const pData = makeBootstrap({ savedViews: [], issues: [pRoot, pChild, pGrand], projects: [project] })
  const labels = (page: Page, issue: typeof root) => crumbs(pData, page, issue).map(crumb => crumb.label)
  const projectList = `/workspace/project/${project.slugId ?? 'project-one'}/issues`
  const open = (from: Page, item: typeof root, explicit?: unknown) => go(from, path(item), explicit)

  it('direct URL shows the project crumb', () => expect(labels(at(path(pRoot)), pRoot)).toEqual([project.name]))
  it('the parent link keeps the project crumb and drops the trail', () => {
    const fromList = open(open(open(at(list), pRoot), pChild), pRoot, parentLink)
    expect(labels(fromList, pRoot)).toEqual([project.name])
    expect(labels(open(open(at(path(pGrand)), pChild, parentLink), pGrand), pGrand)).toEqual([project.name, 'TST-11'])
  })
  it('a child opened from a root that was opened by URL follows the project crumb with its parent', () => {
    const page = open(at(path(pRoot)), pChild)
    expect(labels(page, pChild)).toEqual([project.name, 'TST-10'])
    expect(crumbs(pData, page, pChild)[0].compact).toBeUndefined()
  })
  it('a third level shows the project crumb icon-only before both parents', () => {
    const page = open(open(at(path(pRoot)), pChild), pGrand)
    const shown = crumbs(pData, page, pGrand)
    expect(shown.map(crumb => crumb.label)).toEqual([project.name, 'TST-10', 'TST-11'])
    expect(shown[0].compact).toBe(true)
  })
  it('a child opened after the parent link starts from the project crumb again', () => {
    const up = open(open(at(path(pRoot)), pChild), pRoot, parentLink)
    expect(labels(open(up, pChild), pChild)).toEqual([project.name, 'TST-10'])
  })
  it('from the team list the list origin wins over the project', () => {
    const onRoot = go(at(list), path(pRoot), { issueSequence: ['issue-a'] })
    expect(labels(onRoot, pRoot)).toEqual(['Test team', 'Issues'])
    expect(labels(open(onRoot, pChild), pChild)).toEqual(['Test team', 'TST-10'])
  })
  it('from the project issue list the crumbs keep the project, then collapse to its first and last', () => {
    const onRoot = go(at(projectList), path(pRoot))
    expect(labels(onRoot, pRoot)).toEqual([project.name])
    const onChild = open(onRoot, pChild)
    expect(labels(onChild, pChild)).toEqual([project.name, 'TST-10'])
    expect(labels(open(onChild, pGrand), pGrand)).toEqual([project.name, 'TST-11'])
  })
})
