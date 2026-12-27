import { afterEach, expect, it } from 'vitest'
import { ClientStorage } from './client-storage'
import { keepTitleRecovery, readTitleRecovery, titleRecoveryKey } from './issue-title-recovery'

afterEach(() => localStorage.clear())

it('keeps only the newest bounded title and evicts the least recently written issue across accounts', () => {
  const keys = Array.from({ length: 21 }, (_, i) => titleRecoveryKey('user' + i % 2, 'workspace', String(i)))
  for (const key of keys.slice(0, 20)) keepTitleRecovery(key, 'initial')
  keepTitleRecovery(keys[0], '😀'.repeat(501))
  expect(readTitleRecovery(keys[0]) === '😀'.repeat(500)).toBe(true)
  ClientStorage.clearAllNonAuthData()
  keepTitleRecovery(keys[20], 'latest')
  expect(keys.filter(key => readTitleRecovery(key))).toEqual(keys.filter((_, i) => i !== 1))
  expect(readTitleRecovery(keys[20])).toBe('latest')
})
