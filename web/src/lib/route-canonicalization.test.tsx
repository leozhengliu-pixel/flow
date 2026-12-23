import { act, fireEvent, render, screen } from '@testing-library/react'
import { Suspense, useEffect, useState } from 'react'
import { createBrowserRouter, RouterProvider, useLocation } from 'react-router-dom'
import { describe, expect, it, onTestFinished, vi } from 'vitest'
import { useRouteNavigation } from '@/hooks/use-route-navigation'
import { makeBootstrap, viewer } from '@/test/fixtures'
import type { FlowDocument } from '@/types/flow'
import { canCanonicalizeRoute, documentPath, issuePath, parseAppRoute } from './app-routes'
import { withCreatedDocument } from './confirmed-write'

vi.mock('@/lib/route-preload', async importOriginal => ({
  ...await importOriginal<typeof import('@/lib/route-preload')>(),
  preloadRoute: vi.fn().mockResolvedValue(undefined),
}))

const short = '/workspace/issue/TST-1'
const full = short + '/test-issue'
const projects = '/workspace/projects/all'
const created: FlowDocument = {
  id: 'doc-1', slugId: 'untitled-1', title: '', content: '', issueId: 'issue-1', creator: viewer,
  teamIds: ['team-1'], projectIds: [], subscriberIds: [], revisions: [], favorite: false,
  createdAt: '2026-12-02T00:00:00Z', updatedAt: '2026-12-02T00:00:00Z',
}

function mount(holdTransition = false) {
  let release!: () => void
  const pending = new Promise<void>(resolve => { release = resolve })

  function Page() {
    const [data, setData] = useState(() => makeBootstrap({ documents: [] }))
    const location = useLocation()
    const navigateTo = useRouteNavigation()
    const workspace = data.workspace.urlKey
    useEffect(() => {
      const route = parseAppRoute(location.pathname, location.search)
      if (!canCanonicalizeRoute(route, workspace, location, window.location) || route.kind !== 'issue') return
      const canonical = issuePath(workspace, data.issues[0])
      if (location.pathname !== canonical) navigateTo(canonical + location.search + location.hash, { replace: true, state: location.state })
    }, [data, location, navigateTo, workspace])

    // Let history advance while the short issue page is still committed.
    const address = location.pathname + location.search + location.hash
    if (holdTransition && address !== short) throw pending
    return <>
      <output>{address}</output>
      <button onClick={() => {
        setData(current => withCreatedDocument(current, created))
        navigateTo(documentPath(workspace, created))
      }}>Add document</button>
      <a href={projects}>Projects</a>
      <a href={short + '?tab=activity#comment'}>Activity</a>
      <button onClick={() => setData({ ...data })}>Refresh</button>
      <button onClick={() => setData({ ...data, issues: [{ ...data.issues[0], title: '完成 50%' }] })}>Rename</button>
    </>
  }

  window.history.replaceState(null, '', short)
  const router = createBrowserRouter([{ path: '*', element: <Page /> }])
  const replacements: string[] = []
  router.subscribe(state => {
    if (state.historyAction === 'REPLACE') replacements.push(state.location.pathname)
  })
  onTestFinished(() => {
    router.dispose()
    window.history.replaceState(null, '', '/')
  })
  render(<Suspense><RouterProvider router={router} /></Suspense>)
  expect(window.location.pathname).toBe(full)
  expect(screen.getByRole('status').textContent).toBe(holdTransition ? short : full)
  return { replacements, finish: () => act(async () => { holdTransition = false; release() }) }
}

describe('route canonicalization', () => {
  it('opens a created document while the short issue address is being corrected', async () => {
    const { finish } = mount(true)
    fireEvent.click(screen.getByText('Add document'))
    await finish()
    expect(window.location.pathname).toBe('/workspace/document/untitled-1')
    expect(screen.getByRole('status').textContent).toBe('/workspace/document/untitled-1')
  })

  it.each([
    ['Projects', projects, projects],
    ['Activity', short + '?tab=activity#comment', full + '?tab=activity#comment'],
  ])('keeps the %s link when workspace data refreshes during the correction', async (link, target, final) => {
    const { finish } = mount(true)
    fireEvent.click(screen.getByText(link))
    expect(window.location.href).toBe(window.location.origin + target)
    fireEvent.click(screen.getByText('Refresh'))
    await finish()
    expect(window.location.href).toBe(window.location.origin + final)
    expect(screen.getByRole('status').textContent).toBe(final)
  })

  it('replaces once per title and returns to the renamed issue on Back without another replacement', async () => {
    const { replacements } = mount()
    fireEvent.click(screen.getByText('Refresh'))
    expect(replacements).toEqual([full])
    fireEvent.click(screen.getByText('Rename'))
    const renamed = short + '/' + encodeURIComponent('完成-50')
    expect(window.location.pathname).toBe(renamed)
    fireEvent.click(screen.getByText('Projects'))
    await act(async () => {
      const popped = new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }))
      window.history.back()
      await popped
    })
    expect(screen.getByRole('status').textContent).toBe(renamed)
    expect(replacements).toEqual([full, renamed])
  })

  it.each(['中文标题', '50% "done"', '50%25-done'])('accepts raw and browser-encoded paths for %s', title => {
    const pathname = short + '/' + title
    const route = parseAppRoute(pathname)
    const browser = new URL(pathname, window.location.origin)
    expect(canCanonicalizeRoute(route, 'workspace', { pathname, search: '', hash: '' }, browser)).toBe(true)
    expect(canCanonicalizeRoute(route, 'workspace', browser, browser)).toBe(true)
  })
})
