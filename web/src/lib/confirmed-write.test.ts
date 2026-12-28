import { describe, expect, it, vi } from 'vitest'
import { ApiError } from '@/lib/api-client'
import { createProjectDocument, hasCreatedDocumentBody, refreshAfterConfirmedWrite, withCreatedDocument, withCreatedProject, withCreatedProjectResource, withUpdatedInitiative, withUpdatedProject } from './confirmed-write'
import { upsertDocument, upsertProject } from './realtime-entity-sync'
import { makeBootstrap, teammate, viewer } from '@/test/fixtures'
import type { FlowDocument, Initiative, Project, ProjectResource } from '@/types/flow'

const created: FlowDocument = {
  id: 'doc-new', title: '', slugId: 'untitled-1', content: '', creator: viewer, teamIds: [], projectIds: ['project-1'], subscriberIds: [],
  favorite: false, revisions: [], createdAt: '2026-12-02T00:00:00Z', updatedAt: '2026-12-02T00:00:00Z',
}
const flush = async () => { for (let i = 0; i < 5; i++) await Promise.resolve() }

describe('project Overview → Create new document after a confirmed create', () => {
  it('opens the editor and returns the project link after the server confirms creation', async () => {
    const commit = vi.fn()
    let confirm!: (document: FlowDocument) => void
    const response = new Promise<FlowDocument>(resolve => { confirm = resolve })
    const create = vi.fn(() => response)
    const pending = createProjectDocument({ projectId: 'project-1', workspaceKey: 'acme', untitled: 'Untitled', create, commit })
    expect(create).toHaveBeenCalledExactlyOnceWith({ title: '', projectIds: ['project-1'] })
    expect(commit).not.toHaveBeenCalled()
    confirm(created)
    const resource = await pending
    expect(resource).toMatchObject({ id: 'doc-new', projectId: 'project-1', type: 'document', title: 'Untitled', url: '/acme/document/untitled-1' })
    expect(commit).toHaveBeenCalledExactlyOnceWith(created, '/acme/document/untitled-1')
  })

  it('rejects only when the create itself fails, without navigating or refreshing', async () => {
    const commit = vi.fn()
    const create = vi.fn(async () => { throw new ApiError('Forbidden', 403) })
    await expect(createProjectDocument({ projectId: 'project-1', workspaceKey: 'acme', untitled: 'Untitled', create, commit })).rejects.toBeInstanceOf(ApiError)
    expect(commit).not.toHaveBeenCalled()
  })
})

describe('confirmed-write helpers', () => {
  it('runs the refresh behind the caller and swallows its failure', async () => {
    const refresh = vi.fn(async () => { throw new ApiError('busy', 503) })
    refreshAfterConfirmedWrite(refresh)
    expect(refresh).not.toHaveBeenCalled()
    await flush()
    expect(refresh).toHaveBeenCalledTimes(1)
  })

  it('also isolates a synchronous refresh failure', async () => {
    const refresh = vi.fn(() => { throw new Error('refresh unavailable') })
    expect(() => refreshAfterConfirmedWrite(refresh)).not.toThrow()
    await flush()
    expect(refresh).toHaveBeenCalledTimes(1)
  })

  it('keeps a project resource already delivered by realtime when its create response arrives', () => {
    const data = makeBootstrap()
    const project = data.projects[0]
    const receipt: ProjectResource = {
      id: 'link-1', projectId: project.id, type: 'link', title: 'Runbook', url: 'https://example.com/runbook',
      pinnedTeamIds: [], createdAt: created.createdAt,
    }
    const local = withCreatedProjectResource(data, receipt)
    expect(local.projects[0].resources).toEqual([receipt])

    const updated = { ...receipt, title: 'Updated runbook' }
    const fromRealtime = upsertProject(data, { ...project, resources: [updated] })
    expect(withCreatedProjectResource(fromRealtime, receipt)).toBe(fromRealtime)

    const second = { ...receipt, id: 'link-2' }
    expect(withCreatedProjectResource(fromRealtime, second).projects[0].resources).toEqual([updated, second])
  })

  it('adds a created document and its project link once', () => {
    const data = makeBootstrap({ documents: [], projects: [{ ...makeBootstrap().projects[0], id: 'project-1', resources: [] }] })
    const next = withCreatedDocument(data, created)
    expect(next.documents.map(item => item.id)).toEqual(['doc-new'])
    expect(next.projects.find(project => project.id === 'project-1')?.resources.map(item => item.id)).toEqual(['doc-new'])
    expect(withCreatedDocument(next, created)).toBe(next)
  })

  it('recognizes an empty body from a create response in a projection that omits details', () => {
    const response = { ...created }
    const next = withCreatedDocument(makeBootstrap({ documents: [], resourceDetailsOmitted: true }), response)
    expect(next.resourceDetailsOmitted).toBe(true)
    expect(hasCreatedDocumentBody(next.documents[0])).toBe(true)
    expect(hasCreatedDocumentBody({ ...response })).toBe(false)
  })

  it.each([false, true])('retains a confirmed body across a realtime echo (echo first: %s)', echoFirst => {
    const data = makeBootstrap({ documents: [], resourceDetailsOmitted: true })
    const summary = { ...created, version: 1 }
    const response = { ...summary, content: 'Template body' }
    const next = echoFirst
      ? withCreatedDocument(upsertDocument(data, summary), response)
      : upsertDocument(withCreatedDocument(data, response), summary)
    expect(hasCreatedDocumentBody(next.documents[0])).toBe(true)
    expect(next.documents[0].content).toBe('Template body')
    for (const newer of [{ ...summary, version: 2 }, { ...summary, updatedAt: '2026-12-02T03:00:00Z' }]) {
      const updated = upsertDocument(next, newer)
      expect(hasCreatedDocumentBody(updated.documents[0])).toBe(false)
      expect(updated.documents[0].content).toBe('')
    }
  })

  it('does not replace a newer revision with a late create response', () => {
    const data = makeBootstrap({ documents: [{ ...created, title: 'Edited elsewhere', version: 2 }] })
    expect(withCreatedDocument(data, { ...created, version: 1 })).toBe(data)
  })
})

