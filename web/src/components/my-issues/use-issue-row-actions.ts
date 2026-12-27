import { commonIssueLabels } from '@/lib/labels'
import { createContext, useCallback, useContext, useMemo } from 'react'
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

export function useRowLabels({ labels }: MyIssuesRowPropertyOptions, teamId?: string) {
  const { teams, teamSettings } = useIssueRowActions()?.data ?? {}
  return useMemo(() => teams ? commonIssueLabels(labels, [teamId], { teams, teamSettings: teamSettings ?? {} }) : labels,
    [labels, teamId, teams, teamSettings])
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
  const teamSettings = useIssueRowActions()?.data.teamSettings
  return useCallback((teamId?: string): TeamSettings | undefined => teamId && teamSettings ? resolvedTeamSettings(teamSettings, teamId) : undefined, [teamSettings])
}
