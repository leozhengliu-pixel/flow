import { useEffect, useState, type Dispatch, type SetStateAction } from 'react'
import { applyProjectBody, loadProjectBody, projectDescriptionPending } from '@/lib/resource-bodies'
import type { BootstrapData, Project } from '@/types/flow'

/**
 * The paged workspace data leaves project descriptions out. While a project
 * is open, read its description from the project's own read and merge it in;
 * a failed read is retried with backoff. Returns true until there is a
 * description to show, so the overview opens with it instead of filling in.
 */
export function useProjectBody(data: BootstrapData | null | undefined, project: Project | null | undefined, setData: Dispatch<SetStateAction<BootstrapData | null>>): boolean {
  const key = project?.descriptionOmitted && data
    ? JSON.stringify([data.workspace.urlKey, data.viewer.id, project.id, project.updatedAt]) : undefined
  const [attempt, setAttempt] = useState({ key, count: 0 })
  const count = attempt.key === key ? attempt.count : 0
  useEffect(() => {
    if (!key) return
    const [workspaceKey, viewerId, projectId] = JSON.parse(key) as [string, string, string]
    let active = true
    let retry: ReturnType<typeof setTimeout> | undefined
    loadProjectBody(workspaceKey, projectId).then(loaded => {
      if (active) setData(current => current?.workspace.urlKey === workspaceKey && current.viewer.id === viewerId ? applyProjectBody(current, loaded) : current)
    }, () => {
      if (active) retry = setTimeout(() => setAttempt({ key, count: count + 1 }), Math.min(30_000, 1_000 * 2 ** Math.min(count, 5)))
    })
    return () => {
      active = false
      if (retry !== undefined) clearTimeout(retry)
    }
  }, [key, count, setData])
  return projectDescriptionPending(project)
}
