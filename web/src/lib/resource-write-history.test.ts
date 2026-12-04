import { afterEach, expect, it, vi } from 'vitest'
import { updateDocument } from '@/lib/api'

const api = vi.hoisted(() => ({ request: vi.fn() }))
vi.mock('@/lib/api-client', async original => ({ ...await original<object>(), request: api.request }))
afterEach(() => { vi.resetAllMocks() })

it('requests version headers without filling an omitted document body', async () => {
  api.request.mockResolvedValue({})
  const input = { title: 'Renamed' }
  await updateDocument('doc', input)
  const [[path, init]] = api.request.mock.calls
  expect(path).toBe('/api/documents/doc?history=summary')
  expect(init.method).toBe('PATCH')
  expect(JSON.parse(init.body)).toEqual(input)
})

it('keeps the workspace where a queued write was requested', async () => {
  const original = window.location.href
  let finish!: (value: object) => void
  api.request.mockImplementationOnce(() => new Promise(resolve => { finish = resolve })).mockResolvedValue({})
  try {
    window.history.replaceState(null, '', '/first/document/doc')
    const first = updateDocument('doc', { title: 'First' })
    const second = updateDocument('doc', { title: 'Second' })
    window.history.replaceState(null, '', '/other/document/doc')
    await vi.waitFor(() => expect(api.request).toHaveBeenCalledTimes(1))
    finish({})
    await Promise.all([first, second])
    expect(api.request.mock.calls.map(([, init]) => init.headers['X-Workspace-Key'])).toEqual(['first', 'first'])
  } finally {
    finish?.({})
    window.history.replaceState(null, '', original)
  }
})
