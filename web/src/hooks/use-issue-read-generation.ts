import { useState } from 'react'
import { navigationCacheGeneration } from '@/lib/navigation-cache'
import { useDepsSnapshot } from './use-deps-snapshot'

// A cache clear invalidates displayed data immediately. A refusal that clears
// the cache and the result stays final until the next explicit read.
export function useIssueReadGeneration(hasResult: boolean, dependencies: readonly unknown[]) {
  const started = useDepsSnapshot(dependencies, navigationCacheGeneration)
  const [displayed, setDisplayed] = useState(started)
  const current = navigationCacheGeneration()
  if (hasResult && displayed !== current) setDisplayed(current)
  return Math.max(started, displayed)
}
