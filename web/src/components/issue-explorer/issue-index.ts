import type { Issue } from '@/types/flow'

const ISSUE_INDEX_CACHE = new WeakMap<readonly Issue[], Map<string, Issue>>()

export function issueIndex(issues: readonly Issue[]) {
  const cached = ISSUE_INDEX_CACHE.get(issues)
  if (cached) return cached
  const index = new Map(issues.map(issue => [issue.id, issue]))
  ISSUE_INDEX_CACHE.set(issues, index)
  return index
}
