export type IssueNavigationCursor = { key: string; index: number }

export type IssueNavigationPage = {
  ids: string[]
  workspaceKey: string
  start: number
  total: number
  previous?: (signal: AbortSignal) => Promise<IssueNavigationPage | undefined>
  next?: (signal: AbortSignal) => Promise<IssueNavigationPage | undefined>
}

const pages = new Map<string, IssueNavigationPage>()

export function issueNavigationCursor(state: unknown): IssueNavigationCursor | undefined {
  const value = (state as { issueNavigation?: Partial<IssueNavigationCursor> } | null)?.issueNavigation
  if (typeof value?.key === 'string' && typeof value.index === 'number' && Number.isSafeInteger(value.index)) return { key: value.key, index: value.index }
}

export function keepIssueNavigationPage(page: IssueNavigationPage, index: number): IssueNavigationCursor {
  const key = crypto.randomUUID()
  pages.set(key, page)
  while (pages.size > 12) pages.delete(pages.keys().next().value!)
  return { key, index }
}

export function issueNavigationPage(cursor: IssueNavigationCursor | undefined, workspaceKey: string, issueId: string) {
  if (!cursor) return
  const page = pages.get(cursor.key)
  if (!page || page.workspaceKey !== workspaceKey || page.ids[cursor.index] !== issueId) return
  return page
}

export async function stepIssueNavigation(page: IssueNavigationPage, cursor: IssueNavigationCursor, direction: 'previous' | 'next', signal: AbortSignal) {
  const index = cursor.index + (direction === 'next' ? 1 : -1)
  if (page.ids[index]) return { id: page.ids[index], cursor: { ...cursor, index }, ids: page.ids }
  const adjacent = await page[direction]?.(signal)
  if (!adjacent?.ids.length || signal.aborted) return
  const edge = direction === 'next' ? 0 : adjacent.ids.length - 1
  return { id: adjacent.ids[edge], cursor: keepIssueNavigationPage(adjacent, edge), ids: adjacent.ids }
}
