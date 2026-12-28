import { useSyncExternalStore } from 'react'
import { isMilestoneDateOverdue } from '@/components/issue/milestone-progress'

function subscribe(refresh: () => void) {
  let timer: number
  function schedule() {
    const next = new Date().setHours(24, 0, 0, 0)
    timer = window.setTimeout(() => { refresh(); schedule() }, next - Date.now())
  }
  schedule()
  return () => window.clearTimeout(timer)
}

const inactive = () => () => {}
const localDay = () => new Date().setHours(0, 0, 0, 0)

// One midnight wake-up for the list. Only rows whose flag changes need to redraw.
export function useMilestoneOverdue(visible: boolean) {
  const today = useSyncExternalStore(visible ? subscribe : inactive, visible ? localDay : () => 0)
  return (date?: string) => visible && isMilestoneDateOverdue(date, today)
}
