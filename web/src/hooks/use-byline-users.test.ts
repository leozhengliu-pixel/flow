import { renderHook } from '@testing-library/react'
import { expect, it } from 'vitest'
import { setLiveApplicationIdentities } from '@/lib/actor-attribution'
import { teammate, viewer } from '@/test/fixtures'
import { useBylineUsers } from './use-byline-users'

it('follows picture-only changes and preserves a newer record through unrelated refreshes', () => {
  const row = { id: 'post', user: { ...teammate, avatarUrl: '/old.png' } }
  const next = { ...row, user: { ...row.user, displayName: 'New record' } }
  const view = renderHook(({ rows, users }) => useBylineUsers(rows, users, item => item.user), {
    initialProps: { rows: [row], users: [teammate] },
  })
  expect(view.result.current(row).avatarUrl).toBeUndefined()
  view.rerender({ rows: [next], users: [teammate] })
  view.rerender({ rows: [structuredClone(next)], users: [viewer, { ...teammate }] })
  expect(view.result.current(next).displayName).toBe('New record')
  view.rerender({ rows: [next], users: [{ ...teammate, avatarUrl: '/new.png' }] })
  expect(view.result.current(next).avatarUrl).toBe('/new.png')
  view.rerender({ rows: [next], users: [] })
  expect(view.result.current(next).displayName).toBe('New record')
})

it('keeps application and member attribution separate', () => {
  const app = { ...teammate, app: true, displayName: 'Current app' }
  const rows = [{ id: 'person', user: teammate }, { id: 'app', user: { ...app, displayName: 'Old app' } }]
  const users = [app]
  try {
    setLiveApplicationIdentities(users)
    const { result } = renderHook(() => useBylineUsers(rows, users, row => row.user))
    expect(result.current(rows[0])).toBe(teammate)
    expect(result.current(rows[1]).displayName).toBe('Current app')
  } finally { setLiveApplicationIdentities([]) }
})
