import { describe, expect, it, vi } from 'vitest'
import { ApiError } from '@/lib/api-client'
import { createProjectDocument, hasCreatedDocumentBody, projectDocumentResource, refreshAfterConfirmedWrite, withCreatedDocument } from './confirmed-write'
import { makeBootstrap, viewer } from '@/test/fixtures'
import type { FlowDocument } from '@/types/flow'

const created: FlowDocument = {
  id: 'doc-new', title: '', slugId: 'untitled-1', content: '', creator: viewer, teamIds: [], projectIds: ['project-1'], subscriberIds: [],
  favorite: false, revisions: [], createdAt: '2026-12-02T00:00:00Z', updatedAt: '2026-12-02T00:00:00Z',
}
const flush = async () => { for (let i = 0; i < 5; i++) await Promise.resolve() }

describe('project Overview → Create new document after a confirmed create', () => {
  const refreshes = {
    'a refresh that never answers': () => vi.fn(() => new Promise<unknown>(() => {})),
    'a refresh that answers 503': () => vi.fn(async () => { throw new ApiError('Workspace snapshot is busy; retry later', 503) }),
  }
  for (const [name, makeRefresh] of Object.entries(refreshes)) {
    it(`opens the document and resolves with its project link with ${name}`, async () => {
      const refresh = makeRefresh(), navigate = vi.fn(), apply = vi.fn()
      const create = vi.fn(async () => created)
      const resource = await createProjectDocument({ projectId: 'project-1', workspaceKey: 'acme', untitled: 'Untitled', create, apply, navigate, refresh })
      expect(create).toHaveBeenCalledTimes(1)
      expect(create).toHaveBeenCalledWith({ title: '', projectIds: ['project-1'] })
      expect(resource).toMatchObject({ id: 'doc-new', projectId: 'project-1', type: 'document', title: 'Untitled', url: '/acme/document/untitled-1' })
      expect(apply).toHaveBeenCalledWith(created, resource)
      expect(navigate).toHaveBeenCalledWith('/acme/document/untitled-1')
      await flush()
      expect(refresh).toHaveBeenCalledTimes(1)
    })
  }

  it('rejects only when the create itself fails, without navigating or refreshing', async () => {
    const refresh = vi.fn(async () => undefined), navigate = vi.fn(), apply = vi.fn()
    const create = vi.fn(async () => { throw new ApiError('Forbidden', 403) })
    await expect(createProjectDocument({ projectId: 'project-1', workspaceKey: 'acme', untitled: 'Untitled', create, apply, navigate, refresh })).rejects.toBeInstanceOf(ApiError)
    await flush()
    expect(navigate).not.toHaveBeenCalled()
    expect(apply).not.toHaveBeenCalled()
    expect(refresh).not.toHaveBeenCalled()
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

  it('adds a created document and its project link once', () => {
    const data = makeBootstrap({ documents: [], projects: [{ ...makeBootstrap().projects[0], id: 'project-1', resources: [] }] })
    const resource = projectDocumentResource('project-1', created, data.workspace.urlKey, 'Untitled')
    const next = withCreatedDocument(data, created, resource)
    expect(next.documents.map(item => item.id)).toEqual(['doc-new'])
    expect(next.projects.find(project => project.id === 'project-1')?.resources.map(item => item.id)).toEqual(['doc-new'])
    expect(withCreatedDocument(next, created, resource)).toEqual(next)
  })

  it('recognizes an empty body from a create response in a projection that omits details', () => {
    const response = { ...created }
    const next = withCreatedDocument(makeBootstrap({ documents: [], resourceDetailsOmitted: true }), response)
    expect(next.resourceDetailsOmitted).toBe(true)
    expect(hasCreatedDocumentBody(next.documents[0])).toBe(true)
    expect(hasCreatedDocumentBody({ ...response })).toBe(false)
  })
})
