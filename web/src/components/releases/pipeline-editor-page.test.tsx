import { onLocalStoreSessionEnd } from '@/lib/local-store-db'
import { beginSessionFlush, clearSessionCaches, flushBeforeSessionEnd } from '@/lib/session-cache-registry'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { beforeEach, describe, expect, it, vi } from 'vitest'

const api = vi.hoisted(() => ({
  createReleasePipeline: vi.fn(),
  updateReleasePipeline: vi.fn(),
  rotateReleasePipelineAccessKey: vi.fn(),
  revokeReleasePipelineAccessKey: vi.fn(),
  deleteReleasePipeline: vi.fn(),
}))
vi.mock('@/lib/api', async (importOriginal) => ({ ...(await importOriginal<typeof import('@/lib/api')>()), ...api }))

import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap } from '@/test/fixtures'
import type { BootstrapData, ReleasePipeline } from '@/types/flow'

import { PipelineEditorPage } from './pipeline-editor-page'
import { accessKeyState } from './pipeline-settings-model'

function pipelineFor(teamIds: string[], overrides: Partial<ReleasePipeline> = {}): ReleasePipeline {
  return {
    id: 'pipeline-1', slugId: 'app', name: 'App', teamIds, type: 'continuous', production: true,
    stages: ['Released'], stageStatuses: { Released: 'released' }, position: 0, pathFilters: [], autoGenerateReleaseNotes: false, createdAt: '', updatedAt: '',
    ...overrides,
  } as ReleasePipeline
}

function dataFor(role: BootstrapData['viewerRole'], teamRole?: 'owner' | 'member', pipelines: ReleasePipeline[] = []): BootstrapData {
  const base = makeBootstrap({ viewerRole: role })
  const teamId = base.teams[0].id
  return { ...base, releasePipelines: pipelines, teamSettings: {}, teamMembers: teamRole ? [{ teamId, userId: base.viewer.id, role: teamRole, joinedAt: '' }] : [] } as BootstrapData
}

function renderEditor(data: BootstrapData, pipeline?: ReleasePipeline, callbacks: Partial<{ onCreated: (pipeline: ReleasePipeline) => Promise<void>; onChanged: () => Promise<void>; onSaved: (pipeline: ReleasePipeline) => Promise<void> }> = {}, path = '/workspace/settings/releases/pipelines/new') {
  return render(<MemoryRouter initialEntries={[path]}><I18nProvider><PipelineEditorPage data={data} pipeline={pipeline} onCancel={vi.fn()} onSaved={callbacks.onSaved ?? vi.fn().mockResolvedValue(undefined)} onCreated={callbacks.onCreated} onChanged={callbacks.onChanged ?? vi.fn().mockResolvedValue(undefined)}/></I18nProvider></MemoryRouter>)
}

beforeEach(() => {
  localStorage.setItem('flow:locale', 'en')
  for (const fn of Object.values(api)) fn.mockReset()
})

describe('PipelineEditorPage permissions', () => {
  it('lets members create a pipeline', () => {
    renderEditor(dataFor('member'))
    expect(screen.getByRole('textbox', { name: 'Name' })).toBeEnabled()
    expect(screen.getByRole('button', { name: 'Create pipeline' })).toBeInTheDocument()
  })

  it('lets owners of every pipeline team edit it', () => {
    const data = dataFor('member', 'owner')
    renderEditor(data, pipelineFor([data.teams[0].id]))
    expect(screen.queryByRole('note')).toBeNull()
    expect(screen.getByRole('textbox', { name: 'Name' })).toBeEnabled()
    // The reference app autosaves pipeline settings: no Save button.
    expect(screen.queryByRole('button', { name: 'Save changes' })).toBeNull()
  })

  it('shows pipeline settings read-only to other members', () => {
    const data = dataFor('member', 'member')
    renderEditor(data, pipelineFor([data.teams[0].id]))
    expect(screen.getByRole('note')).toHaveTextContent('Only admins and team owners can modify this pipeline')
    expect(screen.getByRole('textbox', { name: 'Name' })).toBeDisabled()
    expect(screen.getByRole('checkbox', { name: 'Production' })).toBeDisabled()
    expect(screen.getByRole('button', { name: 'Releases' })).toBeEnabled()
  })

  it('keeps pipelines without teams admin-managed', () => {
    const { unmount } = renderEditor(dataFor('member', 'owner'), pipelineFor([]))
    expect(screen.getByLabelText('Name')).toBeDisabled()
    unmount()
    renderEditor(dataFor('admin'), pipelineFor([]))
    expect(screen.getByLabelText('Name')).toBeEnabled()
  })
})

