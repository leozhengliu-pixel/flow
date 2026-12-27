import { useDepsSnapshot } from '@/hooks/use-deps-snapshot'
import type { BootstrapData } from '@/types/flow'
import type { MyIssuesRowPropertyOptions } from '@/components/my-issues/my-issues-list'
import type { ExplorerPropertyOptions } from './issue-explorer-model'

function choices<T extends { count: number }>(options: T[]) {
  return options.map(option => {
    const { count: _count, ...choice } = option
    return choice
  })
}

/** Rows use directory choices. Only filters, summaries and bulk actions need the live counts. */
export function useRowPickerOptions(data: BootstrapData, options: ExplorerPropertyOptions): MyIssuesRowPropertyOptions {
  // A single-team scope can narrow the workflow even when the directory hasn't changed.
  const status = useDepsSnapshot([data.states, data.teamSettings, ...options.status.map(state => state.id)], () => choices(options.status))
  return useDepsSnapshot([
    status, data.users, data.labels, data.labelGroups, data.projects, data.cycles, options.dueDate[1]?.id,
    data.viewerRole, data.workspaceSettings?.preventGuestAgents, data.workspaceSettings?.invitePermission, data.sync?.authzEpoch,
  ], () => ({
    status, priority: choices(options.priority), assignee: options.assignee, dueDate: options.dueDate,
    labels: choices(options.labels), project: choices(options.project), cycle: choices(options.cycle),
  }))
}
