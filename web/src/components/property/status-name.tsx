import { useOptionalTranslate } from '@/i18n/i18n'
import { isBuiltInProjectStatus } from '@/lib/project-status'
import { workflowStateName } from '@/lib/team-workflow'

type Status = { id?: string; type: string; name: string }

export function StatusName(props: { state: Status } | { projectStatus: Status }) {
  const t = useOptionalTranslate()
  if ('state' in props) return <span data-i18n-ignore>{workflowStateName(props.state, t)}</span>
  const { name, type } = props.projectStatus
  return <span data-i18n-ignore>{isBuiltInProjectStatus(name, type) ? t(name) : name}</span>
}
