import type { BootstrapData, Issue } from '@/types/flow'
import { mergeAgentSessions } from '@/lib/agent-session-merge'
import { mergeProjectSummaries, retiredProjectRead } from './project-journal'
import { cacheStringBytes, ISSUE_DETAIL_CACHE_MAX_BYTES } from '@/lib/realtime-cache-limits'

const detailBytes = new WeakMap<Issue, number>()
const openDetails = new Map<string, number>()

export function stripDeletedIssueLabels(issue: Issue, deleted: ReadonlySet<string>): Issue {
  const applied = issue.labels.some(label => deleted.has(label.id))
  const suggested = issue.suggestedLabelIds?.some(id => deleted.has(id))
  if (!applied && !suggested) return issue
  return {
    ...issue,
    labels: applied ? issue.labels.filter(label => !deleted.has(label.id)) : issue.labels,
    suggestedLabelIds: suggested ? issue.suggestedLabelIds?.filter(id => !deleted.has(id)) : issue.suggestedLabelIds,
  }
}

export function stripDeletedWorkspaceLabels(data: BootstrapData, deleted: ReadonlySet<string>): BootstrapData {
  const labels = data.labels.some(label => deleted.has(label.id)) ? data.labels.filter(label => !deleted.has(label.id)) : data.labels
  const labelGroups = data.labelGroups.some(group => deleted.has(group.id)) ? data.labelGroups.filter(group => !deleted.has(group.id)) : data.labelGroups
  let issues = data.issues
  for (let i = 0; i < issues.length; i++) {
    const issue = stripDeletedIssueLabels(issues[i], deleted)
    if (issue === issues[i]) continue
    if (issues === data.issues) issues = issues.slice()
    issues[i] = issue
  }
  return labels === data.labels && labelGroups === data.labelGroups && issues === data.issues ? data : { ...data, labels, labelGroups, issues }
}

/** Foreground editors must not lose their body when an unrelated page arrives. */
export function retainOpenIssueDetail(issueId?: string): () => void {
  if (!issueId) return () => undefined
  openDetails.set(issueId, (openDetails.get(issueId) ?? 0) + 1)
  return () => {
    const count = (openDetails.get(issueId) ?? 1) - 1
    if (count) openDetails.set(issueId, count)
    else openDetails.delete(issueId)
  }
}

export function issueCacheSummary(issue: Issue): Issue {
  type SummaryHints = { hasContent?: boolean; reactionCounts?: Record<string, number> }
  const hints = issue as Issue & SummaryHints
  const summary: Partial<Issue> & SummaryHints = {
    ...issue, isSummary: true, needsDetailRefresh: true,
    hasContent: Object.hasOwn(issue, 'hasContent') ? hints.hasContent : Boolean(issue.description?.trim() || issue.documentContent?.content?.trim()),
    reactionCounts: Object.hasOwn(issue, 'reactionCounts') ? hints.reactionCounts : issue.reactions ? Object.fromEntries(Object.entries(issue.reactions).filter(([, users]) => users.length).map(([emoji, users]) => [emoji, users.length])) : undefined,
  }
  delete summary.description
  delete summary.descriptionState
  delete summary.documentContent
  delete summary.reactions
  return summary as Issue
}

function retainedBytes(issue: Issue) {
  let bytes = detailBytes.get(issue)
  if (bytes === undefined) {
    bytes = cacheStringBytes(JSON.stringify(issue))
    detailBytes.set(issue, bytes)
  }
  return bytes
}

/** The merged array is ordered most recently used first, with evicted bodies kept as summaries. */
function boundIssueDetails(issues: Issue[]): Issue[] {
  let bytes = issues.filter(issue => !issue.isSummary && openDetails.has(issue.id)).reduce((sum, issue) => sum + retainedBytes(issue), 0)
  return issues.map(issue => {
    // An unusually large open record is a foreground read, not an LRU entry.
    if (issue.isSummary || openDetails.has(issue.id)) return issue
    const size = retainedBytes(issue)
    if (bytes + size > ISSUE_DETAIL_CACHE_MAX_BYTES) return issueCacheSummary(issue)
    bytes += size
    return issue
  })
}

export function mergeIssueRecords(current: Issue[], incoming: Issue[], limit = 2000): Issue[] {
  limit = Math.max(0, Math.min(2000, Math.floor(limit)))
  if (!limit) return []
  const existing = new Map(current.map(issue => [issue.id, issue]))
  const result = new Map<string, Issue>()
  for (const issue of incoming) {
    if (!result.has(issue.id) && result.size >= limit) continue
    const previous = result.get(issue.id) ?? existing.get(issue.id)
    if (previous && (previous.version ?? 0) > (issue.version ?? 0)) { result.set(issue.id, previous); continue }
    // Preserve every field omitted by issueListProjection, not just the body.
    if (previous && issue.isSummary && !previous.isSummary) {
      result.set(issue.id, { ...previous, ...issue, isSummary: false,
        needsDetailRefresh: Boolean(previous.needsDetailRefresh || (issue.version ?? 0) > (previous.version ?? 0)),
        description: previous.description, descriptionState: previous.descriptionState, documentContent: previous.documentContent,
        reactions: previous.reactions, subscriberIds: issue.version > previous.version ? issue.subscriberIds ?? previous.subscriberIds : previous.subscriberIds,
      })
    } else result.set(issue.id, issue.isSummary ? issueCacheSummary(issue) : issue.needsDetailRefresh ? { ...issue, needsDetailRefresh: false } : issue)
  }
  for (const issue of current) {
    if (result.size >= limit) break
    if (!result.has(issue.id)) result.set(issue.id, issue)
  }
  return boundIssueDetails([...result.values()])
}

