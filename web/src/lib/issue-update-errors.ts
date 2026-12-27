import { toast, type ToastOptions } from '@/lib/toast'

// The mutation queue and the initiating action can receive the same rejection.
const reported = new WeakSet<Error>()
export function reportIssueUpdateError(error: unknown, title: string, options?: ToastOptions) {
  if (error instanceof Error) {
    if (reported.has(error)) return
    reported.add(error)
  }
  if (options) toast.error(title, options)
  else toast.error(title)
}
