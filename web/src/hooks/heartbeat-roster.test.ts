import { act, renderHook } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { useWorkspaceRealtime } from './use-workspace-realtime'

const state = vi.hoisted(() => ({ heartbeat: vi.fn(), message: undefined as undefined | ((message: { data: string; lastEventId: string }, acknowledge: () => void) => void) }))
vi.mock('@/lib/api', () => ({ realtimeClientId: () => 'self', updatePresence: state.heartbeat }))
vi.mock('@/lib/shared-realtime', () => ({ connectSharedRealtime: (options: { onMessage: typeof state.message }) => { state.message = options.onMessage; return () => undefined } }))

beforeEach(() => {
  vi.useFakeTimers()
  state.heartbeat.mockReset()
  Object.defineProperty(navigator, 'sendBeacon', { configurable: true, value: vi.fn(() => true) })
})
afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks() })

describe('heartbeat roster negotiation', () => {
  const open = () => renderHook(() => useWorkspaceRealtime({ workspaceKey: 'acme', viewerId: 'me', issueId: 'issue', route: '/acme/issue/ISS-1', onRemoteSync: async () => undefined }))
  const presence = (type: 'connected' | 'presence.updated', clients: string[]) => {
    const id = type === 'connected' ? 'connected_test' : 'presence_test'
    const event = { id, type, createdAt: new Date().toISOString(), payload: { presence: clients.map(clientId => ({ clientId })) } }
    state.message?.({ data: JSON.stringify(event), lastEventId: id }, () => undefined)
  }

  it('does not redraw an empty roster on connection and still publishes joins and departures', () => {
    state.heartbeat.mockResolvedValue(undefined)
    const draw = vi.fn()
    const { result } = renderHook(() => {
      draw()
      return useWorkspaceRealtime({ workspaceKey: 'acme', viewerId: 'me', route: '/acme/team/TST/all', onRemoteSync: async () => undefined })
    })
    act(() => presence('connected', []))
    act(() => presence('presence.updated', []))
    expect(draw).toHaveBeenCalledTimes(1)
    act(() => presence('presence.updated', ['other']))
    expect(result.current.presence[0].clientId).toBe('other')
    act(() => presence('presence.updated', []))
    expect(result.current.presence).toEqual([])
  })

  it('keeps initial and broadcast rosters after 204 and follows joins/moves/leaves', async () => {
    state.heartbeat.mockResolvedValue(undefined)
    const { result, unmount } = open()
    await act(async () => { presence('connected', ['initial']); await Promise.resolve() })
    expect(result.current.presence.map(p => p.clientId)).toEqual(['initial'])
    await act(async () => { await vi.advanceTimersByTimeAsync(20_000) })
    expect(result.current.presence.map(p => p.clientId)).toEqual(['initial'])
    act(() => presence('presence.updated', ['initial', 'joined']))
    expect(result.current.presence).toHaveLength(2)
    act(() => presence('presence.updated', ['moved']))
    expect(result.current.presence.map(p => p.clientId)).toEqual(['moved'])
    act(() => presence('presence.updated', []))
    expect(result.current.presence).toEqual([])
    unmount()
  })

  it('replaces the roster from a legacy 200 heartbeat', async () => {
    state.heartbeat.mockResolvedValue([{ clientId: 'legacy' }])
    const { result, unmount } = open()
    await act(async () => { presence('connected', ['initial']); await Promise.resolve() })
    expect(result.current.presence.map(p => p.clientId)).toEqual(['legacy'])
    state.heartbeat.mockResolvedValue([])
    await act(async () => { await vi.advanceTimersByTimeAsync(20_000) })
    expect(result.current.presence).toEqual([])
    unmount()
  })
})
