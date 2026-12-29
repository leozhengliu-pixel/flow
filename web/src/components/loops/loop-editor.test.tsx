import { toast } from '@/lib/toast'
import { onLocalStoreSessionEnd } from '@/lib/local-store-db'
import { clearSessionCaches, flushBeforeSessionEnd, holdIssueWrites } from '@/lib/session-cache-registry'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, viewer } from '@/test/fixtures'
import type { AgentSession, Loop } from '@/types/flow'
import type { AgentStreamEvent } from '@/lib/agent-stream'

const api = vi.hoisted(() => ({
  createLoop: vi.fn(),
  deleteDraft: vi.fn(),
  getLoop: vi.fn(),
  updateLoop: vi.fn(),
  deleteLoop: vi.fn(),
  fetchAgentStatus: vi.fn(),
  listAgentSessions: vi.fn(),
  getLoopConfig: vi.fn(),
  listLoopVersions: vi.fn(),
  analyzeLoopOutputs: vi.fn(),
}))
const stream = vi.hoisted(() => ({ streamNewAgentSession: vi.fn(), streamAgentSessionMessage: vi.fn() }))
vi.mock('@/lib/api', async importOriginal => ({ ...(await importOriginal<typeof import('@/lib/api')>()), ...api }))
vi.mock('@/lib/agent-stream', async importOriginal => ({ ...(await importOriginal<typeof import('@/lib/agent-stream')>()), ...stream }))

import { LoopEditor } from './loop-editor'
import { markLoopAgentAutostart, resetLoopConfigCache } from './loop-data'

const draft: Loop = {
  id: 'loop-9', name: 'Triage agent', status: 'draft', templateId: 'triage-agent', level: 'team', teamId: 'team-1', triggerType: 'issue',
  triggerConfig: { event: 'triage' }, instructions: 'Route incoming issues.', connectorIds: [], teamAccess: 'allPublic',
  allowChangesOutsideTrigger: true, allowExternalSync: false, webSearch: false, codeAccess: 'read', enabled: false, creator: viewer,
  createdAt: '2026-09-29T00:00:00Z', updatedAt: '2026-09-29T00:00:00Z',
}

const outputContract: Loop['outputContract'] = { source: 'model', readOnly: false, outputs: [{ kind: 'issue', operation: 'update', required: true, target: { mode: 'triggering' } }] }

function renderEditor(loop: Loop = draft, onReload: (changed?: Loop) => Promise<void> = vi.fn().mockResolvedValue(undefined)) {
  api.getLoop.mockResolvedValue(loop)
  const onNavigate = vi.fn()
  const data = makeBootstrap({ loops: [loop], drafts: [], favorites: [], integrationConnections: [], workspaceSettings: { ...makeBootstrap().workspaceSettings, trustedSourcesMode: 'none', trustedSourcesAllowlist: [] } })
  const view = render(<I18nProvider><LoopEditor data={data} draftId={loop.status === 'draft' ? loop.id : undefined} loopId={loop.status === 'draft' ? undefined : loop.id} onNavigate={onNavigate} onOpenSidebar={vi.fn()} onReload={onReload}/></I18nProvider>)
  return { onNavigate, view }
}

