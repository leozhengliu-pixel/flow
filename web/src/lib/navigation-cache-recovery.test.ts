import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { clearNavigationCache, navigationCacheGeneration, readNavigationCache, writeNavigationCache, writeRecoveredNavigationCache } from '@/lib/navigation-cache'
import { makeBootstrap } from '@/test/fixtures'

beforeEach(() => {
  vi.useFakeTimers()
  localStorage.clear()
  clearNavigationCache()
})
afterEach(() => vi.useRealTimers())

describe('navigation cache recovery', () => {
  it('repopulates only the bounded navigation DTO after a successful resync baseline', async () => {
    const data = makeBootstrap()
    writeNavigationCache(data.viewer.id, data.workspace.urlKey, data)
    clearNavigationCache(data.viewer.id, data.workspace.urlKey)
    const generation = navigationCacheGeneration()
    expect(readNavigationCache(data.viewer.id, data.workspace.urlKey)).toBeUndefined()
    writeRecoveredNavigationCache(data.viewer.id, data.workspace.urlKey, data, generation)
    await vi.runAllTimersAsync()
    const recovered = readNavigationCache(data.viewer.id, data.workspace.urlKey)!
    expect(recovered.viewer.id).toBe(data.viewer.id)
    expect(recovered.resourceDetailsOmitted).toBe(true)
    expect(recovered.notifications).toEqual([])
    expect(recovered.documents).toEqual([])
  })

  it('does not resurrect an in-flight baseline or pending idle write after revocation', async () => {
    const data = makeBootstrap()
    const generation = navigationCacheGeneration()
    writeRecoveredNavigationCache(data.viewer.id, data.workspace.urlKey, data, generation)
    clearNavigationCache(data.viewer.id, data.workspace.urlKey)
    writeRecoveredNavigationCache(data.viewer.id, data.workspace.urlKey, data, generation)
    await vi.runAllTimersAsync()
    expect(readNavigationCache(data.viewer.id, data.workspace.urlKey)).toBeUndefined()
  })

  it('ignores an older build snapshot and replaces it with navigation summaries', async () => {
    const data = makeBootstrap()
    localStorage.setItem(`flow:navigation:${data.viewer.id}:${data.workspace.urlKey}`, JSON.stringify({
      viewerId: data.viewer.id, workspaceKey: data.workspace.urlKey, data, updatedAt: new Date().toISOString(),
    }))
    expect(readNavigationCache(data.viewer.id, data.workspace.urlKey)).toBeUndefined()
    writeRecoveredNavigationCache(data.viewer.id, data.workspace.urlKey, data, navigationCacheGeneration())
    await vi.runAllTimersAsync()
    expect(readNavigationCache(data.viewer.id, data.workspace.urlKey)).toMatchObject({
      resourceDetailsOmitted: true, documents: [], projects: [], initiatives: [],
    })
  })
})
