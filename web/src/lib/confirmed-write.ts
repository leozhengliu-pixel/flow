import { isOlderTimestamp } from './updated-at'
import { documentPath } from '@/lib/app-routes'
import type { BootstrapData, FlowDocument, Initiative, Project, ProjectMilestone, ProjectResource, ProjectTemplate } from '@/types/flow'

/**
 * A write the server has confirmed (2xx) is done: a follow-up refresh of the workspace (a full metadata bootstrap on
 * large workspaces, which can take long or answer 503 while the server is busy) runs behind it. It never delays the
 * caller (navigation, closing a dialog) and its failure never turns the confirmed write into a reported failure.
 * Realtime and the next refresh reconcile whatever the local update missed.
 */
export function refreshAfterConfirmedWrite(refresh: () => unknown): void {
  void Promise.resolve().then(refresh).catch(() => undefined)
}

export function withCreatedProjectResource(data: BootstrapData, resource: ProjectResource): BootstrapData {
  const index = data.projects.findIndex(project => project.id === resource.projectId)
  const project = data.projects[index]
  // The realtime project snapshot can arrive before the create response.
  if (!project || project.resources?.some(item => item.id === resource.id)) return data
  const projects = data.projects.slice()
  projects[index] = { ...project, resources: [...(project.resources ?? []), resource] }
  return { ...data, projects }
}

// A create response includes the full body even if the current workspace projection omits document details.
const createdDocumentBodies = new WeakSet<FlowDocument>()

export function hasCreatedDocumentBody(document: FlowDocument): boolean {
  return createdDocumentBodies.has(document)
}

