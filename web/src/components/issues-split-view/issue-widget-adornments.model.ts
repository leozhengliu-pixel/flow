import type { CodeReview } from '@/types/flow'

export type PullRequestLifecycle = 'open' | 'inReview' | 'approved' | 'merged' | 'closed' | 'draft'

export interface IssueWidgetAdornmentsModel {
  pullRequestLifecycle?: PullRequestLifecycle
  mixedPullRequestStates?: boolean
  pullRequestCount: number
  blockedByCount: number
  blockingCount: number
  /** Ids of the issues behind the counts (hover card). The paged list only carries these, not the issues. */
  blockedByIds?: readonly string[]
  blockingIds?: readonly string[]
}

/** Prefer merged > closed > approved > inReview > open > draft for row chrome. */
export function resolvePullRequestLifecycle(
  reviews: Array<Pick<CodeReview, 'status' | 'draft'>>,
): PullRequestLifecycle | undefined {
  return pullRequestSummary(reviews).pullRequestLifecycle
}

export function pullRequestSummary(reviews: Array<Pick<CodeReview, 'status' | 'draft'>>) {
  if (!reviews.length) return { pullRequestLifecycle: undefined }
  const statuses = reviews.map(review => review.draft && review.status === 'open' ? 'draft' as const : review.status)
  const rank: PullRequestLifecycle[] = ['merged', 'closed', 'approved', 'inReview', 'open', 'draft']
  const pullRequestLifecycle = rank.find(status => statuses.includes(status)) ?? statuses[0]
  const mixed = statuses.some(status => status !== pullRequestLifecycle)
  return { pullRequestLifecycle, ...(mixed && { mixedPullRequestStates: true }) }
}

export function countRelationTypes(relationTypes: string[] | undefined, type: string) {
  return relationTypes?.filter((value) => value === type).length ?? 0
}

export function buildIssueWidgetAdornments(input: {
  reviews?: Array<Pick<CodeReview, 'status' | 'draft'>>
  relationTypes?: string[]
  pullRequestCount?: number
}): IssueWidgetAdornmentsModel {
  const reviews = input.reviews ?? []
  return {
    ...pullRequestSummary(reviews),
    pullRequestCount: input.pullRequestCount ?? reviews.length,
    blockedByCount: countRelationTypes(input.relationTypes, 'blocked_by'),
    blockingCount: countRelationTypes(input.relationTypes, 'blocks'),
  }
}
