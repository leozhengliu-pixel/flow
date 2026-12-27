import { act, renderHook, waitFor } from '@testing-library/react'
import { beforeEach, expect, it, vi } from 'vitest'
import { fetchProjectProgressHistory } from '@/lib/api'
import { ApiError } from '@/lib/api-client'
import { PROJECT_PROGRESS_CHANGED, useProjectProgressHistory } from './use-project-progress-history'

vi.mock('@/lib/api', () => ({ fetchProjectProgressHistory: vi.fn() }))

const history = (scope: number[]) => ({
  issueCountHistory: [], completedScopeHistory: [], inProgressScopeHistory: [], progressHistory: [],
  scopeHistory: scope.map(value => ({ date: '2026-12-01', value })),
}) as unknown as Awaited<ReturnType<typeof fetchProjectProgressHistory>>
const announce = (workspaceKey: string, projectId: string) => act(() => {
  window.dispatchEvent(new CustomEvent(PROJECT_PROGRESS_CHANGED, { detail: { workspaceKey, projectId } }))
})

beforeEach(() => { vi.mocked(fetchProjectProgressHistory).mockReset() })

it('reads the history again when the server has updated it, and keeps the old chart meanwhile', async () => {
  vi.mocked(fetchProjectProgressHistory).mockResolvedValueOnce(history([]))
  const { result } = renderHook(() => useProjectProgressHistory('acme', 'u1', 'p1', '2026-11-01', 'r1'))
  await waitFor(() => expect(result.current.history?.scopeHistory).toEqual([]))

  // Another project or workspace changes nothing here.
  announce('acme', 'p2')
  announce('globex', 'p1')
  expect(fetchProjectProgressHistory).toHaveBeenCalledTimes(1)

  let respond!: (value: Awaited<ReturnType<typeof fetchProjectProgressHistory>>) => void
  vi.mocked(fetchProjectProgressHistory).mockReturnValueOnce(new Promise(resolve => { respond = resolve }))
  announce('acme', 'p1')
  expect(fetchProjectProgressHistory).toHaveBeenCalledTimes(2)
  expect(result.current).toEqual({ loading: false, history: history([]) })
  await act(async () => { respond(history([2])) })
  expect(result.current.history?.scopeHistory).toHaveLength(1)
})

it('refreshes once per forced event on arrival and application, and still refreshes for unnamed events', async () => {
  vi.mocked(fetchProjectProgressHistory).mockResolvedValue(history([1]))
  const { result } = renderHook(() => useProjectProgressHistory('acme', 'u1', 'replay', '2026-11-01', 'r1', true))
  await waitFor(() => expect(result.current.loading).toBe(false))
  const invalidate = (eventId?: string, workspaceKey = 'acme') => act(async () => {
    window.dispatchEvent(new CustomEvent('flow-issue-query-invalidated', { detail: { workspaceKey, force: true, eventId } }))
  })
  await invalidate('a', 'other')
  await invalidate('a')
  expect(fetchProjectProgressHistory).toHaveBeenCalledTimes(2)
  await invalidate('a')
  expect(fetchProjectProgressHistory).toHaveBeenCalledTimes(2)
  await invalidate('b')
  await invalidate()
  await invalidate()
  expect(fetchProjectProgressHistory).toHaveBeenCalledTimes(5)
})

it('keeps the chart when an update cannot be read, and shows the error only without a chart', async () => {
  vi.mocked(fetchProjectProgressHistory).mockResolvedValueOnce(history([1]))
  const { result } = renderHook(() => useProjectProgressHistory('acme', 'u1', 'p3', '2026-11-01', 'r1'))
  await waitFor(() => expect(result.current.history?.scopeHistory).toHaveLength(1))

  const outages = [new TypeError('Failed to fetch'), new ApiError('busy', 429), new ApiError('failed', 500), new ApiError('unavailable', 503)]
  for (const outage of outages) {
    vi.mocked(fetchProjectProgressHistory).mockRejectedValueOnce(outage)
    announce('acme', 'p3')
    await act(async () => {})
    expect(result.current).toEqual({ loading: false, history: history([1]) })
  }
  expect(fetchProjectProgressHistory).toHaveBeenCalledTimes(1 + outages.length)

  // The next update is read as usual.
  vi.mocked(fetchProjectProgressHistory).mockResolvedValueOnce(history([1, 2]))
  announce('acme', 'p3')
  await waitFor(() => expect(result.current.history?.scopeHistory).toHaveLength(2))

  // An invalidation removes the chart, so its failed read is an error.
  vi.mocked(fetchProjectProgressHistory).mockRejectedValueOnce(new TypeError('Failed to fetch'))
  act(() => { window.dispatchEvent(new CustomEvent('flow-issue-query-invalidated', { detail: { workspaceKey: 'acme' } })) })
  await waitFor(() => expect(result.current).toEqual({ loading: false, error: true }))
})

it.each([401, 403, 404])('removes the chart when the server refuses the update with %i', async status => {
  const project = `refused-${status}`
  vi.mocked(fetchProjectProgressHistory).mockResolvedValueOnce(history([1]))
  const { result, unmount } = renderHook(() => useProjectProgressHistory('acme', 'u1', project, '2026-11-01', 'r1'))
  await waitFor(() => expect(result.current.history?.scopeHistory).toHaveLength(1))

  vi.mocked(fetchProjectProgressHistory).mockRejectedValueOnce(new ApiError('refused', status))
  announce('acme', project)
  await act(async () => {})
  expect(result.current).toEqual({ loading: false, error: true })

  // An outage after the refusal does not bring the chart back, nor does opening the project again.
  vi.mocked(fetchProjectProgressHistory).mockRejectedValue(new TypeError('Failed to fetch'))
  announce('acme', project)
  await act(async () => {})
  expect(result.current).toEqual({ loading: false, error: true })
  unmount()
  const again = renderHook(() => useProjectProgressHistory('acme', 'u1', project, '2026-11-01', 'r1'))
  await waitFor(() => expect(again.result.current).toEqual({ loading: false, error: true }))
})
