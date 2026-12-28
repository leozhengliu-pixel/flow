import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import type { Editor } from '@tiptap/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import App from './App'
import { mentionFixture } from '@/components/editor/mentions/mention-fixtures'
import * as overview from '@/components/project-detail/project-overview'
import { I18nProvider } from '@/i18n/i18n'
import { initiativePath, projectPath } from '@/lib/app-routes'
import { clearNavigationCache } from '@/lib/navigation-cache'
import { InitiativeDetailPage, ProjectDetailPage } from '@/lib/route-pages'
import * as realtime from '@/lib/shared-realtime'
import { toast } from '@/lib/toast'
import { teammate, viewer } from '@/test/fixtures'
import { stubEditorEnvironment } from '@/test/mention-host-harness'

afterEach(() => {
  cleanup()
  clearNavigationCache()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  localStorage.clear()
  sessionStorage.clear()
})

const fields = ['Project name', 'Project description', 'Initiative name', 'Initiative summary', 'Initiative description', 'Milestone description']

async function openField(label: string) {
  stubEditorEnvironment()
  vi.stubGlobal('navigator', { language: 'en', userAgent: navigator.userAgent, sendBeacon: vi.fn() })
  const [kind, field] = label.split(' ')
  const initiative = kind === 'Initiative'
  const milestone = kind === 'Milestone'
  await (initiative ? InitiativeDetailPage : ProjectDetailPage).preload()
  const data = mentionFixture({
    projectTemplates: [], drafts: [], userSettings: {}, favorites: [], notifications: [], comments: {},
    teamSettings: {}, cycleSettings: {}, integrationConnections: [], customers: [], customerRequests: [],
  })
  const createdAt = '2026-11-01T10:00:00Z'
  data.projects[0] = { ...data.projects[0], summary: 'Old', createdAt, updatedAt: createdAt, comments: [], descriptionRevisions: [] }
  data.initiatives[0] = { ...data.initiatives[0], createdAt, updatedAt: createdAt, descriptionHistory: [],
    notificationRules: { descriptionChanges: false, newUpdate: false, allProjectUpdates: false },
    updateSchedule: { cadence: 'none', weekday: 1, timeRange: '' } }
  const project = data.projects[0]
  const parent = initiative ? data.initiatives[0] : project
  const row = milestone ? project.milestones[0] : parent
  const path = initiative ? initiativePath(data.workspace.urlKey, data.initiatives[0]) : projectPath(data.workspace.urlKey, project)
  const endpoint = initiative ? '/api/initiatives/' + row.id : '/api/projects/' + project.id + (milestone ? '/milestones/' + row.id : '')
  const error = vi.spyOn(toast, 'error').mockReturnValue('error')
  let stream!: realtime.SharedRealtimeOptions
  vi.spyOn(realtime, 'connectSharedRealtime').mockImplementation(options => {
    stream = options
    return () => {}
  })

  // Apply each write when received, but hold its own snapshot until released.
  const saves: { text?: string; reply: () => void }[] = []
  let committed = row
  const at = (n: number) => `2026-12-01T10:00:00.12300${n}Z`
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url.startsWith('/api/issue-records/bootstrap')) return Response.json(data)
    if (url === endpoint && init.method === 'PATCH') {
      const input = JSON.parse(String(init.body))
      const text = input[field]
      if (text !== 'Refused') committed = {
        ...committed, updatedAt: at(saves.length + 1),
        ...(input.priority === 1 && { priority: 1, priorityLabel: 'Urgent' }),
        ...(input.leadId === teammate.id && { lead: teammate }),
        ...(text !== undefined && { [field]: text }),
      }
      const headers = new Headers()
      const journal = 'X-Flow-Journal-Head'
      if (new Headers(init.headers).get(journal) === 'request') headers.set(journal, 'A'.repeat(43) + '.' + (saves.length + 1))
      const response = text === 'Refused' ? Response.json({ error: text }, { status: 400 })
        : Response.json(committed, { headers })
      return new Promise<Response>(resolve => saves.push({ text, reply: () => resolve(response) }))
    }
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={[path]}><I18nProvider><App /></I18nProvider></MemoryRouter>)
  })
  if (milestone) fireEvent.click(screen.getByLabelText('Expand'))
  const box = await screen.findByLabelText(label) as HTMLInputElement & { editor?: Editor }
  const read = () => box.editor?.getText() ?? box.value
  const save = async (text: string) => {
    act(() => {
      box.focus()
      if (box.editor) box.editor.commands.setContent(text)
      else fireEvent.change(box, { target: { value: text } })
    })
    await act(async () => box.blur())
    expect(read()).toBe(text)
    expect(saves.at(-1)?.text).toBe(text)
    return saves.at(-1)!.reply
  }
  const remote = async (restore = false) => {
    const updatedAt = at(5)
    const marker = field === 'name' ? 'summary' : 'name'
    const changed = { ...row, ...(!restore && { [field]: 'Teammate' }), updatedAt }
    const entity = { ...(milestone ? { ...project, milestones: [changed], updatedAt } : changed), [marker]: 'Latest' }
    const event = { id: '10', type: initiative ? 'initiative.updated' : 'project.updated', actorId: teammate.id,
      aggregateId: parent.id, createdAt: updatedAt, payload: { entity } }
    stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>())
    await waitFor(() => expect(screen.getByLabelText((initiative ? 'Initiative ' : 'Project ') + marker)).toHaveValue('Latest'))
    if (!restore) await waitFor(() => expect(read()).toBe('Teammate'))
  }
  return { save, read, error, remote, saves, at, project, stream }
}