/** Keep the authorized editor mounted when the journal publishes a list summary. */
export function retainLocalIssueDetail(current: Issue[], next: Issue[], identifier?: string): Issue[] {
  if (!identifier) return next
  const key = identifier.toUpperCase()
  const open = current.find(issue => !issue.isSummary && (issue.identifier.toUpperCase() === key ||
    issue.previousIdentifiers?.some(previous => previous.toUpperCase() === key)))
  if (!open) return next
  const index = next.findIndex(issue => issue.id === open.id)
  const summary = next[index]
  if (!summary?.isSummary || summary.team.id !== open.team.id) return next
  return next.with(index, mergeIssueRecords([open], [summary], 1)[0])
}

export function mergeWorkspaceDirectory(current: BootstrapData | null, next: BootstrapData, visibleIds?: ReadonlySet<string>): BootstrapData {
  if (!current || current.workspace.id !== next.workspace.id || current.viewer.id !== next.viewer.id || !next.issueCollectionPaged) return next
  if (retiredProjectRead(next)) return current
  // Chats the app already read whole keep their messages over the summaries a bootstrap sends.
  const agentSessions = mergeAgentSessions(current.agentSessions, next.agentSessions)
  const retained = visibleIds ? current.issues.filter(issue => visibleIds.has(issue.id)) : current.issues
  const incoming = visibleIds ? (next.issues ?? []).filter(issue => visibleIds.has(issue.id)) : next.issues ?? []
  let issues = mergeIssueRecords(retained, incoming)
  if (!next.resourceDetailsOmitted) {
    const live = new Set(next.labels.map(label => label.id))
    const deleted = new Set(current.labels.filter(label => !live.has(label.id)).map(label => label.id))
    if (deleted.size) issues = issues.map(issue => stripDeletedIssueLabels(issue, deleted))
  }
  const issueIds = new Set([...current.issues, ...(next.issues ?? [])].map(issue => issue.id))
  if (visibleIds) {
    const projects = new Set(next.projects.map(project => project.id))
    const labels = new Set(next.labels.map(label => label.id))
    const revoked = (id: string) => issueIds.has(id) && !visibleIds.has(id)
    issues = issues.map(issue => ({ ...issue,
      needsDetailRefresh: !issue.isSummary || issue.needsDetailRefresh,
      project: issue.project && projects.has(issue.project.id) ? issue.project : undefined,
      projectMilestoneId: issue.project && projects.has(issue.project.id) ? issue.projectMilestoneId : undefined,
      labels: issue.labels.filter(label => labels.has(label.id)),
      suggestedLabelIds: issue.suggestedLabelIds?.filter(id => labels.has(id)),
      parentId: issue.parentId && revoked(issue.parentId) ? undefined : issue.parentId,
      subIssueIds: issue.subIssueIds?.filter(id => !revoked(id)),
      relations: issue.relations?.filter(relation => !revoked(relation.relatedIssueId)),
    }))
  }
  const keep = new Set(issues.filter(issue => !issue.isSummary).map(issue => issue.id))
  const retainHistory = <T,>(previous: Record<string,T> = {}, fresh: Record<string,T> = {}): Record<string,T> => ({
    ...Object.fromEntries(Object.entries(fresh).filter(([id]) => !issueIds.has(id) || keep.has(id))),
    ...Object.fromEntries(Object.entries(previous).filter(([id]) => keep.has(id))),
  })
  // Paged bootstraps ship no project/initiative updates; keep the ones loaded on demand.
  const retainUpdates = <T,>(previous: Record<string,T[]> = {}, fresh: Record<string,T[]> = {}, alive: { id: string }[] = []): Record<string,T[]> => {
    const ids = new Set(alive.map(entry => entry.id))
    return { ...Object.fromEntries(Object.entries(previous).filter(([id]) => ids.has(id))), ...Object.fromEntries(Object.entries(fresh).filter(([, list]) => list?.length)) }
  }
  return {...next, issues, agentSessions,
    projects: mergeProjectSummaries(next, current.projects, next.projects),
    projectUpdates: retainUpdates(current.projectUpdates, next.projectUpdates, next.projects),
    initiativeUpdates: retainUpdates(current.initiativeUpdates, next.initiativeUpdates, next.initiatives),
    comments: retainHistory(current.comments, next.comments),
    activities: retainHistory(current.activities, next.activities),
    issueHistoryCursors: retainHistory(current.issueHistoryCursors, next.issueHistoryCursors),
    issueCollectionRevision: current.issueCollectionRevision,
  }
}

export function requiresIssueVisibilityCheck(eventType: string) {
  return /^(resync$|workspace\.resync_required$|team[._]|workspace_member[._]|membership\.|issue_permission\.|issue\.(permissions_updated|permission_updated|permission_deleted|shared|unshared)$)/.test(eventType)
}
