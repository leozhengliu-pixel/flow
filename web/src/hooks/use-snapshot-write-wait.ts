import { useSyncExternalStore } from 'react'
import { snapshotWriteWaitState, subscribeSnapshotWriteWait, type SnapshotWriteWaitState } from '@/lib/snapshot-write-gate'

/** Writes held until the cached workspace is confirmed (none of them sent yet), and whether a retry is offered. */
export function useSnapshotWriteWait(): SnapshotWriteWaitState {
  return useSyncExternalStore(subscribeSnapshotWriteWait, snapshotWriteWaitState, snapshotWriteWaitState)
}
