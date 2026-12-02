import { useEffect, useRef, useState } from 'react'
import { useSnapshotWriteWait } from '@/hooks/use-snapshot-write-wait'
import { useI18n } from '@/i18n/i18n'
import { cancelSnapshotWrites, retrySnapshotConfirmation } from '@/lib/snapshot-write-gate'
import { toast } from '@/lib/toast'

const NOTICE_ID = 'flow-snapshot-write-wait'
const NOTICE_DELAY_MS = 600

/**
 * While writes wait for the cached workspace to be confirmed, a status notice says so, that nothing was sent yet,
 * and offers Cancel (and Retry while the confirming load waits out a backoff). It leaves once every write is sent
 * or has failed, so a notice on screen always means "not sent yet".
 */
export function SnapshotWriteWaitNotice() {
  const { t } = useI18n()
  const { waiting, canRetry } = useSnapshotWriteWait()
  // A clicked link dismisses its toast; the next notice (if writes still wait) gets a fresh id.
  const [generation, setGeneration] = useState(0)
  const shown = useRef<string | undefined>(undefined)
  const count = waiting.length
  // A confirmation that lands within a moment (the usual case) sends the writes without flashing a notice.
  const [due, setDue] = useState(false)
  const anyWaiting = count > 0
  useEffect(() => {
    if (!anyWaiting) return
    const timer = setTimeout(() => setDue(true), NOTICE_DELAY_MS)
    return () => { clearTimeout(timer); setDue(false) }
  }, [anyWaiting])
  useEffect(() => {
    if (!count || !due) {
      if (shown.current) toast.dismiss(shown.current)
      shown.current = undefined
      return
    }
    const id = `${NOTICE_ID}-${generation}`
    if (shown.current && shown.current !== id) toast.dismiss(shown.current)
    shown.current = id
    toast.loading(t('Waiting for the workspace to be confirmed'), {
      id,
      description: count === 1 ? t('Your change has not been sent yet.') : t('{count} changes have not been sent yet.').replace('{count}', () => String(count)),
      button: { label: t('Cancel'), onClick: () => { setGeneration(value => value + 1); cancelSnapshotWrites() } },
      links: canRetry ? [{ label: t('Retry now'), onClick: () => { setGeneration(value => value + 1); retrySnapshotConfirmation() } }] : [],
      closeButton: false,
    })
  }, [count, due, canRetry, generation, t])
  useEffect(() => () => { if (shown.current) toast.dismiss(shown.current) }, [])
  return null
}
