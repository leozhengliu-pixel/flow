import { toast } from '@/lib/toast'

export async function uploadCreatedIssueFiles<T>(files: File[], upload: (file: File) => Promise<T>, session: AbortSignal, t: (source: string) => string, report: (message: string, errors: unknown[]) => void = message => toast.error(message)) {
  const results = await Promise.allSettled(files.map(async file => upload(file)))
  const uploaded = results.flatMap(result => result.status === 'fulfilled' ? [result.value] : [])
  const failed = files.length - uploaded.length
  if (failed && !session.aborted) report(t(failed === 1 ? 'Issue created, but 1 attachment failed to upload' : 'Issue created, but {count} attachments failed to upload').replace('{count}', () => String(failed)), results.flatMap(result => result.status === 'rejected' ? [result.reason] : []))
  return uploaded
}