describe('withCreatedProject', () => {
  const initiatives = [{ id: 'initiative-1', projectIds: ['project-1'] }, { id: 'initiative-2', projectIds: [] }] as unknown as Initiative[]
  const project = { id: 'project-new', initiatives: ['initiative-1'] } as unknown as Project

  it('shows the project and its link on the initiative', () => {
    const data = withCreatedProject(makeBootstrap({ projects: [], initiatives }), project)
    expect(data.projects).toEqual([project])
    expect(data.initiatives.map(item => item.projectIds)).toEqual([['project-1', 'project-new'], []])
  })

  it('keeps a newer copy of the project that is already loaded', () => {
    const held = { ...project, initiatives: ['initiative-2'] }
    const data = withCreatedProject(makeBootstrap({ projects: [held], initiatives }), project)
    expect(data.projects).toEqual([held])
    expect(data.initiatives.map(item => item.projectIds)).toEqual([['project-1'], ['project-new']])
  })
})

describe('withUpdatedProject', () => {
  const held = { id: 'project-1', name: 'Before', teamIds: ['team-1'], initiatives: ['initiative-1'], dependencyIds: ['project-2'] } as unknown as Project
  const other = { id: 'project-2', name: 'Other', teamIds: [], initiatives: [], dependencyIds: [] } as unknown as Project
  const data = makeBootstrap({ projects: [held, other] })

  it('takes the links that the answer names', () => {
    const answer = { ...held, name: 'After', initiatives: [], dependencyIds: [] }
    expect(withUpdatedProject(data, answer, {}).projects).toEqual([answer, other])
  })

  it('keeps a separately confirmed milestone description when a project rename arrives later', () => {
    const milestone = { id: 'm', projectId: held.id, name: 'One', description: 'New', createdAt: '', updatedAt: '2026-12-01T10:00:03Z' }
    const current = { ...held, updatedAt: '2026-12-01T10:00:01Z', milestones: [milestone] }
    const answer = { ...held, name: 'After', updatedAt: '2026-12-01T10:00:02Z',
      milestones: [{ ...milestone, description: 'Old', updatedAt: current.updatedAt }] }
    const next = withUpdatedProject(makeBootstrap({ projects: [current] }), answer, {})
    expect(next.projects[0]).toEqual({ ...answer, milestones: [milestone] })
  })

  it('keeps the teams and links when the answer leaves them out', () => {
    const answer = { id: 'project-1', name: 'After' } as unknown as Project
    expect(withUpdatedProject(data, answer, {}).projects).toEqual([{ ...held, name: 'After' }, other])
    expect(withUpdatedProject(data, answer, { teamIds: ['team-2'], initiatives: ['initiative-2'], dependencyIds: [] }).projects[0])
      .toEqual({ ...held, name: 'After', teamIds: ['team-2'], initiatives: ['initiative-2'], dependencyIds: [] })
  })

  it('takes the dependencies from the relations that were sent when the answer leaves them out', () => {
    const answer = { id: 'project-1', name: 'After' } as unknown as Project
    const relations = [{ projectId: 'project-2', type: 'blocked_by' as const }, { projectId: 'project-3', type: 'blocked_by' as const }, { projectId: 'project-4', type: 'blocks' as const }]
    expect(withUpdatedProject(data, answer, { dependencyRelations: relations }).projects[0].dependencyIds).toEqual(['project-2', 'project-3'])
    expect(withUpdatedProject(data, answer, { dependencyIds: ['project-5', 'project-2'], dependencyRelations: relations }).projects[0].dependencyIds).toEqual(['project-5', 'project-2', 'project-3'])
    expect(withUpdatedProject(data, answer, { dependencyRelations: [] }).projects[0].dependencyIds).toEqual([])
    expect(withUpdatedProject(data, { ...answer, dependencyIds: ['project-6'] }, { dependencyRelations: relations }).projects[0].dependencyIds).toEqual(['project-6'])
  })
})

