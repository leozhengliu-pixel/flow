import { useMemo } from 'react'
import { useDepsSnapshot } from '@/hooks/use-deps-snapshot'
import type { BootstrapData, Issue } from '@/types/flow'
import type { MyIssuesRowPropertyOptions } from '@/components/my-issues/my-issues-list'
import { explorerDueDateOptions, explorerOptionStates, explorerPropertyOptions, type ExplorerPropertyOptions } from './issue-explorer-model'

function choices<T extends { count: number }>(options: T[]) {
  return options.map(option => { const { count: _count, ...choice } = option; return choice })
}

/** Rows use directory choices. Only filters, summaries and bulk actions need the live counts. */
export function useRowPickerOptions(data: BootstrapData, issues: Issue[]) {
  const rowOptions = useMemo(() => {
    let options: ExplorerPropertyOptions | undefined
    return () => options ??= explorerPropertyOptions(data, issues)
  }, [data, issues])
  const status = useDepsSnapshot([data.states, data.teamSettings, ...explorerOptionStates(data, issues)], () => choices(rowOptions().status))
  const pickerOptions = useDepsSnapshot<MyIssuesRowPropertyOptions>([
    status, data.users, data.labels, data.labelGroups, data.projects, data.cycles, explorerDueDateOptions()[1].id,
    data.viewerRole, data.workspaceSettings?.preventGuestAgents, data.workspaceSettings?.invitePermission, data.sync?.authzEpoch,
  ], () => {
    const { priority, assignee, dueDate, labels, project, cycle } = rowOptions()
    return { status, priority: choices(priority), assignee, dueDate, labels: choices(labels), project: choices(project), cycle: choices(cycle) }
  })
  return { pickerOptions, rowOptions }
}
