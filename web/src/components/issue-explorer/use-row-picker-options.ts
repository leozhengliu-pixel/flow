import { useDepsSnapshot } from '@/hooks/use-deps-snapshot'
import type { BootstrapData, Issue } from '@/types/flow'
import type { MyIssuesFilterKey } from '@/components/my-issues/my-issues-surface'
import { explorerFilterOptions, explorerDueDateOptions, explorerOptionStates, explorerPickerOptions, explorerPropertyOptions, explorerStatusOptions, once } from './issue-explorer-model'

export function useRowPickerOptions(data: BootstrapData, issues: Issue[]) {
  const today = explorerDueDateOptions()[1].id
  const states = explorerOptionStates(data, issues)
  const status = useDepsSnapshot([data.states, data.teamSettings, ...states], () => explorerStatusOptions(states))
  const pickerOptions = useDepsSnapshot([
    status, data.users, data.labels, data.labelGroups, data.projects, data.cycles, today,
    data.viewerRole, data.workspaceSettings?.preventGuestAgents, data.workspaceSettings?.invitePermission, data.sync?.authzEpoch,
  ], () => explorerPickerOptions(data, status))
  const rowOptions = useDepsSnapshot([data, issues, pickerOptions], () => once(() => explorerPropertyOptions(data, issues, pickerOptions)))
  // The root needs only availability. Most fields always include a choice such as “No project”.
  const filterOptions = Object.assign((field: MyIssuesFilterKey) => explorerFilterOptions(field, rowOptions), {
    available(field: MyIssuesFilterKey, requireId = false) {
      if (field === 'cycle') return !requireId || data.cycles.some(cycle => cycle.id)
      if (field === 'externalSource') return !requireId || issues.some(issue => issue.externalSource)
      if (field === 'customers') return data.workspaceSettings?.featureFlags?.['customer-requests'] !== false
      if (field === 'creator') return data.users.some(user => user.active)
      return field === 'team' ? data.teams.length > 0 : field === 'status' ? status.length > 0 : true
    },
  })
  return { pickerOptions, rowOptions, filterOptions }
}