export function retainCreatedDocumentBody(document: FlowDocument, confirmed: FlowDocument): FlowDocument {
  if (!hasCreatedDocumentBody(confirmed) || hasCreatedDocumentBody(document) ||
      document.id !== confirmed.id || document.version !== confirmed.version || document.updatedAt !== confirmed.updatedAt) return document
  const withBody = { ...document, content: confirmed.content, contentData: confirmed.contentData, contentState: confirmed.contentState }
  createdDocumentBodies.add(withBody)
  return withBody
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

/** Adds the created project to the loaded workspace, and to the initiatives it was created with. */
export function withCreatedProject(data: BootstrapData, project: Project): BootstrapData {
  const held = data.projects.find(item => item.id === project.id)
  const linked = new Set((held ?? project).initiatives)
  return {
    ...data,
    projects: held ? data.projects : [project, ...data.projects],
    initiatives: data.initiatives.map(initiative => linked.has(initiative.id) && !initiative.projectIds.includes(project.id) ? { ...initiative, projectIds: [...initiative.projectIds, project.id] } : initiative),
  }
}

type SentProjectLinks = Partial<Pick<Project, 'teamIds' | 'initiatives' | 'dependencyIds'>> & Pick<ProjectTemplate, 'dependencyRelations'>

/** The dependencies that an edit stores: the relations it sends replace the list, together with the IDs it sends. */
function sentDependencyIds({ dependencyIds, dependencyRelations }: SentProjectLinks) {
  if (!dependencyRelations) return dependencyIds
  return [...new Set([...(dependencyIds ?? []), ...dependencyRelations.filter(relation => relation.type === 'blocked_by').map(relation => relation.projectId)])]
}

export function updatedMilestone(held: ProjectMilestone | undefined, milestone: ProjectMilestone) {
  return held && isOlderTimestamp(milestone.updatedAt, held.updatedAt) ? held : milestone
}

export function updatedMilestones(held: Project, project: Project) {
  // Milestone saves update the child independently of the held project timestamp.
  let milestones = project.milestones
  if (held.milestones?.length && milestones?.length) {
    const saved = new Map(held.milestones.map(item => [item.id, item]))
    milestones = milestones.map(item => updatedMilestone(saved.get(item.id), item))
  }
  return milestones
}

/**
 * An edited project as the answer names it. The server leaves its teams and
 * links out of the answer when it could not read them again; the sent or the
 * held ones then stay.
 */
export function updatedProject(held: Project, project: Project, sent: SentProjectLinks): Project {
  return {
    ...project,
    milestones: updatedMilestones(held, project),
    teamIds: project.teamIds ?? sent.teamIds ?? held.teamIds,
    initiatives: project.initiatives ?? sent.initiatives ?? held.initiatives,
    dependencyIds: project.dependencyIds ?? sentDependencyIds(sent) ?? held.dependencyIds,
  }
}

/** Replaces an edited project in the workspace. */
export function withUpdatedProject(data: BootstrapData, project: Project, sent: SentProjectLinks): BootstrapData {
  return { ...data, projects: data.projects.map(item => item.id === project.id ? updatedProject(item, project, sent) : item) }
}

/** withUpdatedProject for an initiative, whose projects name it too. */
export function withUpdatedInitiative(data: BootstrapData, initiative: Initiative, sent: Partial<Pick<Initiative, 'contributingTeamIds' | 'projectIds' | 'parentInitiativeIds'>>): BootstrapData {
  const held = data.initiatives.find(item => item.id === initiative.id)
  if (held && isOlderTimestamp(initiative.updatedAt, held.updatedAt)) return data
  const projectIds = initiative.projectIds ?? sent.projectIds ?? held?.projectIds
  return {
    ...data,
    initiatives: data.initiatives.map(item => item.id !== initiative.id ? item : {
      ...initiative,
      contributingTeamIds: initiative.contributingTeamIds ?? sent.contributingTeamIds ?? item.contributingTeamIds,
      parentInitiativeIds: initiative.parentInitiativeIds ?? sent.parentInitiativeIds ?? item.parentInitiativeIds,
      projectIds: projectIds ?? item.projectIds,
    }),
    // Unknown links, of an initiative that is not held, take none away from the projects.
    projects: !projectIds ? data.projects : data.projects.map(project => ({
      ...project,
      initiatives: projectIds.includes(project.id)
        ? [...new Set([...(project.initiatives ?? []), initiative.id])]
        : (project.initiatives ?? []).filter(id => id !== initiative.id),
    })),
  }
}

/** Mirror project resource links when a document is created, restored or moved. */
export function withCreatedDocumentLinks(data: BootstrapData, document: FlowDocument, previous?: string[]): BootstrapData {
  if (!document.projectIds?.length && !previous?.length) return data
  const linked = new Set(document.projectIds)
  const changedAt = Date.parse(document.updatedAt)
  let projects = data.projects
  data.projects.forEach((project, index) => {
    const add = linked.has(project.id)
    if ((!add && !previous?.includes(project.id)) || add === !!project.resources?.some(resource => resource.id === document.id)) return
    // A newer project snapshot may already reflect removal of this link.
    if (add && Date.parse(project.updatedAt ?? '') > changedAt) return
    if (projects === data.projects) projects = projects.slice()
    const resource = projectDocumentResource(project.id, document, data.workspace.urlKey, 'Untitled')
    projects[index] = { ...project, resources: add ? [...(project.resources ?? []), resource] : project.resources.filter(item => item.id !== document.id) }
  })
  return projects === data.projects ? data : { ...data, projects }
}

/** Adds the committed document and its project links to the loaded workspace. */
export function withCreatedDocument(data: BootstrapData, document: FlowDocument): BootstrapData {
  const index = data.documents.findIndex(item => item.id === document.id)
  const held = data.documents[index]
  if (held && ((held.version ?? 0) > (document.version ?? 0) || Date.parse(held.updatedAt) > Date.parse(document.updatedAt))) return data
  if (held && held.version === document.version && held.updatedAt === document.updatedAt && hasCreatedDocumentBody(held)) {
    return withCreatedDocumentLinks(data, held)
  }
  const committed = held ? { ...document, favorite: held.favorite } : document
  if (typeof committed.content === 'string') createdDocumentBodies.add(committed)
  const documents = index < 0 ? [committed, ...data.documents] : data.documents.slice()
  if (index >= 0) documents[index] = committed
  return withCreatedDocumentLinks({ ...data, documents }, committed)
}

/**
 * Project Overview → Create new document: creates the document linked to the project, records it locally from the
 * create response and opens it once the create is confirmed.
 */
export async function createProjectDocument(deps: {
  projectId: string
  title?: string
  workspaceKey: string
  untitled: string
  create: (input: { title: string; projectIds: string[] }) => Promise<FlowDocument>
  commit: (document: FlowDocument, path: string) => void
}): Promise<ProjectResource> {
  const document = await deps.create({ title: deps.title ?? '', projectIds: [deps.projectId] })
  const resource = projectDocumentResource(deps.projectId, document, deps.workspaceKey, deps.untitled)
  deps.commit(document, resource.url)
  return resource
}
