import { isBuiltInProjectStatus } from '@/lib/project-status'
import { isBuiltInWorkflowState } from '@/lib/team-workflow'

export function isBuiltInStatusOption(option: { id: string; label: string; kind?: string; stateType?: string; projectType?: string }) {
  if (option.kind === 'status' && option.stateType) return isBuiltInWorkflowState({ id: option.id, name: option.label, type: option.stateType })
  return option.kind === 'projectStatus' && isBuiltInProjectStatus(option.label, option.projectType)
}