describe('new pipeline form', () => {
  it('shows only General and Stages, and hides stages for continuous pipelines', async () => {
    renderEditor(dataFor('admin'))
    expect(screen.getByRole('heading', { name: 'Create a new release pipeline' })).toBeVisible()
    expect(screen.getByRole('link', { name: /Docs/ })).toHaveAttribute('target', '_blank')
    expect(screen.getByText('Collect changes into a release and track its progress over time')).toBeVisible()
    expect(screen.getByText('Common for continuous delivery or frequent deploys')).toBeVisible()
    expect(screen.getByRole('heading', { name: 'Stages' })).toBeVisible()
    for (const hidden of ['Completion', 'Release notes', 'CI setup']) expect(screen.queryByRole('heading', { name: hidden })).toBeNull()
    await userEvent.click(screen.getByRole('radio', { name: /Continuous/ }))
    expect(screen.queryByRole('heading', { name: 'Stages' })).toBeNull()
  })

  it('validates the name and creates with ⌘Enter, then opens the new pipeline', async () => {
    const created = pipelineFor([], { id: 'new', slugId: 'web', name: 'Web', type: 'scheduled' })
    api.createReleasePipeline.mockResolvedValue(created)
    const onCreated = vi.fn().mockResolvedValue(undefined)
    renderEditor(dataFor('admin'), undefined, { onCreated })
    const name = screen.getByRole('textbox', { name: 'Name' })
    fireEvent.change(name, { target: { value: 'x'.repeat(121) } })
    fireEvent.keyDown(name, { key: 'Enter', metaKey: true })
    expect(await screen.findByRole('alert')).toHaveTextContent('Name cannot exceed 120 characters.')
    expect(api.createReleasePipeline).not.toHaveBeenCalled()
    fireEvent.change(name, { target: { value: 'Web' } })
    fireEvent.keyDown(name, { key: 'Enter', ctrlKey: true })
    await waitFor(() => expect(onCreated).toHaveBeenCalledWith(created))
    expect(api.createReleasePipeline).toHaveBeenCalledWith(expect.objectContaining({ name: 'Web', type: 'scheduled', production: true, stages: ['Planned', 'In Progress', 'Released', 'Canceled'] }), 'workspace')
  })

  it('creates continuous pipelines without sending stages', async () => {
    api.createReleasePipeline.mockResolvedValue(pipelineFor([]))
    renderEditor(dataFor('admin'), undefined, { onCreated: vi.fn().mockResolvedValue(undefined) })
    fireEvent.change(screen.getByRole('textbox', { name: 'Name' }), { target: { value: 'Deploys' } })
    await userEvent.click(screen.getByRole('radio', { name: /Continuous/ }))
    await userEvent.click(screen.getByRole('button', { name: 'Create pipeline' }))
    await waitFor(() => expect(api.createReleasePipeline).toHaveBeenCalled())
    expect(api.createReleasePipeline.mock.calls[0][0]).not.toHaveProperty('stages')
  })

  it('prefills a duplicate from ?copyFrom', () => {
    const data = dataFor('admin')
    const source = pipelineFor([data.teams[0].id], { slugId: 'mobile', name: 'Mobile', type: 'scheduled', production: false, stages: ['Planned', 'Beta', 'Released', 'Canceled'], stageStatuses: { Planned: 'planned', Beta: 'inProgress', Released: 'released', Canceled: 'canceled' } })
    renderEditor({ ...data, releasePipelines: [source] }, undefined, {}, '/workspace/settings/releases/pipelines/new?copyFrom=mobile')
    expect(screen.getByRole('textbox', { name: 'Name' })).toHaveValue('Mobile copy')
    expect(screen.getByRole('checkbox', { name: 'Production' })).not.toBeChecked()
    expect(screen.getByText('Beta')).toBeVisible()
  })
})