describe('withUpdatedInitiative', () => {
  const held = { id: 'initiative-1', name: 'Before', contributingTeamIds: ['team-1'], projectIds: ['project-1'], parentInitiativeIds: ['initiative-2'] } as unknown as Initiative
  const other = { id: 'initiative-2', name: 'Other', contributingTeamIds: [], projectIds: [], parentInitiativeIds: [] } as unknown as Initiative
  const projects = [{ id: 'project-1', initiatives: ['initiative-1'] }, { id: 'project-2', initiatives: [] }] as unknown as Project[]
  const data = makeBootstrap({ projects, initiatives: [held, other] })

  it('keeps the complete initiative summary row when the owner reply arrives last', () => {
    const first = { ...held, summary: 'Old', priority: 1, priorityLabel: 'Urgent', owner: viewer, updatedAt: '2026-12-01T10:00:00.123001Z' }
    const second = { ...first, owner: teammate, updatedAt: '2026-12-01T10:00:00.123002Z' }
    const third = { ...second, summary: 'New', updatedAt: '2026-12-01T10:00:00.123003Z' }
    const prioritized = withUpdatedInitiative(data, first, {})
    const saved = withUpdatedInitiative(prioritized, third, {})
    expect(withUpdatedInitiative(saved, second, {}).initiatives[0]).toEqual(third)
  })

  it('keeps both sides of the links when a delayed rename predates the held initiative', () => {
    const current = { ...data, initiatives: [{ ...held, updatedAt: '2026-12-01T10:00:02Z' }, other] }
    const answer = { ...held, name: 'Earlier', projectIds: ['project-2'], updatedAt: '2026-12-01T10:00:01Z' }
    expect(withUpdatedInitiative(current, answer, {})).toEqual(current)
  })

  it('takes the links that the answer names, on both sides', () => {
    const answer = { ...held, name: 'After', projectIds: ['project-2'], parentInitiativeIds: [] }
    const next = withUpdatedInitiative(data, answer, {})
    expect(next.initiatives).toEqual([answer, other])
    expect(next.projects.map(item => item.initiatives)).toEqual([[], ['initiative-1']])
  })

  it('keeps the teams and links when the answer leaves them out', () => {
    const answer = { id: 'initiative-1', name: 'After' } as unknown as Initiative
    const next = withUpdatedInitiative(data, answer, {})
    expect(next.initiatives).toEqual([{ ...held, name: 'After' }, other])
    expect(next.projects.map(item => item.initiatives)).toEqual([['initiative-1'], []])
    expect(withUpdatedInitiative(data, answer, { projectIds: ['project-2'] }).projects.map(item => item.initiatives)).toEqual([[], ['initiative-1']])
  })

  it('keeps the links of the projects when an initiative that is not held is answered without them', () => {
    const answer = { id: 'initiative-1', name: 'After' } as unknown as Initiative
    expect(withUpdatedInitiative({ ...data, initiatives: [other] }, answer, {}).projects.map(item => item.initiatives)).toEqual([['initiative-1'], []])
  })
})
