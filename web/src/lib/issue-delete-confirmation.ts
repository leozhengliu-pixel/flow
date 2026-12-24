import { withTrashRetention } from '@/lib/trash-retention'
import { viewerCanEditIssue } from './issue-edit-access'
import type { BootstrapData, Issue } from '@/types/flow'

type Translate = (value: string) => string

/** The body for deleting issues: they stay restorable for the trash retention ({days} is filled by issueDeleteDescription). */
export const ISSUE_DELETE_DESCRIPTION = 'Deleted issues are available in the "Recently deleted" view for {days} days, before they are permanently deleted.'

/** The issue delete body, translated, with the trash retention filled in. */
export function issueDeleteDescription(t: Translate = value => value) {
  return t('Sub-issues you can’t edit will stay without a parent.') + ' ' + withTrashRetention(t(ISSUE_DELETE_DESCRIPTION))
}

export const issueDeleteNotice = (t: Translate) => t('Deletion complete')

export function issueDeleteConfirmation(issue: Pick<Issue, 'identifier' | 'title' | 'subIssueIds'>, t: Translate, data?: BootstrapData) {
  const name = `${issue.identifier} – ${issue.title}`
  const children = new Set(issue.subIssueIds)
  const count = data?.issues.filter(child => children.has(child.id) && viewerCanEditIssue(child, data, false)).length ?? 0
  const title = count === 0
    ? t('Delete "{name}"?').replace('{name}', () => name)
    : t(count === 1 ? 'Delete "{name}" and 1 sub-issue?' : 'Delete "{name}" and {count} sub-issues?').replace('{name}', () => name).replace('{count}', () => String(count))
  return { title, description: issueDeleteDescription(t), confirmLabel: t('Delete') }
}
