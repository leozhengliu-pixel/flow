import { beforeEach, describe, expect, it, vi } from 'vitest'

import { makeBootstrap, project, viewer } from '@/test/fixtures'
import type { BootstrapData, FlowDocument, Project } from '@/types/flow'

const api = vi.hoisted(() => ({ request: vi.fn() }))
vi.mock('@/lib/api-client', async original => ({ ...await original<object>(), request: api.request }))

import { documentBodyLoaded } from './resource-window-adapters'
import { applyProjectBody, documentContentPending, loadProjectBody, projectDescriptionPending, projectSummaryText, retainLoadedBodies } from './resource-bodies'
import { mergeWorkspaceMetadata } from './workspace-metadata-refresh'

const omittedProject = { ...project, description: '', descriptionRevisions: [], descriptionOmitted: true, updatedAt: '2026-12-10T01:00:00Z' } as Project
const loadedProject = { ...project, description: '# Plan\n\nThe full description', descriptionRevisions: [{ id: 'revision-1' }], updatedAt: '2026-12-10T01:00:00Z' } as unknown as Project
const document = {
  id: 'document-1', slugId: 'spec-0123456789ab', title: 'Spec', content: 'Full body', contentState: 'state', contentData: { type: 'doc' },
  revisions: [], creator: viewer, projectIds: [], teamIds: ['team-1'], subscriberIds: [], favorite: false,
  createdAt: '2026-12-10T01:00:00Z', updatedAt: '2026-12-10T01:00:00Z', contentVersion: 3,
} as unknown as FlowDocument
const omittedDocument = { ...document, content: '', contentState: undefined, contentData: undefined, revisions: undefined, contentOmitted: true, contentPreview: 'Full' } as unknown as FlowDocument

function data(overrides: Partial<BootstrapData>) {
  return makeBootstrap({ issueCollectionPaged: true, documents: [], ...overrides })
}

beforeEach(() => api.request.mockReset())

describe('project descriptions left out of the paged workspace data', () => {
  it('reads the description once from the project read, for every caller at the same time', async () => {
    let resolve!: (value: Project) => void
    api.request.mockReturnValue(new Promise<Project>(done => { resolve = done }))
    const first = loadProjectBody('workspace', project.id)
    const second = loadProjectBody('workspace', project.id)
    expect(api.request).toHaveBeenCalledTimes(1)
    expect(api.request).toHaveBeenCalledWith('/api/projects/project-1', expect.objectContaining({ headers: { 'X-Workspace-Key': 'workspace' } }))
    resolve(loadedProject)
    await expect(first).resolves.toBe(loadedProject)
    await expect(second).resolves.toBe(loadedProject)
    // A later caller reads again: a settled read is not cached.
    api.request.mockResolvedValue(loadedProject)
    await loadProjectBody('workspace', project.id)
    expect(api.request).toHaveBeenCalledTimes(2)
  })

  it('merges the loaded description and clears the omission markers', () => {
    const current = data({ projects: [{ ...omittedProject, descriptionPreview: 'The full' }] })
    expect(projectDescriptionPending(current.projects[0])).toBe(true)
    const next = applyProjectBody(current, loadedProject)
    expect(next.projects[0]).toMatchObject({ description: '# Plan\n\nThe full description', descriptionRevisions: [{ id: 'revision-1' }] })
    expect(next.projects[0].descriptionOmitted).toBeUndefined()
    expect(next.projects[0].descriptionPreview).toBeUndefined()
    expect(projectDescriptionPending(next.projects[0])).toBe(false)
  })

  it('keeps a full copy a realtime event delivered while the read was in flight', () => {
    const realtime = { ...loadedProject, description: 'Edited by a teammate', updatedAt: '2026-12-10T01:05:00Z' }
    const current = data({ projects: [realtime] })
    expect(applyProjectBody(current, loadedProject)).toBe(current)
  })

  it('shows an older read without clearing the marker, so it is read again after the next change', () => {
    const current = data({ projects: [{ ...omittedProject, updatedAt: '2026-12-10T01:05:00Z' }] })
    const next = applyProjectBody(current, loadedProject)
    expect(next.projects[0]).toMatchObject({ description: '# Plan\n\nThe full description', descriptionOmitted: true, descriptionStale: true })
    expect(projectDescriptionPending(next.projects[0])).toBe(false)
  })

  it('falls back to the preview where a summary would show', () => {
    expect(projectSummaryText({ summary: '', description: '', descriptionPreview: 'Start of the description' })).toBe('Start of the description')
    expect(projectSummaryText({ summary: 'Summary', description: '', descriptionPreview: 'Start' })).toBe('Summary')
    expect(projectSummaryText({ summary: '', description: 'Loaded', descriptionPreview: undefined })).toBe('Loaded')
  })
})

describe('refreshed metadata keeps bodies already loaded', () => {
  it('keeps an unchanged project description and document body', () => {
    const current = data({ projects: [loadedProject], documents: [document] })
    const refreshed = data({ projects: [omittedProject], documents: [omittedDocument] })
    const merged = retainLoadedBodies(current, refreshed)
    expect(merged.projects[0]).toMatchObject({ description: loadedProject.description, descriptionRevisions: loadedProject.descriptionRevisions })
    expect(merged.projects[0].descriptionOmitted).toBeUndefined()
    expect(merged.documents[0]).toMatchObject({ content: 'Full body', contentState: 'state', contentData: { type: 'doc' } })
    expect(merged.documents[0].contentOmitted).toBeUndefined()
    expect(mergeWorkspaceMetadata(current, refreshed).projects[0].description).toBe(loadedProject.description)
  })

  it('keeps showing a changed project body while marking it for a new read', () => {
    const current = data({ projects: [loadedProject], documents: [document] })
    const refreshed = data({ projects: [{ ...omittedProject, updatedAt: '2026-12-10T02:00:00Z' }], documents: [{ ...omittedDocument, contentVersion: 4 }] })
    const merged = retainLoadedBodies(current, refreshed)
    expect(merged.projects[0]).toMatchObject({ description: loadedProject.description, descriptionOmitted: true, descriptionStale: true, updatedAt: '2026-12-10T02:00:00Z' })
    expect(projectDescriptionPending(merged.projects[0])).toBe(false)
    expect(merged.documents[0]).toMatchObject({ content: 'Full body', contentOmitted: true, contentStale: true, contentVersion: 4 })
    expect(documentContentPending(merged.documents[0])).toBe(false)
  })

  it('leaves records that were never loaded as they came', () => {
    const current = data({ projects: [omittedProject], documents: [omittedDocument] })
    const refreshed = data({ projects: [omittedProject], documents: [omittedDocument] })
    expect(retainLoadedBodies(current, refreshed)).toBe(refreshed)
  })
})

describe('document bodies left out of the paged workspace data', () => {
  it('reads an omitted body before a document action uses it', () => {
    const paged = data({ documents: [omittedDocument] })
    expect(documentContentPending(omittedDocument)).toBe(true)
    expect(documentBodyLoaded(paged, omittedDocument)).toBe(false)
    expect(documentBodyLoaded(data({ documents: [document] }), document)).toBe(true)
  })
})
