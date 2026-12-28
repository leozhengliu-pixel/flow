import { createContext } from 'react'
import type { ProjectDataGroup, ProjectPageItem } from './projects-data-view'
import { compareTeamWindowDates } from './use-projects-view-state'
import type { ProjectsDisplaySettings } from './projects-display-model'
import type { QueryWindowMetadata } from '@/lib/query-window-api'

export const ProjectWindowTimelineContext = createContext<string[] | undefined>(undefined)

export function projectWindowGroups(groups: ProjectDataGroup[], projects: ProjectPageItem[], metadata?: Partial<QueryWindowMetadata>, display?: ProjectsDisplaySettings): ProjectDataGroup[] {
  if (!metadata?.groups) return groups
  const ordered = new Map(projects.map((project, index) => [project.id, index]))
  const adapt = (group: ProjectDataGroup, parentId?: string): ProjectDataGroup => {
    const total = metadata.groups!.find(item => item.id === group.id && item.parentId === parentId)?.total
    const team = group.id.startsWith('team-') || parentId?.startsWith('team-')
    const rows = [...group.projects].sort((a, b) => (team && display && compareTeamWindowDates(a, b, display)) || ordered.get(a.id)! - ordered.get(b.id)!)
    return { ...group, windowTotal: team && rows.length ? Math.max(total ?? 0, rows.length) : total, projects: rows, subgroups: group.subgroups?.map(subgroup => adapt(subgroup, group.id)) }
  }
  return groups.map(group => adapt(group))
}
