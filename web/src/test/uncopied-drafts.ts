import { vi } from 'vitest'
import { migrateLocalDrafts } from '@/lib/composer-drafts'

export function keepUncopiedDrafts(userId: string) {
  const set = Storage.prototype.setItem
  const storage = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (this: Storage, key, value) {
    if (/^flow:(issue-draft:|composer-draft:owner:)/.test(key)) throw new DOMException('Full', 'QuotaExceededError')
    set.call(this, key, value)
  })
  try { migrateLocalDrafts(userId) } finally { storage.mockRestore() }
}
