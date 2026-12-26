import { clearSessionCaches, flushBeforeSessionEnd } from './session-cache-registry'
import { expect,it,vi } from 'vitest'
import { updateUserSettings } from './api'
import { persistUserSettings } from './settings-persistence'
import type { UserSettings } from '@/types/flow'
vi.mock('./api',()=>({updateUserSettings:vi.fn()}))

it('serializes edits per user and preserves the workspace after navigation',async()=>{
  let resolve!: (settings:UserSettings)=>void
  vi.mocked(updateUserSettings).mockImplementationOnce(()=>new Promise<UserSettings>(done=>{resolve=done})).mockResolvedValueOnce({userId:'u',firstDay:'Sunday',autoAssign:true} as UserSettings)
  const first=persistUserSettings('workspace-a','u',{firstDay:'Sunday'})
  const second=persistUserSettings('workspace-a','u',{autoAssign:true})
  expect(updateUserSettings).toHaveBeenCalledTimes(1)
  resolve({userId:'u',firstDay:'Sunday'} as UserSettings)
  await first;await second
  expect(updateUserSettings).toHaveBeenNthCalledWith(2,{autoAssign:true},'workspace-a')
})

it('a failed save does not discard the next queued change',async()=>{
  vi.mocked(updateUserSettings).mockRejectedValueOnce(new Error('offline')).mockResolvedValueOnce({userId:'v'} as UserSettings)
  const first=persistUserSettings('workspace-b','v',{firstDay:'Sunday'})
  const second=persistUserSettings('workspace-b','v',{autoAssign:true})
  await expect(first).rejects.toThrow('offline')
  await expect(second).resolves.toMatchObject({userId:'v'})
})

it('drops a settings edit waiting behind a save when the session ends', async () => {
  let release!: () => void
  vi.mocked(updateUserSettings).mockClear().mockImplementationOnce(() => new Promise(resolve => {
    release = () => resolve({ userId: 'u' } as UserSettings)
  }))
  const first = persistUserSettings('team', 'u', { firstDay: 'Sunday' })
  const next = persistUserSettings('team', 'u', { autoAssign: true }).catch(error => error)
  clearSessionCaches('u')
  release()
  await first
  const result = await next
  expect(updateUserSettings).toHaveBeenCalledOnce()
  expect(result).toMatchObject({ status: 401 })
})

it('waits for the last settings edit before sign-out', async () => {
  vi.useFakeTimers()
  try {
    let release!: () => void
    const saved = { userId: 'u' } as UserSettings
    vi.mocked(updateUserSettings).mockClear().mockResolvedValueOnce(saved)
      .mockImplementationOnce(() => new Promise(resolve => { release = () => resolve(saved) }))
    const first = persistUserSettings('team', 'u', { firstDay: 'Sunday' })
    const last = persistUserSettings('team', 'u', { autoAssign: true })
    const done = vi.fn()
    const flushed = flushBeforeSessionEnd().then(done)
    await vi.advanceTimersByTimeAsync(0)
    release()
    expect(done).not.toHaveBeenCalled()
    await Promise.all([first, last, flushed])
    expect(updateUserSettings).toHaveBeenCalledTimes(2)
  } finally { vi.useRealTimers() }
})

it('reports a failed settings save at sign-out', async () => {
  vi.mocked(updateUserSettings).mockRejectedValueOnce(new TypeError('offline'))
  const edit = persistUserSettings('team', 'u', { autoAssign: true })
  const saving = flushBeforeSessionEnd()
  await expect(edit).rejects.toThrow('offline')
  expect(await saving).toBe(false)
})
