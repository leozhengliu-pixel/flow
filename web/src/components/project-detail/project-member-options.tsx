import { Avatar } from '@/components/issue/issue-row'
import { usePeopleDirectory } from '@/components/property/people-context'
import type { Project, User } from '@/types/flow'

export function useProjectMemberOptions(project: Project) {
  const { members } = usePeopleDirectory()
  return (user: User) => {
    if (members.get(user.id)?.status === 'departed' && !project.memberIds?.includes(user.id)) return []
    const suspended = members.get(user.id)?.status === 'suspended'
    const lead = project.lead?.id === user.id
    return {
      id: user.id, label: user.displayName, person: user, i18nIgnore: true,
      icon: <Avatar id={user.id} name={user.displayName}/>,
      disabled: suspended && !project.memberIds?.includes(user.id),
      end: lead ? 'Project lead' : suspended ? 'Suspended' : undefined,
    }
  }
}
