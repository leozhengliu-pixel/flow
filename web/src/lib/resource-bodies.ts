import { request } from '@/lib/api-client'
import type { BootstrapData, FlowDocument, Project } from '@/types/flow'

/**
 * The paged workspace data leaves project descriptions and document bodies out
 * (`descriptionOmitted`, `contentOmitted`). The project overview and the
 * document page load them from the record's own read and merge them in.
 *
 * A body that was shown once stays on screen while a newer copy loads: merging
 * refreshed metadata keeps it and marks it stale instead of blanking it.
 */
export type HeldProject = Project & { descriptionStale?: boolean }
export type HeldDocument = FlowDocument & { contentStale?: boolean }

/** The project has no description to show yet (none was ever loaded). */
export function projectDescriptionPending(project: Project | null | undefined): boolean {
  return Boolean(project?.descriptionOmitted && !(project as HeldProject).descriptionStale)
}

/** The document has no body to show yet (none was ever loaded). */
export function documentContentPending(document: FlowDocument | null | undefined): boolean {
  return Boolean(document?.contentOmitted && !(document as HeldDocument).contentStale)
}

/** Summary text, falling back to the description (or its preview when the description was left out). */
export function projectSummaryText(project: Pick<Project, 'summary' | 'description' | 'descriptionPreview'>): string {
  return project.summary || project.description || project.descriptionPreview || ''
}

const pendingProjects = new Map<string, Promise<Project>>()

/** One read per project at a time, shared by the page, intent prefetch and copy actions. */
export function loadProjectBody(workspaceKey: string | undefined, projectId: string): Promise<Project> {
  const key = JSON.stringify([workspaceKey, projectId])
  let pending = pendingProjects.get(key)
  if (!pending) {
    pending = request<Project>(`/api/projects/${encodeURIComponent(projectId)}`, { ...(workspaceKey && { headers: { 'X-Workspace-Key': workspaceKey } }), quiet: true })
      .finally(() => pendingProjects.delete(key))
    pendingProjects.set(key, pending)
  }
  return pending
}

function notOlder(loaded: { updatedAt?: string }, held: { updatedAt?: string }) {
  const loadedAt = Date.parse(loaded.updatedAt ?? ''), heldAt = Date.parse(held.updatedAt ?? '')
  return !Number.isFinite(heldAt) || !Number.isFinite(loadedAt) || loadedAt >= heldAt
}

/** Merge a loaded project's description into the held copy, unless a newer copy arrived meanwhile. */
export function applyProjectBody(data: BootstrapData, loaded: Project): BootstrapData {
  const index = (data.projects ?? []).findIndex(project => project.id === loaded.id)
  if (index < 0) return data
  const held = data.projects[index] as HeldProject
  if (!held.descriptionOmitted) return data
  const body = { description: loaded.description ?? '', descriptionRevisions: loaded.descriptionRevisions ?? [] }
  const projects = data.projects.slice()
  if (notOlder(loaded, held)) {
    const { descriptionOmitted: _omitted, descriptionPreview: _preview, descriptionStale: _stale, ...rest } = held
    projects[index] = { ...rest, ...body }
  } else {
    // The held metadata is newer than the read: show the read's description
    // and keep the marker, so the project's next change reads it again.
    projects[index] = { ...held, ...body, descriptionStale: true } as HeldProject
  }
  return { ...data, projects }
}

/** Keep bodies already loaded when refreshed metadata leaves them out. */
export function retainLoadedBodies(current: BootstrapData, next: BootstrapData): BootstrapData {
  const heldProjects = new Map((current.projects ?? []).map(project => [project.id, project as HeldProject]))
  const heldDocuments = new Map((current.documents ?? []).map(document => [document.id, document as HeldDocument]))
  let projectsChanged = false, documentsChanged = false
  const projects = (next.projects ?? []).map(project => {
    const held = heldProjects.get(project.id)
    if (!project.descriptionOmitted || !held || held.descriptionOmitted && !held.descriptionStale) return project
    projectsChanged = true
    const same = held.updatedAt === project.updatedAt && !held.descriptionStale
    const { descriptionOmitted: _omitted, descriptionPreview: _preview, ...rest } = project
    return same
      ? { ...rest, description: held.description, descriptionRevisions: held.descriptionRevisions }
      : { ...project, description: held.description, descriptionRevisions: held.descriptionRevisions, descriptionStale: true } as HeldProject
  })
  const documents = (next.documents ?? []).map(document => {
    const held = heldDocuments.get(document.id)
    if (!document.contentOmitted || !held || held.contentOmitted && !held.contentStale) return document
    documentsChanged = true
    const body = { content: held.content, contentState: held.contentState, contentData: held.contentData, revisions: held.revisions }
    const same = held.updatedAt === document.updatedAt && held.contentVersion === document.contentVersion && !held.contentStale
    const { contentOmitted: _omitted, contentPreview: _preview, ...rest } = document
    return same ? { ...rest, ...body } : { ...document, ...body, contentStale: true } as HeldDocument
  })
  if (!projectsChanged && !documentsChanged) return next
  return { ...next, projects: projectsChanged ? projects : next.projects, documents: documentsChanged ? documents : next.documents }
}
