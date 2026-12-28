import { useSyncExternalStore } from 'react'
import { isMilestoneDateOverdue } from '@/components/issue/milestone-progress'

function subscribe(refresh: () => void) {
  let timer: number
  function schedule() {
    const next = new Date().setHours(24, 0, 0, 0)
    timer = window.setTimeout(() => { refresh(); schedule() }, next - Date.now())
  }
  schedule()
  document.addEventListener('visibilitychange', refresh)
  return () => { window.clearTimeout(timer); document.removeEventListener('visibilitychange', refresh) }
}

const inactive = () => () => {}
const localDay = () => new Date().setHours(0, 0, 0, 0)

export function useLocalDay(enabled: boolean) {
  return useSyncExternalStore(enabled ? subscribe : inactive, enabled ? localDay : () => 0)
}

// One midnight wake-up for the list. Only rows whose flag changes need to redraw.
export function useMilestoneOverdue(visible: boolean) {
  const today = useLocalDay(visible)
  return (date?: string) => visible && isMilestoneDateOverdue(date, today)
}