describe('pipeline settings', () => {
  it('trims a saved pipeline name and follows later renames', async () => {
    const data = dataFor('admin')
    const pipeline = pipelineFor([])
    const onChanged = vi.fn().mockResolvedValue(undefined)
    api.updateReleasePipeline.mockResolvedValueOnce({ ...pipeline, name: 'First' })
    const view = renderEditor(data, pipeline, { onChanged })
    const name = screen.getByLabelText('Name')
    fireEvent.change(name, { target: { value: ' First ' } })
    fireEvent.blur(name)
    await waitFor(() => expect(onChanged).toHaveBeenCalledOnce())
    expect(name).toHaveValue('First')
    view.rerender(<MemoryRouter><I18nProvider><PipelineEditorPage data={data} pipeline={{ ...pipeline, name: 'Second' }} onChanged={onChanged} onCancel={vi.fn()} onSaved={vi.fn()}/></I18nProvider></MemoryRouter>)
    expect(name).toHaveValue('Second')
  })

  it('keeps a pipeline name typed during a rename refresh', async () => {
    const data = dataFor('admin')
    const pipeline = pipelineFor([])
    const renamed = { ...pipeline, name: 'First' }
    const onChanged = vi.fn().mockResolvedValue(undefined)
    api.updateReleasePipeline.mockResolvedValueOnce(renamed).mockResolvedValueOnce({ ...pipeline, name: 'Second' })
    const view = renderEditor(data, { ...pipeline, name: 'Cached' }, { onChanged })
    const refresh = (current: ReleasePipeline) => view.rerender(<MemoryRouter><I18nProvider><PipelineEditorPage data={data} pipeline={current} onChanged={onChanged} onCancel={vi.fn()} onSaved={vi.fn()}/></I18nProvider></MemoryRouter>)
    const name = screen.getByLabelText('Name')
    refresh(pipeline)
    expect(name).toHaveValue(pipeline.name)
    fireEvent.change(name, { target: { value: 'First' } })
    fireEvent.blur(name)
    await waitFor(() => expect(onChanged).toHaveBeenCalledOnce())
    fireEvent.change(name, { target: { value: 'Second' } })
    refresh(renamed)
    expect(name).toHaveValue('Second')
    fireEvent.blur(name)
    await waitFor(() => expect(api.updateReleasePipeline.mock.calls.map(call => call[1])).toEqual([{ name: 'First' }, { name: 'Second' }]))
  })

  it('saves a restored pipeline name before refresh', async () => {
    const pipeline = pipelineFor([])
    const onChanged = vi.fn(() => new Promise<void>(() => {}))
    api.updateReleasePipeline.mockResolvedValueOnce({ ...pipeline, name: 'First' }).mockResolvedValueOnce(pipeline)
    renderEditor(dataFor('admin'), pipeline, { onChanged })
    const name = screen.getByLabelText('Name')
    const rename = (value: string) => act(async () => {
      fireEvent.change(name, { target: { value } })
      fireEvent.blur(name)
    })
    await rename('First')
    expect(onChanged).toHaveBeenCalledOnce()
    await rename(pipeline.name)
    expect(api.updateReleasePipeline.mock.calls.map(call => call[1])).toEqual([{ name: 'First' }, { name: pipeline.name }])
  })

  it('leaves an in-flight rename alone when a reopened field blurs without edits', async () => {
    const pipeline = pipelineFor([])
    let confirm!: () => void
    api.updateReleasePipeline.mockImplementationOnce(() => new Promise(resolve => { confirm = () => resolve({ ...pipeline, name: 'First' }) }))
      .mockResolvedValueOnce(pipeline)
    const view = renderEditor(dataFor('admin'), pipeline)
    const name = screen.getByLabelText('Name')
    fireEvent.change(name, { target: { value: 'First' } })
    fireEvent.blur(name)
    view.unmount()
    renderEditor(dataFor('admin'), pipeline)
    const reopened = screen.getByLabelText('Name')
    fireEvent.focus(reopened)
    fireEvent.blur(reopened)
    await act(async () => { confirm(); await flushBeforeSessionEnd() })
    expect(api.updateReleasePipeline).toHaveBeenCalledExactlyOnceWith(pipeline.id, { name: 'First' }, 'workspace')
  })

  it('saves the restored pipeline name before sign-out', async () => {
    const pipeline = pipelineFor([])
    let confirm!: () => void
    api.updateReleasePipeline.mockImplementationOnce(() => new Promise(resolve => { confirm = () => resolve({ ...pipeline, name: 'First' }) }))
      .mockResolvedValueOnce(pipeline)
    renderEditor(dataFor('admin'), pipeline)
    const name = screen.getByLabelText('Name')
    const rename = (value: string) => {
      fireEvent.change(name, { target: { value } })
      fireEvent.blur(name)
    }
    await act(async () => rename('First'))
    expect(api.updateReleasePipeline).toHaveBeenCalledWith(pipeline.id, { name: 'First' }, 'workspace')
    await act(async () => rename(pipeline.name))
    const logout = beginSessionFlush()
    try {
      expect(api.updateReleasePipeline).toHaveBeenCalledOnce()
      await act(async () => { confirm(); expect(await logout.saved).toBe(true) })
      expect(api.updateReleasePipeline.mock.calls.map(call => call[1])).toEqual([{ name: 'First' }, { name: pipeline.name }])
    } finally { logout.release() }
  })

  it('drops a superseded pipeline retry', async () => {
    const data = dataFor('admin')
    const stop = onLocalStoreSessionEnd(vi.fn(), () => data.viewer.id)
    vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 503 })))
    api.updateReleasePipeline.mockResolvedValue(pipelineFor([]))
    try {
      const view = renderEditor(data, pipelineFor([]))
      const rename = (value: string) => {
        const name = screen.getByLabelText('Name')
        fireEvent.change(name, { target: { value } })
        fireEvent.blur(name)
      }
      await act(async () => {
        window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:viewer', newValue: 'other' }))
        rename('First')
        fireEvent.click(screen.getByRole('checkbox', { name: 'Production' }))
      })
      expect(api.updateReleasePipeline).not.toHaveBeenCalled()
      view.unmount()
      stop()
      renderEditor(data, pipelineFor([]))
      await act(async () => rename('Second'))
      expect(api.updateReleasePipeline).toHaveBeenCalledExactlyOnceWith('pipeline-1', { name: 'Second' }, 'workspace')
      await act(async () => { expect(await flushBeforeSessionEnd()).toBe(true) })
      expect(api.updateReleasePipeline.mock.calls.map(call => call[1])).toEqual([{ name: 'Second' }, { production: false }])
    } finally { stop(); vi.unstubAllGlobals(); clearSessionCaches() }
  })

  it('autosaves the name on blur and toggles immediately', async () => {
    api.updateReleasePipeline.mockResolvedValue(pipelineFor([]))
    const onChanged = vi.fn().mockResolvedValue(undefined)
    renderEditor(dataFor('admin'), pipelineFor([]), { onChanged })
    const name = screen.getByRole('textbox', { name: 'Name' })
    fireEvent.change(name, { target: { value: 'App 2' } })
    fireEvent.blur(name)
    await waitFor(() => expect(api.updateReleasePipeline).toHaveBeenCalledWith('pipeline-1', { name: 'App 2' }, 'workspace'))
    await userEvent.click(screen.getByRole('checkbox', { name: 'Production' }))
    await waitFor(() => expect(api.updateReleasePipeline).toHaveBeenCalledWith('pipeline-1', { production: false }, 'workspace'))
    expect(onChanged).toHaveBeenCalled()
    // Continuous pipelines have no stages or completion settings.
    expect(screen.queryByRole('heading', { name: 'Stages' })).toBeNull()
    expect(screen.queryByRole('heading', { name: 'Completion' })).toBeNull()
  })

  it('edits the release notes template in a rich text editor and links CI docs instead of inline snippets', () => {
    renderEditor(dataFor('admin'), pipelineFor([], { releaseNotesTemplate: '## New' }))
    const template = screen.getByRole('group', { name: 'Template' })
    expect(within(template).getByRole('textbox', { name: 'Release notes template content' })).toHaveAttribute('contenteditable', 'true')
    expect(screen.getByRole('link', { name: /GitHub Action/ })).toHaveAttribute('href', expect.stringContaining('release-automation.md#github-actions'))
    expect(screen.getByRole('link', { name: /Release API/ })).toHaveAttribute('target', '_blank')
    expect(screen.queryByText('/api/release-ci/sync')).toBeNull()
  })

  it('generates an access key once, then shows its status and enables path filters', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.assign(navigator, { clipboard: { writeText } })
    api.rotateReleasePipelineAccessKey.mockResolvedValue({ pipelineId: 'pipeline-1', prefix: 'flow_release_abc', secret: 'flow_release_secret', createdAt: '2026-10-01T00:00:00Z' })
    const data = dataFor('admin')
    const { rerender } = renderEditor(data, pipelineFor([]))
    expect(screen.getByText('No access key has been generated yet.')).toBeVisible()
    expect(screen.getByRole('textbox', { name: 'Path filters' })).toBeEnabled()
    expect(screen.getByText(/Generate an access key to configure path filters/)).toBeVisible()
    await userEvent.click(screen.getByRole('button', { name: 'Generate access key' }))
    expect(await screen.findByText('flow_release_secret')).toBeVisible()
    expect(writeText).toHaveBeenCalledWith('flow_release_secret')
    expect(screen.getByText('This access key will not be visible again. Please copy it now.')).toBeVisible()
    const withKey = pipelineFor([], { accessKeyPrefix: 'flow_release_abc', accessKeyCreatedAt: new Date().toISOString(), accessKeyLastUsedAt: new Date().toISOString() })
    rerender(<MemoryRouter><I18nProvider><PipelineEditorPage data={data} pipeline={withKey} onCancel={vi.fn()} onSaved={vi.fn()} onChanged={vi.fn().mockResolvedValue(undefined)}/></I18nProvider></MemoryRouter>)
    const keySection = screen.getByRole('group', { name: 'Access key' })
    expect(within(keySection).getByText('Active')).toBeVisible()
    expect(within(keySection).getByText(/Last used/)).toBeVisible()
    expect(screen.getByRole('textbox', { name: 'Path filters' })).toBeEnabled()
  })

  it('rotates with a grace period unless revoked immediately, and revokes', async () => {
    api.rotateReleasePipelineAccessKey.mockResolvedValue({ pipelineId: 'pipeline-1', prefix: 'p', secret: 'flow_release_next', createdAt: '' })
    api.revokeReleasePipelineAccessKey.mockResolvedValue(pipelineFor([]))
    Object.assign(navigator, { clipboard: { writeText: vi.fn().mockResolvedValue(undefined) } })
    const user = userEvent.setup()
    renderEditor(dataFor('admin'), pipelineFor([], { accessKeyPrefix: 'flow_release_abc', accessKeyCreatedAt: new Date().toISOString() }))
    await user.click(screen.getByRole('button', { name: 'Access key actions' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Rotate' }))
    const rotate = await screen.findByRole('dialog', { name: 'Rotate access key?' })
    expect(rotate).toHaveTextContent('continue working for 1 hour')
    await user.click(within(rotate).getByRole('checkbox', { name: 'Revoke old key immediately (no grace period)' }))
    await user.click(within(rotate).getByRole('button', { name: 'Rotate' }))
    await waitFor(() => expect(api.rotateReleasePipelineAccessKey).toHaveBeenCalledWith('pipeline-1', { revokeImmediately: true }))
    await user.click(screen.getByRole('button', { name: 'Access key actions' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Revoke' }))
    const revoke = await screen.findByRole('dialog', { name: 'Revoke access key?' })
    await user.click(within(revoke).getByRole('button', { name: 'Revoke' }))
    await waitFor(() => expect(api.revokeReleasePipelineAccessKey).toHaveBeenCalledWith('pipeline-1', false))
  })

  it('asks for the pipeline name before deleting', async () => {
    api.deleteReleasePipeline.mockResolvedValue(undefined)
    const onSaved = vi.fn().mockResolvedValue(undefined)
    const user = userEvent.setup()
    renderEditor(dataFor('admin'), pipelineFor([]), { onSaved })
    await user.click(screen.getByRole('button', { name: 'Pipeline options' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Delete' }))
    const dialog = await screen.findByRole('dialog', { name: 'Delete the pipeline "App"?' })
    const confirm = within(dialog).getByRole('button', { name: 'Delete' })
    expect(confirm).toBeDisabled()
    await user.type(within(dialog).getByRole('textbox', { name: 'Pipeline name' }), 'App')
    await user.click(confirm)
    await waitFor(() => expect(api.deleteReleasePipeline).toHaveBeenCalledWith('pipeline-1'))
    expect(onSaved).toHaveBeenCalled()
  })
})

describe('access key state', () => {
  it('derives the access key state', () => {
    const now = Date.parse('2026-10-10T00:00:00Z')
    expect(accessKeyState({}, now)).toBe('none')
    expect(accessKeyState({ accessKeyPrefix: 'p' }, now)).toBe('active')
    expect(accessKeyState({ accessKeyPrefix: 'p', accessKeyRevokedAt: '2026-10-10T00:30:00Z' }, now)).toBe('expiring')
    expect(accessKeyState({ accessKeyPrefix: 'p', accessKeyRevokedAt: '2026-10-09T23:00:00Z' }, now)).toBe('none')
  })
})

describe('pipeline settings painted from cached data', () => {
  it('shows the stages the server confirms', () => {
    const data = dataFor('admin')
    const cached = pipelineFor([data.teams[0].id], { type: 'scheduled', stages: ['Planned', 'Beta', 'Released'], stageStatuses: { Planned: 'planned', Beta: 'inProgress', Released: 'released' } })
    const view = renderEditor(data, cached, {}, '/workspace/settings/releases/pipelines/app')
    expect(screen.getByText('Beta')).toBeInTheDocument()
    const confirmed: ReleasePipeline = { ...cached, stages: ['Planned', 'Gamma', 'Released'], stageStatuses: { Planned: 'planned', Gamma: 'inProgress', Released: 'released' } }
    view.rerender(<MemoryRouter initialEntries={['/workspace/settings/releases/pipelines/app']}><I18nProvider><PipelineEditorPage data={data} pipeline={confirmed} onCancel={vi.fn()} onSaved={vi.fn()} /></I18nProvider></MemoryRouter>)
    expect(screen.getByText('Gamma')).toBeInTheDocument()
    expect(screen.queryByText('Beta')).not.toBeInTheDocument()
  })
})

it('saves submitted stages and the last template once on leave', async () => {
  vi.useFakeTimers()
  try {
    const data = dataFor('admin')
    const view = renderEditor(data, pipelineFor([data.teams[0].id], { type: 'scheduled' }))
    const stages = within(screen.getByRole('list', { name: 'Stages' }))
    fireEvent.click(stages.getByLabelText('Create new release stage'))
    fireEvent.change(stages.getByLabelText('Name'), { target: { value: 'Beta' } })
    fireEvent.click(stages.getByLabelText('Submit'))
    const template = screen.getByLabelText('Release notes template content') as HTMLElement & { editor: import('@tiptap/core').Editor }
    act(() => { template.editor.commands.insertContent('Last template') })
    expect(template).toHaveTextContent('Last template')
    api.updateReleasePipeline.mockResolvedValue(pipelineFor([]))
    expect(api.updateReleasePipeline).not.toHaveBeenCalled()
    view.unmount()
    expect(api.updateReleasePipeline).toHaveBeenCalledWith('pipeline-1', expect.objectContaining({ stages: expect.arrayContaining(['Beta']) }), 'workspace')
    expect(api.updateReleasePipeline).toHaveBeenCalledWith('pipeline-1', { releaseNotesTemplate: 'Last template' }, 'workspace')
    await vi.advanceTimersByTimeAsync(600)
    expect(api.updateReleasePipeline).toHaveBeenCalledTimes(2)
  } finally { vi.useRealTimers() }
})

it('stops a scheduled stage save on session end', async () => {
  vi.useFakeTimers()
  try {
    const data = dataFor('admin')
    renderEditor(data, pipelineFor([data.teams[0].id], { type: 'scheduled' }))
    const stages = within(screen.getByRole('list', { name: 'Stages' }))
    fireEvent.click(stages.getByLabelText('Create new release stage'))
    fireEvent.change(stages.getByLabelText('Name'), { target: { value: 'Beta' } })
    fireEvent.click(stages.getByLabelText('Submit'))
    expect(stages.getByText('Beta')).toBeInTheDocument()
    clearSessionCaches()
    await vi.advanceTimersByTimeAsync(400)
    expect(api.updateReleasePipeline).not.toHaveBeenCalled()
  } finally { vi.useRealTimers() }
})

it('flushes the scheduled pipeline stages once before sign-out', async () => {
  vi.useFakeTimers()
  try {
    const data = dataFor('admin')
    renderEditor(data, pipelineFor([data.teams[0].id], { type: 'scheduled' }))
    const stages = within(screen.getByRole('list', { name: 'Stages' }))
    fireEvent.click(stages.getByLabelText('Create new release stage'))
    fireEvent.change(stages.getByLabelText('Name'), { target: { value: 'Beta' } })
    fireEvent.click(stages.getByLabelText('Submit'))
    expect(stages.getByText('Beta')).toBeInTheDocument()
    api.updateReleasePipeline.mockResolvedValueOnce(pipelineFor([]))
    await act(async () => {
      expect(await flushBeforeSessionEnd()).toBe(true)
      expect(api.updateReleasePipeline).toHaveBeenCalledOnce()
      await vi.advanceTimersByTimeAsync(600)
    })
    expect(api.updateReleasePipeline).toHaveBeenCalledOnce()
  } finally { vi.useRealTimers() }
})

it('renames stages from the last confirmed name on leave', async () => {
  vi.useFakeTimers()
  try {
    const data = dataFor('admin')
    const pipe = pipelineFor([], { type: 'scheduled', stages: ['Alpha', 'Released'], stageStatuses: { Alpha: 'inProgress', Released: 'released' } })
    const view = renderEditor(data, pipe)
    const rename = (name: string) => {
      const stages = within(screen.getByRole('list', { name: 'Stages' }))
      fireEvent.pointerDown(stages.getAllByLabelText('Open menu')[0], { button: 0, ctrlKey: false })
      fireEvent.click(screen.getByRole('menuitem', { name: 'Edit' }))
      fireEvent.change(stages.getByLabelText('Name'), { target: { value: name } })
      fireEvent.click(stages.getByLabelText('Submit'))
    }
    let confirm!: () => void
    api.updateReleasePipeline.mockImplementationOnce(() => new Promise(resolve => { confirm = () => resolve({ ...pipe, stages: ['Beta', 'Released'] }) }))
      .mockResolvedValueOnce({ ...pipe, stages: ['Gamma', 'Released'] })
    rename('Beta')
    await act(() => vi.advanceTimersByTimeAsync(400))
    expect(api.updateReleasePipeline.mock.calls[0][1].stageRenames).toEqual({ Alpha: 'Beta' })
    rename('Gamma')
    view.unmount()
    expect.soft(api.updateReleasePipeline).toHaveBeenCalledOnce()
    confirm()
    await vi.advanceTimersByTimeAsync(0)
    expect(api.updateReleasePipeline.mock.calls[1][1].stageRenames).toEqual({ Beta: 'Gamma' })
  } finally { vi.useRealTimers() }
})

it('cancels pending template changes after pipeline deletion', async () => {
  vi.useFakeTimers()
  try {
    const view = renderEditor(dataFor('admin'), pipelineFor([]))
    const template = screen.getByLabelText('Release notes template content') as HTMLElement & { editor: import('@tiptap/core').Editor }
    act(() => { template.editor.commands.insertContent('Latest') })
    fireEvent.pointerDown(screen.getByLabelText('Pipeline options'), { button: 0, ctrlKey: false })
    fireEvent.click(screen.getByRole('menuitem', { name: 'Delete' }))
    const dialog = within(screen.getByRole('dialog', { name: 'Delete the pipeline "App"?' }))
    fireEvent.change(dialog.getByLabelText('Pipeline name'), { target: { value: 'App' } })
    api.deleteReleasePipeline.mockResolvedValueOnce(undefined)
    await act(async () => { fireEvent.click(dialog.getByRole('button', { name: 'Delete' })) })
    expect(api.deleteReleasePipeline).toHaveBeenCalledOnce()
    view.unmount()
    await vi.advanceTimersByTimeAsync(600)
    expect(api.updateReleasePipeline).not.toHaveBeenCalled()
  } finally { vi.useRealTimers() }
})
