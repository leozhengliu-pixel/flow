import type { ReactNode } from 'react'
import { act, renderHook } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import { useIssueRecordGroupBatch } from '@/hooks/use-issue-record-groups'
import { cancelPendingReads, currentReadSession } from '@/lib/api-client'
import { SyncClient } from '@/lib/sync-client'
import { WorkspaceStoreProvider } from '@/store/application-store-context'
import { makeBootstrap } from '@/test/fixtures'
import { useProjectQueryWindow } from './project-query-window'
import { useInitiativeUpdateWindow, useProjectUpdateWindow } from './use-project-update-window'

afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals() })

function scope() {
  const core = makeBootstrap({ projects: [], issueCollectionPaged: true })
  const client = new SyncClient({
    schema: 2, workspaceId: core.workspace.id, viewerId: core.viewer.id, core, authzEpoch: 'epoch', head: '0',
    capabilities: ['sync-v2', 'query-windows-v1'], collections: {},
  }, core.workspace.urlKey)
  client.surface = 'projects-page'
  const data = client.adapt()
  const wrapper = ({ children }: { children: ReactNode }) => <WorkspaceStoreProvider data={data} session={null} account={null}>{children}</WorkspaceStoreProvider>
  return { client, core, wrapper, reset: vi.spyOn(client, 'requestReset') }
}

it.each(['manifest', 'window', 'project updates', 'initiative updates', 'milestones'])('resets once on an HTTP 401 for %s', async stage => {
  const { client, core, wrapper, reset } = scope()
  const fetch = vi.fn(async (url: string) => {
    if (stage !== 'manifest' && url.startsWith('/api/sync/manifest')) return Response.json(client.manifest)
    if (stage === 'milestones' && url.startsWith('/api/sync/records')) return Response.json({
      schema: 1, authzEpoch: 'epoch', revision: '1', items: [], total: 0, offset: 0, hasMore: false, versions: {},
    })
    return new Response(null, { status: 401 })
  })
  vi.stubGlobal('fetch', fetch)
  const session = currentReadSession()
  if (stage === 'project updates') renderHook(() => useProjectUpdateWindow('p', []), { wrapper })
  else if (stage === 'initiative updates') renderHook(() => useInitiativeUpdateWindow('i', []), { wrapper })
  else {
    const { result } = renderHook(() => useProjectQueryWindow('workspace', { window: { schema: 1 } }), { wrapper })
    await act(async () => {})
    if (stage === 'milestones') {
      expect(result.current.page).toBeDefined()
      const refresh = result.current.groupRefresh
      renderHook(() => useIssueRecordGroupBatch(core, [{ groupBy: 'milestone' }, { groupBy: 'milestone' }], refresh))
    }
  }
  await act(async () => {})
  expect(session.reason).toMatchObject({ status: 401 })
  expect(reset).toHaveBeenCalledOnce()
  expect(client.disposed).toBe(true)
})

it.each(['unmount', 'superseded', 'sign-out'])('ignores a late HTTP 401 after %s', async cause => {
  const { wrapper, reset } = scope()
  let finish!: () => void
  vi.stubGlobal('fetch', vi.fn(() => new Promise<Response>(() => {})).mockImplementationOnce(() =>
    new Promise<Response>(resolve => { finish = () => resolve(new Response(null, { status: 401 })) })))
  const hook = renderHook((id: string) => useProjectUpdateWindow(id, []), { wrapper, initialProps: 'p' })
  if (cause === 'unmount') hook.unmount()
  else if (cause === 'superseded') hook.rerender('other')
  else cancelPendingReads()
  const active = currentReadSession()
  await act(async () => finish())
  expect(reset).not.toHaveBeenCalled()
  expect(active.aborted).toBe(false)
})