describe('LoopEditor', () => {
  beforeEach(() => {
    sessionStorage.clear()
    localStorage.clear()
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
    for (const mock of [...Object.values(api), ...Object.values(stream)]) mock.mockReset()
    api.fetchAgentStatus.mockResolvedValue({ enabled: true })
    api.listAgentSessions.mockResolvedValue([])
    resetLoopConfigCache()
    api.getLoopConfig.mockResolvedValue({ webSearchAvailable: true, webSearchProvider: 'tavily' })
    api.analyzeLoopOutputs.mockImplementation(async (id: string) => ({ ...draft, id, outputContract }))
    api.updateLoop.mockImplementation(async (id: string, input: Partial<Loop>) => ({ ...draft, ...input, id }))
  })

  it('migrates once across repeated effects and a workspace refresh', async () => {
    const data = makeBootstrap({ loops: [], drafts: [{ id: 'legacy', type: 'loop', userId: viewer.id, title: draft.name,
      body: draft.instructions, createdAt: draft.createdAt, updatedAt: draft.updatedAt }] })
    api.createLoop.mockResolvedValue(draft)
    api.deleteDraft.mockResolvedValue(undefined)
    const original = location.href
    try {
      const page = render(<I18nProvider><LoopEditor data={data} draftId="legacy" onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={vi.fn()}/></I18nProvider>, { reactStrictMode: true })
      clearSessionCaches(viewer.id, data.workspace.urlKey)
      page.unmount()
      await act(async () => {})
      expect(api.createLoop).toHaveBeenCalledOnce()
      expect(api.deleteDraft).toHaveBeenCalledOnce()
    } finally { history.replaceState(null, '', original) }
  })

  it('reuses the create receipt on reopening a half-migrated loop draft', async () => {
    const data = makeBootstrap({ loops: [], drafts: [{ id: 'legacy', type: 'loop', userId: viewer.id, title: draft.name,
      body: draft.instructions, createdAt: draft.createdAt, updatedAt: draft.updatedAt }] })
    const real = await vi.importActual<typeof import('@/lib/api')>('@/lib/api')
    api.createLoop.mockImplementation(real.createLoop)
    api.deleteDraft.mockResolvedValue(undefined)
    const keys: (string | null)[] = []
    const fetch = vi.spyOn(globalThis, 'fetch').mockImplementation(async (_url, init) => {
      keys.push(new Headers(init?.headers).get('Idempotency-Key'))
      return Response.json(draft)
    })
    const original = location.href
    try {
      const open = () => render(<I18nProvider><LoopEditor data={data} draftId="legacy" onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={vi.fn()}/></I18nProvider>)
      const page = open()
      page.unmount()
      clearSessionCaches(viewer.id)
      await act(async () => {})
      expect(api.deleteDraft).not.toHaveBeenCalled()
      const reopened = open()
      reopened.unmount()
      await act(async () => {})
      expect(api.deleteDraft).toHaveBeenCalledOnce()
      expect(api.deleteDraft).toHaveBeenCalledWith('legacy', data.workspace.urlKey, draft.updatedAt)
      expect(keys).toHaveLength(2)
      expect(keys[0]).toBeTruthy()
      expect(keys[1]).toBe(keys[0])
    } finally { fetch.mockRestore(); history.replaceState(null, '', original) }
  })

  it('keeps the current page when legacy deletion finishes after sign-out', async () => {
    const data = makeBootstrap({ loops: [], drafts: [{ id: 'legacy', type: 'loop', userId: viewer.id, title: draft.name,
      body: draft.instructions, createdAt: draft.createdAt, updatedAt: draft.updatedAt }] })
    let finish!: () => void
    api.createLoop.mockResolvedValue(draft)
    api.deleteDraft.mockImplementationOnce(() => new Promise<void>(resolve => { finish = resolve }))
    const page = render(<I18nProvider><LoopEditor data={data} draftId="legacy" onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={vi.fn()}/></I18nProvider>)
    await act(async () => {})
    expect(api.deleteDraft).toHaveBeenCalledOnce()
    page.unmount()
    clearSessionCaches(viewer.id)
    const original = location.href
    try {
      history.replaceState(null, '', '/login')
      await act(async () => finish())
      expect(location.pathname + location.search).toBe('/login')
    } finally { history.replaceState(null, '', original) }
  })

  it('keeps a late loop migration error off the next page', async () => {
    const data = makeBootstrap({ loops: [], drafts: [{ id: 'legacy', type: 'loop', userId: viewer.id, title: draft.name,
      body: draft.instructions, createdAt: draft.createdAt, updatedAt: draft.updatedAt }] })
    const error = vi.spyOn(toast, 'error').mockReturnValue(0)
    try {
      api.createLoop.mockRejectedValueOnce(new Error('Draft refused'))
      const page = render(<I18nProvider><LoopEditor data={data} draftId="legacy" onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={vi.fn()}/></I18nProvider>)
      page.unmount()
      clearSessionCaches(viewer.id)
      await act(async () => {})
      expect(api.createLoop).toHaveBeenCalledOnce()
      expect(error).not.toHaveBeenCalled()
    } finally { error.mockRestore() }
  })

  it('stops draft migration after sign-out during loop creation', async () => {
    const data = makeBootstrap({ drafts: [{ id: 'legacy', type: 'loop', userId: viewer.id, title: draft.name,
      body: draft.instructions, createdAt: draft.createdAt, updatedAt: draft.updatedAt }] })
    api.createLoop.mockResolvedValue(draft)
    api.deleteDraft.mockResolvedValue(undefined)
    const view = render(<I18nProvider><LoopEditor data={data} draftId="legacy" onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={vi.fn()}/></I18nProvider>)
    expect(api.createLoop).toHaveBeenCalledOnce()
    view.unmount()
    clearSessionCaches(viewer.id)
    await act(async () => {})
    expect(api.deleteDraft).not.toHaveBeenCalled()
  })

  it('requires an untouched loop to still be a draft on cancel', async () => {
    api.deleteLoop.mockResolvedValueOnce(undefined)
    renderEditor({ ...draft, name: '', instructions: '', templateId: undefined })
    await userEvent.click(await screen.findByRole('button', { name: 'Cancel' }))
    expect(api.deleteLoop).toHaveBeenCalledExactlyOnceWith(draft.id, 'workspace', 'draft')
  })

  it('saves the last loop draft once on leave', async () => {
    vi.useFakeTimers()
    try {
      const { view } = renderEditor()
      await act(() => vi.advanceTimersByTimeAsync(0))
      const title = screen.getByRole('textbox', { name: 'Loop name' })
      fireEvent.change(title, { target: { value: 'First' } })
      fireEvent.change(title, { target: { value: 'Last' } })
      expect(api.updateLoop).not.toHaveBeenCalled()
      view.unmount()
      expect(api.updateLoop).toHaveBeenCalledExactlyOnceWith(draft.id, expect.objectContaining({ name: 'Last' }), 'workspace', expect.any(AbortSignal))
      await vi.advanceTimersByTimeAsync(500)
      expect(api.updateLoop).toHaveBeenCalledOnce()
    } finally { vi.useRealTimers() }
  })

  it.each(['', ' after leaving'])('offers Retry for a refused loop draft%s', async leave => {
    vi.useFakeTimers()
    const stop = onLocalStoreSessionEnd(() => clearSessionCaches(), () => viewer.id)
    const fetch = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => new Response(null, { status: 503 }))
    const error = vi.spyOn(toast, 'error').mockReturnValue('retry')
    try {
      const { view } = renderEditor()
      await act(() => vi.advanceTimersByTimeAsync(0))
      window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:viewer', newValue: 'other' }))
      const title = screen.getByRole('textbox', { name: 'Loop name' })
      fireEvent.change(title, { target: { value: 'Keep me' } })
      await act(() => vi.advanceTimersByTimeAsync(500))
      expect(api.updateLoop).not.toHaveBeenCalled()
      expect(title).toHaveValue('Keep me')
      if (leave) view.unmount()
      const retry = error.mock.calls.at(-1)?.[1]?.button
      expect(retry?.label).toBe('Retry')
      fetch.mockResolvedValueOnce(Response.json({ user: viewer }))
      await act(async () => { retry!.onClick!(); await vi.advanceTimersByTimeAsync(0) })
      expect(api.updateLoop).toHaveBeenCalledExactlyOnceWith(draft.id, expect.objectContaining({ name: 'Keep me' }), 'workspace', expect.any(AbortSignal))
    } finally { stop(); fetch.mockRestore(); error.mockRestore(); vi.useRealTimers() }
  })

  it('keeps the latest loop edit through a write hold', async () => {
    vi.useFakeTimers()
    const release = holdIssueWrites()
    try {
      renderEditor()
      await act(() => vi.advanceTimersByTimeAsync(0))
      const title = screen.getByRole('textbox', { name: 'Loop name' })
      fireEvent.change(title, { target: { value: 'First' } })
      await act(() => vi.advanceTimersByTimeAsync(500))
      expect(api.updateLoop).not.toHaveBeenCalled()
      fireEvent.change(title, { target: { value: 'Last' } })
      await act(async () => { release() })
      await act(() => vi.advanceTimersByTimeAsync(500))
      expect(api.updateLoop).toHaveBeenCalledExactlyOnceWith(draft.id, expect.objectContaining({ name: 'Last' }), 'workspace', expect.any(AbortSignal))
    } finally { release(); vi.useRealTimers() }
  })

  it('flushes the scheduled loop draft once before sign-out', async () => {
    vi.useFakeTimers()
    try {
      renderEditor()
      await act(async () => { await vi.advanceTimersByTimeAsync(0) })
      fireEvent.change(screen.getByRole('textbox', { name: 'Loop name' }), { target: { value: 'Changed' } })
      let finish!: () => void
      api.updateLoop.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(draft) }))
      await act(async () => {
        let done = false
        const saving = flushBeforeSessionEnd().then(saved => { done = true; return saved })
        await vi.advanceTimersByTimeAsync(0)
        expect(api.updateLoop).toHaveBeenCalledOnce()
        expect(done).toBe(false)
        finish()
        expect(await saving).toBe(true)
        await vi.advanceTimersByTimeAsync(500)
      })
      expect(api.updateLoop).toHaveBeenCalledOnce()
    } finally { vi.useRealTimers() }
  })

  it('stops a scheduled loop draft save on session end', async () => {
    vi.useFakeTimers()
    try {
      renderEditor()
      await act(async () => { await vi.advanceTimersByTimeAsync(0) })
      fireEvent.change(screen.getByRole('textbox', { name: 'Loop name' }), { target: { value: 'Changed' } })
      clearSessionCaches()
      await act(async () => { await vi.advanceTimersByTimeAsync(500) })
      expect(api.updateLoop).not.toHaveBeenCalled()
    } finally { vi.useRealTimers() }
  })

  it('leads a new loop started from a team\'s Loops tab back to that tab', async () => {
    api.getLoop.mockResolvedValue(draft)
    const onNavigate = vi.fn()
    const data = makeBootstrap({ loops: [draft], drafts: [], favorites: [], integrationConnections: [] })
    render(<I18nProvider><LoopEditor data={data} draftId={draft.id} teamKey="TST" onNavigate={onNavigate} onOpenSidebar={vi.fn()} onReload={vi.fn().mockResolvedValue(undefined)}/></I18nProvider>)
    const nav = await screen.findByRole('navigation', { name: 'Breadcrumb' })
    expect(nav).toHaveTextContent('Test team›New loop')
    const team = within(nav).getByRole('link', { name: 'Test team' })
    expect(team).toHaveAttribute('href', '/workspace/team/TST/loops')
    await userEvent.click(team)
    expect(onNavigate).toHaveBeenCalledWith('/workspace/team/TST/loops')
  })

  it('shows what the loop will produce, read from the saved instructions', async () => {
    renderEditor({ ...draft, templateId: undefined })
    const panel = await screen.findByRole('region', { name: 'What this loop will produce' })
    await waitFor(() => expect(api.analyzeLoopOutputs).toHaveBeenCalledWith('loop-9'), { timeout: 4000 })
    await waitFor(() => expect(panel).toHaveTextContent('UpdateIssueMust produce'))
    expect(panel).toHaveTextContent('The triggering item')
  })

  it.each(['before', 'after'])('shows outputs when the read finishes %s undoing a name edit', async timing => {
    const loop: Loop = { ...draft, status: 'published', templateId: undefined }
    let finish!: () => void
    api.analyzeLoopOutputs.mockImplementationOnce(() => new Promise(resolve => {
      finish = () => resolve({ ...loop, outputContract })
    }))
    vi.useFakeTimers()
    try {
      renderEditor(loop)
      await act(async () => { await vi.advanceTimersByTimeAsync(1500) })
      const name = screen.getByRole('textbox', { name: 'Loop name' })
      const panel = screen.getByRole('region', { name: 'What this loop will produce' })
      expect(api.analyzeLoopOutputs).toHaveBeenCalledTimes(1)
      fireEvent.change(name, { target: { value: 'New name' } })
      expect(panel).toHaveTextContent('Save the loop to read its outputs')
      if (timing === 'before') {
        await act(async () => finish())
        expect(panel).not.toHaveTextContent('The triggering item')
      }
      fireEvent.change(name, { target: { value: loop.name } })
      if (timing === 'after') await act(async () => finish())
      await act(async () => { await vi.advanceTimersByTimeAsync(1500) })
      expect(panel).toHaveTextContent('The triggering item')
      expect(panel).not.toHaveTextContent('Reading the instructions')
      expect(api.analyzeLoopOutputs).toHaveBeenCalledTimes(1)
    } finally {
      vi.useRealTimers()
    }
  })

  it('lays out the name row, trigger, instructions, connectors, permissions and footer', async () => {
    const { view } = renderEditor({ ...draft, templateId: undefined })
    const heading = view.container.querySelector('.loops-editor-heading')!
    expect(within(heading as HTMLElement).getByRole('textbox', { name: 'Loop name' })).toHaveValue('Triage agent')
    expect(within(heading as HTMLElement).getByRole('button', { name: 'Loop level' })).toHaveTextContent('Test team')
    expect(heading.querySelector('h3')).toBeNull()
    expect(screen.getByRole('navigation', { name: 'Breadcrumb' })).toHaveTextContent('Loops›New loop')
    expect(screen.getByRole('region', { name: 'Trigger' })).toHaveTextContent('An issue is in triage')
    expect(screen.getByRole('button', { name: 'Compose with Agent' })).toBeVisible()
    expect(await screen.findByRole('textbox', { name: 'Instructions' })).toHaveTextContent('Route incoming issues.')
    expect(screen.getByText('No connectors added')).toBeVisible()
    const permissions = screen.getByRole('region', { name: 'Capabilities & access' })
    expect(permissions).toHaveTextContent("Choose which team’s data are available to this loop")
    expect(within(permissions).getByRole('button', { name: 'Team access' })).toHaveTextContent('All public teams')
    expect(within(permissions).getByRole('checkbox', { name: 'Allow changes outside triggering issue' })).toBeChecked()
    expect(within(permissions).getByRole('checkbox', { name: 'Web access' })).not.toBeChecked()
    expect(within(permissions).getByRole('combobox', { name: 'Access code' })).toHaveTextContent('Read')
    expect(within(permissions).getByRole('checkbox', { name: 'Allow changes to externally synced issues and comments' })).not.toBeChecked()
    // Trusted sources live in the workspace Loops settings; the editor only links there.
    expect(permissions.querySelector('.automation-trusted-source-editor, [data-testid="automation-trusted-source-editor"]')).toBeNull()
    expect(within(permissions).queryByRole('checkbox', { name: /trusted/i })).toBeNull()
    expect(within(permissions).getAllByRole('link', { name: 'Loops settings' }).length).toBeGreaterThan(0)
    expect(screen.getByRole('button', { name: 'Cancel' })).toBeVisible()
    expect(screen.getByRole('button', { name: 'Create loop' })).toBeEnabled()
    // No agent panel for a scratch draft until asked.
    expect(screen.queryByRole('complementary', { name: 'Loop agent' })).toBeNull()
  })

  it('shows Published versions instead of Cancel when editing a created loop', async () => {
    const user = userEvent.setup()
    api.listLoopVersions.mockResolvedValue([])
    renderEditor({ ...draft, status: 'published', enabled: true, version: 1 })
    const versions = await screen.findByRole('button', { name: 'Published versions' })
    expect(screen.queryByRole('button', { name: 'Cancel' })).toBeNull()
    expect(screen.getByRole('button', { name: 'Publish' })).toBeVisible()
    await user.click(versions)
    expect(await screen.findByRole('dialog')).toHaveTextContent('Published versions')
    expect(api.listLoopVersions).toHaveBeenCalledWith('loop-9')
  })

  it('keeps the web search toggle but explains when web search is not configured', async () => {
    const user = userEvent.setup()
    api.getLoopConfig.mockResolvedValue({ webSearchAvailable: false, webSearchProvider: '' })
    const { onNavigate } = renderEditor({ ...draft, templateId: undefined })
    const permissions = screen.getByRole('region', { name: 'Capabilities & access' })
    expect(within(permissions).queryByRole('note')).toBeNull()
    const toggle = within(permissions).getByRole('checkbox', { name: 'Web access' })
    expect(toggle).toBeEnabled()
    await user.click(within(permissions).getByRole('link', { name: 'Loops settings' }))
    expect(onNavigate).toHaveBeenCalledWith('/workspace/settings/loops')
  })

  it('shows no web search hint when a provider is configured', async () => {
    renderEditor({ ...draft, templateId: undefined })
    await waitFor(() => expect(api.getLoopConfig).toHaveBeenCalled())
    expect(within(screen.getByRole('region', { name: 'Capabilities & access' })).queryByRole('note')).toBeNull()
  })

  it('uses the trigger placeholder for empty instructions', async () => {
    const { view } = renderEditor({ ...draft, templateId: undefined, instructions: '' })
    await screen.findByRole('textbox', { name: 'Instructions' })
    await waitFor(() => expect(view.container.querySelector('.loops-instructions-editor [data-placeholder]')).toHaveAttribute('data-placeholder', "For example, review the issue's changes, check for blockers, and suggest next steps…"))
  })

  it.each(['create', 'cancel'])('bounds a stalled draft before %s and saves the latest input', async action => {
    vi.useFakeTimers()
    try {
      const { onNavigate } = renderEditor({ ...draft, templateId: undefined })
      await act(() => vi.advanceTimersByTimeAsync(0))
      api.updateLoop.mockImplementationOnce(() => new Promise(() => {}))
      const title = screen.getByRole('textbox', { name: 'Loop name' })
      fireEvent.change(title, { target: { value: 'Draft' } })
      await act(() => vi.advanceTimersByTimeAsync(500))
      fireEvent.change(title, { target: { value: 'Queued' } })
      await act(() => vi.advanceTimersByTimeAsync(500))
      fireEvent.click(screen.getByRole('button', { name: 'Create loop' }))
      fireEvent.change(title, { target: { value: 'Last' } })
      expect(api.updateLoop).toHaveBeenCalledOnce()
      if (action === 'cancel') fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
      await act(() => vi.advanceTimersByTimeAsync(action === 'cancel' ? 0 : 5000))
      expect(onNavigate).toHaveBeenCalledExactlyOnceWith(action === 'cancel' ? '/workspace/loops' : '/workspace/loop/loop-9')
      expect(api.updateLoop).toHaveBeenCalledTimes(2)
      expect(api.updateLoop.mock.calls[0][3].aborted).toBe(true)
      expect(api.updateLoop.mock.calls.at(-1)?.[1].name).toBe('Last')
      expect(api.updateLoop.mock.calls.some(([, input]) => input.status === 'published')).toBe(action === 'create')
    } finally { vi.useRealTimers() }
  })

  it('waits for the draft before publishing and keeps edits made while publishing', async () => {
    vi.useFakeTimers()
    try {
      const { onNavigate } = renderEditor({ ...draft, templateId: undefined })
      await act(() => vi.advanceTimersByTimeAsync(0))
      let saved!: () => void, published!: () => void
      api.updateLoop.mockImplementationOnce(() => new Promise(resolve => { saved = () => resolve(draft) }))
        .mockImplementationOnce(() => new Promise(resolve => { published = () => resolve({ ...draft, status: 'published' }) }))
      const title = screen.getByRole('textbox', { name: 'Loop name' })
      fireEvent.change(title, { target: { value: 'Draft' } })
      await act(() => vi.advanceTimersByTimeAsync(500))
      fireEvent.change(title, { target: { value: 'Publish' } })
      fireEvent.click(screen.getByRole('button', { name: 'Create loop' }))
      expect.soft(api.updateLoop).toHaveBeenCalledOnce()
      await act(async () => { saved() })
      expect(api.updateLoop.mock.calls[1][1]).toMatchObject({ name: 'Publish', status: 'published' })
      fireEvent.change(title, { target: { value: 'Newest' } })
      await act(async () => { published(); await vi.advanceTimersByTimeAsync(500) })
      expect(api.updateLoop.mock.calls.map(([, input]) => input.name)).toEqual(['Draft', 'Publish', 'Newest'])
      expect(onNavigate).toHaveBeenCalledOnce()
    } finally { vi.useRealTimers() }
  })

  it('publishes a draft with Create loop and opens the loop page', async () => {
    const user = userEvent.setup()
    const { onNavigate } = renderEditor({ ...draft, templateId: undefined })
    await user.click(screen.getByRole('button', { name: 'Create loop' }))
    await waitFor(() => expect(api.updateLoop).toHaveBeenCalledWith('loop-9', expect.objectContaining({ status: 'published', enabled: true, name: 'Triage agent', teamId: 'team-1' }), 'workspace'))
    expect(onNavigate).toHaveBeenCalledWith('/workspace/loop/loop-9')
  })

  it('opens the saved loop without waiting for the loops refresh', async () => {
    const user = userEvent.setup()
    const onReload = vi.fn(() => new Promise<void>(() => undefined))
    const { onNavigate } = renderEditor({ ...draft, templateId: undefined }, onReload)
    await user.click(screen.getByRole('button', { name: 'Create loop' }))
    await waitFor(() => expect(onNavigate).toHaveBeenCalledWith('/workspace/loop/loop-9'))
    expect(onReload).toHaveBeenCalledWith(expect.objectContaining({ id: 'loop-9', status: 'published' }))
  })

  it('opens the loop builder for a template draft, sends the first message and applies save_loop edits', async () => {
    markLoopAgentAutostart('loop-9')
    const session = { id: 'session-1', title: 'Triage agent', messages: [], loopIds: ['loop-9'], updatedAt: '2026-09-29T00:00:00Z' } as unknown as AgentSession
    stream.streamNewAgentSession.mockImplementation(async (_input: unknown, onEvent: (event: AgentStreamEvent) => void) => {
      api.getLoop.mockResolvedValue({ ...draft, name: 'Triage agent (routes only)', instructions: 'Route, but do not close.' })
      onEvent({ type: 'tool.completed', part: { id: 'part-1', type: 'toolCall', toolCall: { id: 'call-1', name: 'save_loop', title: 'Updated workflow definition draft', status: 'completed', result: { id: 'loop-9', name: 'Triage agent (routes only)', status: 'draft' } } } })
      return session
    })
    renderEditor()
    expect(await screen.findByRole('complementary', { name: 'Loop agent' })).toBeVisible()
    expect(screen.getByRole('button', { name: 'Configure with Agent' })).toBeVisible()
    await waitFor(() => expect(stream.streamNewAgentSession).toHaveBeenCalledWith({ message: 'Set up this loop from the Triage agent template', loopIds: ['loop-9'], location: 'toolbar' }, expect.any(Function), expect.any(AbortSignal)))
    await waitFor(() => expect(screen.getByRole('textbox', { name: 'Loop name' })).toHaveValue('Triage agent (routes only)'))
    await waitFor(() => expect(screen.getByRole('textbox', { name: 'Instructions' })).toHaveTextContent('Route, but do not close.'))
  })

  it('navigates to the loop page when the agent publishes', async () => {
    markLoopAgentAutostart('loop-9')
    stream.streamNewAgentSession.mockImplementation(async (_input: unknown, onEvent: (event: AgentStreamEvent) => void) => {
      api.getLoop.mockResolvedValue({ ...draft, status: 'published', enabled: true })
      onEvent({ type: 'tool.completed', part: { id: 'part-2', type: 'toolCall', toolCall: { id: 'call-2', name: 'save_loop', title: 'Created automation', status: 'completed', result: { id: 'loop-9', status: 'published', published: true } } } })
      return undefined
    })
    const { onNavigate } = renderEditor()
    await waitFor(() => expect(onNavigate).toHaveBeenCalledWith('/workspace/loop/loop-9'))
  })
})