it('keeps a saved milestone across a delayed project rename and accepts later edits and removal', async () => {
  const renders = vi.spyOn(overview, 'ProjectOverview')
  const { save, at, project, stream } = await openField('Milestone description')
  const reply = await save('Confirmed')
  await act(async () => reply())
  const child = () => renders.mock.lastCall![0].project.milestones[0]
  expect(child()).toMatchObject({ description: 'Confirmed', updatedAt: at(1) })
  const send = async (revision: number, milestones: typeof project.milestones) => {
    const name = 'Rename ' + revision
    const entity = { ...project, name, updatedAt: at(revision), milestones }
    const event = { id: String(10 + revision), type: 'project.updated', actorId: teammate.id,
      aggregateId: project.id, createdAt: entity.updatedAt, payload: { entity } }
    stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>())
    await waitFor(() => expect(screen.getByLabelText('Project name')).toHaveValue(name))
  }
  const original = { ...project.milestones[0], updatedAt: project.updatedAt }
  await send(0, [original])
  expect(child()).toMatchObject({ description: 'Confirmed', updatedAt: at(1) })
  fireEvent.click(screen.getByLabelText('Collapse'))
  fireEvent.click(screen.getByLabelText('Expand'))
  await waitFor(() => expect(screen.getByLabelText('Milestone description')).toHaveTextContent('Confirmed'))
  await send(3, [{ ...original, description: 'Newer', updatedAt: at(2) }])
  await waitFor(() => expect(screen.getByLabelText('Milestone description')).toHaveTextContent('Newer'))
  await send(4, [])
  expect(child()).toBeUndefined()
  await waitFor(() => expect(screen.queryByLabelText('Milestone description')).toBeNull())
})

it('keeps the saved project summary and properties on reopening when the lead reply arrives last', async () => {
  const renders = vi.spyOn(overview, 'ProjectOverview')
  const props = () => renders.mock.lastCall![0]
  const { save, saves, at } = await openField('Project summary')
  await act(async () => {
    void props().save({ priority: 1 })
    void props().save({ leadId: teammate.id })
  })
  const summary = await save('New')
  expect(saves).toHaveLength(3)
  await act(async () => saves[0].reply())
  await act(async () => summary())
  await act(async () => saves[1].reply())
  const check = () => {
    expect(props().project).toMatchObject({ summary: 'New', priority: 1, lead: { id: teammate.id }, updatedAt: at(3) })
    expect(screen.getByLabelText('Project summary')).toHaveValue('New')
  }
  check()
  await act(async () => { fireEvent.click(screen.getByRole('link', { name: 'Activity' })) })
  expect(screen.queryByLabelText('Project summary')).toBeNull()
  await act(async () => { fireEvent.click(screen.getByRole('link', { name: 'Overview' })) })
  check()
  expect(saves).toHaveLength(3)
})

it.each(fields)('keeps a newer revision restoring the original %s', async label => {
  const { save, read, remote, saves } = await openField(label)
  const original = read()
  const reply = await save('Alpha')
  await remote(true)
  expect(read()).toBe('Alpha')
  await act(async () => reply())
  expect(read()).toBe(original)
  expect(saves).toHaveLength(1)
})

it.each(fields)('continues from the newest %s when replies arrive in reverse order', async label => {
  const { save, read, saves } = await openField(label)
  const first = await save('Alpha')
  const second = await save('Beta')
  await act(async () => second())
  await act(async () => first())
  const last = await save(read() + '!')
  expect(saves.map(save => save.text)).toEqual(['Alpha', 'Beta', 'Beta!'])
  await act(async () => last())
})

it.each(fields)('reports a middle refusal and keeps a newer teammate edit to %s between replies', async label => {
  const { save, read, error, remote } = await openField(label)
  const first = await save('Alpha')
  const refused = await save('Refused')
  const second = await save('Beta')
  await act(async () => second())
  await act(async () => refused())
  expect(error).toHaveBeenCalledWith(expect.any(String), { description: 'Refused' })
  expect(read()).toBe('Beta')
  await remote()
  await act(async () => first())
  expect(read()).toBe('Teammate')
})
