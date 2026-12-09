import { describe, expect, it } from 'vitest'
import { makeBootstrap, makeIssue } from '@/test/fixtures'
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
  if (navigationAncestorJump(page.state)) return []
  const trail = navigationTrail(page.state, workspace)
  return issueBreadcrumbs(data, issue, trail.length ? trail : issueListContextPath(page.state, workspace)).map(crumb => crumb.label)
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
