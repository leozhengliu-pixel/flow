import { explorerDataIndex } from '@/components/issue-explorer/issue-explorer-model'
import { commonIssueLabels } from '@/lib/labels'
import { createContext, use, useCallback, useContext, useMemo } from 'react'
import { useFlowRowShortcuts } from '@/components/ui/menu-shortcuts'
import type { BootstrapData, Issue, IssueUpdateInput, TeamSettings } from '@/types/flow'
import type { IssueConversionKind } from '@/components/issue/issue-options-menu'
import { resolvedTeamSettings } from '@/lib/team-hierarchy'
import type { MyIssuesCreateContext, MyIssuesRowPropertyOptions } from './my-issues-list'

/**
 * Host callbacks for the full row context menu. Pages that render issue lists provide this once;
 * every row menu below them gets the same actions.
 */
export interface IssueRowActionContextValue {
  data: BootstrapData
  issuesById?: ReadonlyMap<string, Issue>
  onUpdateIssue: (issueId: string, input: IssueUpdateInput) => Promise<unknown>
  onDeleteIssues?: (issueIds: string[]) => Promise<void>
  onOpenIssue?: (issue: Issue) => void
  onCreateIssue?: (context: MyIssuesCreateContext) => void
  /** Uses the same conversion handler as the issue detail actions menu. */
  onConvertIssue?: (issue: Issue, kind: IssueConversionKind) => Promise<void>
}

export const IssueRowActionContext = createContext<IssueRowActionContextValue | undefined>(undefined)

export function useIssueRowActions() { return useContext(IssueRowActionContext) }

export function rowDirectory(data: BootstrapData) {
  const { users, states, labels, cyclesById, projectsById } = explorerDataIndex(data)
  return { users, states, labels, cyclesById, projectsById, viewerRole: data.viewerRole, preventGuestAgents: data.workspaceSettings?.preventGuestAgents }
}
export const RowDirectoryContext = createContext<ReturnType<typeof rowDirectory> | undefined>(undefined)

export function useRowDirectory() {
  const directory = use(RowDirectoryContext)
  if (directory) return directory
  const actions = use(IssueRowActionContext)
  return actions && rowDirectory(actions.data)
}

type Options = MyIssuesRowPropertyOptions
export const RowLabelsContext = createContext<(options: Options, teamId?: string) => Options['labels']>(options => options.labels)

export function useRowLabels({ teams, teamSettings }: BootstrapData) {
  return useMemo(() => createRowLabels(teams, teamSettings), [teams, teamSettings])
}

function createRowLabels(teams: BootstrapData['teams'], teamSettings: BootstrapData['teamSettings']) {
  const cache = new WeakMap<Options['labels'], Map<string | undefined, Options['labels']>>()
  return ({ labels }: Options, teamId?: string) => {
    const scoped = cache.get(labels) ?? new Map<string | undefined, Options['labels']>()
    cache.set(labels, scoped)
    if (!scoped.has(teamId)) scoped.set(teamId, commonIssueLabels(labels, [teamId], { teams, teamSettings }))
    return scoped.get(teamId)!
  }
}

export function useIssueRowShortcuts(enabled = true) {
  const actions = useIssueRowActions()
  useFlowRowShortcuts(['⌘ ⇧ M'], Boolean(enabled && actions && actions.data.viewerRole !== 'guest'))
}

/**
 * Estimate settings (inheritance resolved) for a row's team. Returns undefined
 * for every team when the list is rendered outside an issue page provider.
 */
export function useTeamEstimateSettings() {
  const resolve = use(IssueEstimateContext)
  const fallback = useEstimateResolver(resolve ? undefined : use(IssueRowActionContext)?.data.teamSettings)
  return resolve ?? fallback
}

export const IssueEstimateContext = createContext<ReturnType<typeof useEstimateResolver> | undefined>(undefined)

export function useEstimateResolver(teamSettings?: BootstrapData['teamSettings']) {
  return useCallback((teamId?: string): TeamSettings | undefined => teamId && teamSettings ? resolvedTeamSettings(teamSettings, teamId) : undefined, [teamSettings])
}
