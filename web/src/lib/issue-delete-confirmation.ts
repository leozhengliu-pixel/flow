import { withTrashRetention } from '@/lib/trash-retention'
import { issueEditRefusals } from './issue-edit-access'
import type { BootstrapData, Issue } from '@/types/flow'

type Translate = (value: string) => string

/** The body for deleting issues: they stay restorable for the trash retention ({days} is filled by issueDeleteDescription). */
export const ISSUE_DELETE_DESCRIPTION = 'Deleted issues are available in the "Recently deleted" view for {days} days, before they are permanently deleted.'

/** The issue delete body, translated, with the trash retention filled in. */
export function issueDeleteDescription(t: Translate = value => value) {
  return withTrashRetention(t(ISSUE_DELETE_DESCRIPTION))
}

export function issueDeleteConfirmation(issue: Pick<Issue, 'identifier' | 'title' | 'subIssueIds'> | { title: string; description?: string; issues: Pick<Issue, 'subIssueIds'>[] }, t: Translate, data?: BootstrapData | null) {
  const ids = new Set('issues' in issue ? issue.issues.flatMap(item => item.subIssueIds ?? []) : issue.subIssueIds)
  const refused = ids.size && data ? issueEditRefusals(data) : undefined
  const kept = refused && data ? data.issues.filter(child => ids.has(child.id) && refused(child)).length : 0
  const description = (kept ? t('Sub-issues you can’t edit will stay without a parent.') + ' ' : '') + issueDeleteDescription(t)
  if ('issues' in issue) return { title: issue.title, description: kept ? description : issue.description ?? description, confirmLabel: t('Delete') }
  const name = `${issue.identifier} – ${issue.title}`
  const count = (issue.subIssueIds?.length ?? 0) - kept
  const title = count === 0
    ? t('Delete "{name}"?').replace('{name}', () => name)
    : t(count === 1 ? 'Delete "{name}" and 1 sub-issue?' : 'Delete "{name}" and {count} sub-issues?').replace('{name}', () => name).replace('{count}', () => String(count))
  return { title, description, confirmLabel: t('Delete') }
}
