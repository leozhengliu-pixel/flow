import { documentPath } from '@/lib/app-routes'
import type { BootstrapData, FlowDocument, ProjectResource } from '@/types/flow'

/**
 * A write the server has confirmed (2xx) is done: a follow-up refresh of the workspace (a full metadata bootstrap on
 * large workspaces, which can take long or answer 503 while the server is busy) runs behind it. It never delays the
 * caller (navigation, closing a dialog) and its failure never turns the confirmed write into a reported failure.
 * Realtime and the next refresh reconcile whatever the local update missed.
 */
export function refreshAfterConfirmedWrite(refresh: () => unknown): void {
  void Promise.resolve().then(refresh).catch(() => undefined)
}

// A create response includes the full body even if the current workspace projection omits document details.
const createdDocumentBodies = new WeakSet<FlowDocument>()

export function hasCreatedDocumentBody(document: FlowDocument): boolean {
  return createdDocumentBodies.has(document)
}

/** The project resource the server derives for a document linked to the project (the document's id, its page URL). */
export function projectDocumentResource(projectId: string, document: Pick<FlowDocument, 'id' | 'slugId' | 'title' | 'createdAt'> & { creator?: { id: string } }, workspaceKey: string, untitled: string): ProjectResource {
  return {
    id: document.id,
    projectId,
    type: 'document',
    title: document.title.trim() || untitled,
    url: documentPath(workspaceKey, document),
    pinnedTeamIds: [],
    creatorId: document.creator?.id,
    createdAt: document.createdAt,
  }
}

/** Adds a created document (and its project link) to the loaded workspace, as the create response describes it. */
export function withCreatedDocument(data: BootstrapData, document: FlowDocument, projectResource?: ProjectResource): BootstrapData {
  if (typeof document.content === 'string') createdDocumentBodies.add(document)
  const documents = data.documents.some(item => item.id === document.id) ? data.documents : [document, ...data.documents]
  if (!projectResource) return documents === data.documents ? data : { ...data, documents }
  return {
    ...data,
    documents,
    projects: data.projects.map(project => project.id !== projectResource.projectId || (project.resources ?? []).some(item => item.id === projectResource.id)
      ? project
      : { ...project, resources: [...(project.resources ?? []), projectResource] }),
  }
}

/**
 * Project Overview → Create new document: creates the document linked to the project, records it locally from the
 * create response, opens it at once and refreshes the workspace behind it. Resolves with the project resource once
 * the create is confirmed; rejects only when the create itself fails.
 */
export async function createProjectDocument(deps: {
  projectId: string
  title?: string
  workspaceKey: string
  untitled: string
  create: (input: { title: string; projectIds: string[] }) => Promise<FlowDocument>
  apply: (document: FlowDocument, resource: ProjectResource) => void
  navigate: (path: string) => void
  refresh: () => Promise<unknown>
}): Promise<ProjectResource> {
  const document = await deps.create({ title: deps.title ?? '', projectIds: [deps.projectId] })
  const resource = projectDocumentResource(deps.projectId, document, deps.workspaceKey, deps.untitled)
  deps.apply(document, resource)
  deps.navigate(resource.url)
  refreshAfterConfirmedWrite(deps.refresh)
  return resource
}
