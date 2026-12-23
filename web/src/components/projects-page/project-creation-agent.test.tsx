import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest'

import type { AgentSession } from '@/types/flow'
import { I18nProvider } from '@/i18n/i18n'
import { setViewerCanEditInitiatives } from '@/lib/initiative-permission'
import { stubEditorEnvironment } from '@/test/mention-host-harness'
import { NewProjectDialog } from './new-project-dialog'
import { ProjectCreationAgent } from './project-creation-agent'

const api = vi.hoisted(() => ({ fetchAgentStatus: vi.fn() }))
const streams = vi.hoisted(() => ({ streamNewAgentSession: vi.fn(), streamAgentSessionMessage: vi.fn() }))
vi.mock('@/lib/api', () => api)
vi.mock('@/lib/agent-stream', () => streams)

const session: AgentSession = {
  id: 'agent-session-1',
  slugId: 'project-draft',
  userId: 'user-1',
  title: 'Project draft',
  favorite: false,
  location: 'page',
  issueIds: [],
  skillIds: [],
  messages: [],
  createdAt: '2026-09-04T00:00:00.000Z',
  updatedAt: '2026-09-04T00:00:00.000Z',
}

describe('ProjectCreationAgent', () => {
  // The new-project dialog's description fields are rich text editors, which need these browser APIs.
  beforeEach(() => { stubEditorEnvironment() })
  afterEach(() => { vi.unstubAllGlobals() })

  it('keeps the assistant background grid and featured gradient overlay separate', () => {
    api.fetchAgentStatus.mockResolvedValue({ enabled: false, model: '' })
    const { container } = render(<I18nProvider><ProjectCreationAgent onClose={vi.fn()} onHide={vi.fn()} /></I18nProvider>)

    const background = container.querySelector<HTMLElement>('.project-creation-agent__background')
    expect(background).toHaveAttribute('data-grid-count', '253')
    const cells = background ? Array.from(background.querySelectorAll('[data-grid-index]')) : []
    expect(cells).toHaveLength(253)
    expect(cells.every(cell => cell.tagName === 'SPAN')).toBe(true)

    const featuredSlot = cells.find(cell => cell.getAttribute('data-grid-index') === '241')
    expect(featuredSlot).toHaveClass('is-featured-slot')
    expect(featuredSlot).toHaveAttribute('aria-hidden', 'true')

    const featured = container.querySelector<SVGSVGElement>('.project-creation-agent__featured')
    expect(featured).toHaveAttribute('aria-hidden', 'true')
    expect(featured).toHaveAttribute('viewBox', '0 0 16 16')
    expect(featured?.querySelectorAll('use[href="#Project"]')).toHaveLength(3)
    expect(featured?.querySelectorAll('g')).toHaveLength(2)
    expect(featured?.querySelector('g[opacity=".15"]')).toHaveAttribute('filter', 'url(#project-agent-featured-blur-4)')
    expect(featured?.querySelector('g[opacity=".3"]')).toHaveAttribute('filter', 'url(#project-agent-featured-blur-2)')
    const gradient = featured?.querySelector('linearGradient#project-agent-featured-gradient')
    expect(gradient).toBeInTheDocument()
    expect(gradient?.querySelectorAll('stop')).toHaveLength(2)
    expect(gradient?.querySelector('stop:first-child')).toHaveAttribute('stop-color', 'lch(10% 0 282)')
    expect(gradient?.querySelector('stop:last-child')).toHaveAttribute('stop-color', 'lch(40% 1 282)')
  })

  it('opens, hides, and closes from the new project dialog', async () => {
    api.fetchAgentStatus.mockResolvedValue({ enabled: true, model: 'test-model' })
    const user = userEvent.setup()
    const onClose = vi.fn()
    render(<I18nProvider><NewProjectDialog open onClose={onClose} onCreate={vi.fn()} teams={[{ id: 'team-1', label: 'Team', color: '#5e6ad2' }]}/></I18nProvider>)

    await user.click(screen.getByRole('button', { name: 'Create with Agent' }))
    expect(screen.getByRole('complementary', { name: 'Project creation assistant' })).toBeVisible()

    await user.click(screen.getByRole('button', { name: 'Hide agent' }))
    expect(screen.getByRole('complementary', { name: 'Project creation assistant' })).toHaveAttribute('data-hidden', 'true')

    await user.click(screen.getByRole('button', { name: 'Create with Agent' }))
    expect(screen.getByRole('complementary', { name: 'Project creation assistant' })).not.toHaveAttribute('data-hidden', 'true')
    await user.click(screen.getByRole('button', { name: 'Close project creation' }))
    const discardDialog = screen.queryByRole('alertdialog', { name: 'Discard changes?' })
    if (discardDialog) await user.click(discardDialog.querySelector<HTMLButtonElement>('.is-danger')!)
    expect(onClose).toHaveBeenCalledTimes(1)
  })

  it('dispatches a structured request when a suggestion is selected', async () => {
    api.fetchAgentStatus.mockResolvedValue({ enabled: true, model: 'test-model' })
    streams.streamNewAgentSession.mockImplementation(async (_input, onEvent) => {
      onEvent({ type: 'session.started', session: { ...session, messages: [] } })
      onEvent({ type: 'session.completed', session })
      return session
    })
    const user = userEvent.setup()
    render(<I18nProvider><ProjectCreationAgent onClose={vi.fn()} onHide={vi.fn()}/></I18nProvider>)

    await waitFor(() => expect(api.fetchAgentStatus).toHaveBeenCalled())
    await user.click(screen.getByRole('button', { name: 'Outline the scope' }))
    await waitFor(() => expect(streams.streamNewAgentSession).toHaveBeenCalled())
    expect(streams.streamNewAgentSession).toHaveBeenCalledWith(expect.objectContaining({ location: 'page' }), expect.any(Function), expect.any(AbortSignal))
    expect(streams.streamNewAgentSession.mock.calls[0][0].message).toContain('Outline the scope')
    expect(screen.getByText('Outline the scope')).toBeVisible()
  })

  it('applies JSON draft fields returned by the assistant', async () => {
    api.fetchAgentStatus.mockResolvedValue({ enabled: true, model: 'test-model' })
    streams.streamNewAgentSession.mockImplementation(async (_input, onEvent) => {
      onEvent({ type: 'session.completed', session: { ...session, messages: [{ id: 'assistant-1', role: 'assistant', content: '```json\n{"name":"Launch","targetDate":"2027-06-30","milestones":["Beta"]}\n```', createdAt: session.createdAt }] } })
      return { ...session, messages: [{ id: 'assistant-1', role: 'assistant', content: '{"name":"Launch"}', createdAt: session.createdAt }] }
    })
    const user = userEvent.setup()
    const onApplyDraft = vi.fn()
    render(<I18nProvider><ProjectCreationAgent onApplyDraft={onApplyDraft} onClose={vi.fn()} onHide={vi.fn()}/></I18nProvider>)

    await waitFor(() => expect(api.fetchAgentStatus).toHaveBeenCalled())
    const input = screen.getByRole('textbox', { name: 'Send a message to Flow Agent' })
    await user.type(input, 'Create a launch project')
    await user.click(screen.getByRole('button', { name: 'Submit comment' }))
    await waitFor(() => expect(onApplyDraft).toHaveBeenCalledWith({ name: 'Launch', targetDate: '2027-06-30', milestones: ['Beta'] }))
  })

  it.each([[true, ['initiative-1']], [false, []]])('takes the initiatives of an assistant draft when the viewer may edit initiatives: %s', async (allowed, initiativeIds) => {
    setViewerCanEditInitiatives(allowed)
    onTestFinished(() => setViewerCanEditInitiatives(true))
    api.fetchAgentStatus.mockResolvedValue({ enabled: true, model: 'test-model' })
    streams.streamNewAgentSession.mockImplementation(async (_input, onEvent) => {
      const completed = { ...session, messages: [{ id: 'assistant-1', role: 'assistant', content: '{"name":"Launch","initiatives":["Growth"]}', createdAt: session.createdAt }] }
      onEvent({ type: 'session.completed', session: completed })
      return completed
    })
    const user = userEvent.setup()
    const onCreate = vi.fn().mockResolvedValue(undefined)
    render(<I18nProvider><NewProjectDialog initiatives={[{ id: 'initiative-1', label: 'Growth' }]} open onClose={vi.fn()} onCreate={onCreate} teams={[{ id: 'team-1', label: 'Team' }]}/></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Create with Agent' }))
    await user.type(await screen.findByRole('textbox', { name: 'Send a message to Flow Agent' }), 'Create a launch project')
    await user.click(screen.getByRole('button', { name: 'Submit comment' }))
    await waitFor(() => expect(screen.getByRole('textbox', { name: 'Project name' })).toHaveValue('Launch'))
    await user.click(screen.getByRole('button', { name: 'Create project' }))
    await waitFor(() => expect(onCreate).toHaveBeenCalledWith(expect.objectContaining({ name: 'Launch', initiativeIds })))
  })

  it('keeps structured manual milestones when the assistant adds milestones', async () => {
    api.fetchAgentStatus.mockResolvedValue({ enabled: true, model: 'test-model' })
    streams.streamNewAgentSession.mockImplementation(async (_input, onEvent) => {
      const completed = { ...session, messages: [{ id: 'assistant-2', role: 'assistant' as const, content: '```json\n{"milestones":["General availability"]}\n```', createdAt: session.createdAt }] }
      onEvent({ type: 'session.completed', session: completed })
      return completed
    })
    // Frames land late, as under load: the assistant's refocus after its reply
    // must not take the keys typed into the project name meanwhile.
    vi.stubGlobal('requestAnimationFrame', (callback: FrameRequestCallback) => setTimeout(() => callback(performance.now()), 80))
    const user = userEvent.setup()
    const onCreate = vi.fn().mockResolvedValue(undefined)
    render(<I18nProvider><NewProjectDialog open onClose={vi.fn()} onCreate={onCreate} teams={[{ id: 'team-1', label: 'Team', color: '#5e6ad2' }]}/></I18nProvider>)

    await user.click(screen.getByRole('button', { name: 'Add' }))
    await user.type(screen.getByRole('textbox', { name: 'Milestone name' }), 'Beta')
    await user.type(screen.getByRole('textbox', { name: 'Milestone description' }), 'Manual milestone')
    await user.click(screen.getByRole('button', { name: 'Add milestone' }))
    await user.click(screen.getByRole('button', { name: 'Create with Agent' }))
    const input = screen.getByRole('textbox', { name: 'Send a message to Flow Agent' })
    await user.type(input, 'Add the final milestone')
    await user.click(screen.getByRole('button', { name: 'Submit comment' }))

    await waitFor(() => expect(screen.getByText('General availability')).toBeVisible())
    await user.type(screen.getByRole('textbox', { name: 'Project name' }), 'Mixed milestone project')
    expect(screen.getByRole('textbox', { name: 'Project name' })).toHaveValue('Mixed milestone project')
    expect(screen.getByRole('textbox', { name: 'Send a message to Flow Agent' })).toHaveValue('')
    await user.click(screen.getByRole('button', { name: 'Create project' }))
    expect(onCreate).toHaveBeenCalledWith(expect.objectContaining({
      milestones: ['Beta', 'General availability'],
      milestoneDetails: [{ name: 'Beta', description: 'Manual milestone' }, { name: 'General availability' }],
    }))
  }, 15000)

  it('exposes the create-skill action from the composer menu', async () => {
    api.fetchAgentStatus.mockResolvedValue({ enabled: true, model: 'test-model' })
    const user = userEvent.setup()
    const onCreateSkill = vi.fn()
    render(<I18nProvider><ProjectCreationAgent onCreateSkill={onCreateSkill} onClose={vi.fn()} onHide={vi.fn()}/></I18nProvider>)

    await waitFor(() => expect(api.fetchAgentStatus).toHaveBeenCalled())
    await user.click(screen.getByRole('button', { name: 'Add files and more' }))
    await user.click(await screen.findByRole('menuitem', { name: /^Skill/ }))
    await user.click(await screen.findByRole('menuitem', { name: 'Create skill' }))
    expect(onCreateSkill).toHaveBeenCalledTimes(1)
  })
})
