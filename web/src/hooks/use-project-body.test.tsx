import { act, render, screen, waitFor } from '@testing-library/react'
import { useEffect, useState } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { makeBootstrap, project } from '@/test/fixtures'
import type { BootstrapData, FlowDocument, Project } from '@/types/flow'

const api = vi.hoisted(() => ({ request: vi.fn(), getDocument: vi.fn() }))
vi.mock('@/lib/api-client', async original => ({ ...await original<object>(), request: api.request }))
vi.mock('@/lib/api', async original => ({ ...await original<object>(), getDocument: api.getDocument }))

import { useProjectBody } from './use-project-body'
import { useRouteDocument } from './use-route-document'
import { documentContentPending } from '@/lib/resource-bodies'
import { upsertProject } from '@/lib/realtime-entity-sync'

const omitted = { ...project, description: '', descriptionRevisions: [], descriptionOmitted: true, descriptionPreview: undefined, updatedAt: '2026-12-10T01:00:00Z' } as unknown as Project
const full = { ...omitted, descriptionOmitted: undefined, description: '## Goals\n\nShip the overview', descriptionRevisions: [] } as unknown as Project

const handle: { update?: (next: (current: BootstrapData | null) => BootstrapData | null) => void } = {}

// The App's project overview: it opens once the description is there.
function Overview({ initial }: { initial: BootstrapData }) {
  const [data, setData] = useState<BootstrapData | null>(initial)
  useEffect(() => { handle.update = setData }, [])
  const selected = data?.projects.find(item => item.id === project.id)
  const pending = useProjectBody(data, selected, setData)
  return <p>{pending ? 'pending' : `overview:${selected?.description}`}</p>
}

describe('useProjectBody', () => {
  beforeEach(() => { api.request.mockReset(); api.getDocument.mockReset() })
  afterEach(() => { vi.useRealTimers() })

  it('opens the overview with the description read from the project', async () => {
    api.request.mockResolvedValue(full)
    render(<Overview initial={makeBootstrap({ projects: [omitted] })}/>)
    expect(screen.getByText('pending')).toBeInTheDocument()
    expect(await screen.findByText('overview:## Goals\n\nShip the overview', { normalizer: text => text })).toBeInTheDocument()
    expect(api.request).toHaveBeenCalledTimes(1)
    expect(api.request).toHaveBeenCalledWith('/api/projects/project-1', expect.objectContaining({ headers: { 'X-Workspace-Key': 'workspace' } }))
  })

  it('does not read a project whose description the data already holds', () => {
    render(<Overview initial={makeBootstrap({ projects: [full] })}/>)
    expect(screen.getByText(/^overview:## Goals/)).toBeInTheDocument()
    expect(api.request).not.toHaveBeenCalled()
  })

  it('takes a full copy from a realtime event instead of the read', async () => {
    let resolve!: (value: Project) => void
    api.request.mockReturnValue(new Promise<Project>(done => { resolve = done }))
    render(<Overview initial={makeBootstrap({ projects: [omitted] })}/>)
    expect(screen.getByText('pending')).toBeInTheDocument()
    act(() => handle.update?.(current => current && upsertProject(current, { ...full, description: 'From realtime', updatedAt: '2026-12-10T01:01:00Z' })))
    expect(screen.getByText('overview:From realtime')).toBeInTheDocument()
    // The older read that lands afterwards does not replace it.
    await act(async () => { resolve(full); await Promise.resolve() })
    expect(screen.getByText('overview:From realtime')).toBeInTheDocument()
  })

  it('retries a failed read instead of opening an empty, editable overview', async () => {
    vi.useFakeTimers()
    api.request.mockRejectedValueOnce(new Error('offline')).mockResolvedValue(full)
    render(<Overview initial={makeBootstrap({ projects: [omitted] })}/>)
    await act(async () => { await Promise.resolve() })
    expect(screen.getByText('pending')).toBeInTheDocument()
    await act(async () => { await vi.advanceTimersByTimeAsync(1_000) })
    expect(api.request).toHaveBeenCalledTimes(2)
    expect(screen.getByText(/^overview:## Goals/)).toBeInTheDocument()
  })
})

const document = {
  id: 'document-1', slugId: 'spec-0123456789ab', title: 'Spec', content: 'The whole spec', creator: makeBootstrap().viewer,
  projectIds: [], teamIds: [], subscriberIds: [], favorite: false, createdAt: '2026-12-10T01:00:00Z', updatedAt: '2026-12-10T01:00:00Z', revisions: [],
} satisfies FlowDocument

// The App's document lookup: a copy whose body was left out is not shown until the route read brings it.
function DocumentRoute({ initial }: { initial: BootstrapData }) {
  const [data, setData] = useState<BootstrapData | null>(initial)
  const held = data?.documents.find(item => item.slugId === document.slugId)
  const shown = held && !documentContentPending(held) ? held : undefined
  const state = useRouteDocument({ data, slugId: document.slugId, found: Boolean(shown), setData })
  return <p>{shown ? `open:${shown.content}` : state}</p>
}

describe('document bodies left out of the paged data', () => {
  beforeEach(() => { api.request.mockReset(); api.getDocument.mockReset() })

  it('reads the body before showing the document', async () => {
    api.getDocument.mockResolvedValue(document)
    api.request.mockResolvedValue([])
    const omittedDocument = { ...document, content: '', contentOmitted: true, contentPreview: 'The whole' }
    render(<DocumentRoute initial={makeBootstrap({ issueCollectionPaged: true, documents: [omittedDocument] })}/>)
    expect(screen.getByText('loading')).toBeInTheDocument()
    await waitFor(() => expect(screen.getByText('open:The whole spec')).toBeInTheDocument())
    expect(api.getDocument).toHaveBeenCalledWith(document.slugId, expect.any(AbortSignal), 'workspace')
  })
})
