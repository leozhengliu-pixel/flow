import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { createProject } from '@/lib/api'
import { makeBootstrap } from '@/test/fixtures'
import { stubEditorEnvironment } from '@/test/mention-host-harness'
import type { Initiative, ProjectTemplate } from '@/types/flow'
import { InitiativeDetailPage } from './initiative-detail-page'

const initiative = {
  id: 'initiative-1', slugId: 'ini-1', name: 'Roadmap', summary: '', description: '', icon: 'Initiative', color: '#d6a526', status: 'active', priority: 2, priorityLabel: 'High',
  health: 'noUpdate', contributingTeamIds: [], labelIds: [], projectIds: [], resources: [], comments: [], favorite: false, subscribed: false,
  notificationRules: { descriptionChanges: true, newUpdate: true, allProjectUpdates: false }, updateSchedule: { cadence: 'none', weekday: 1, timeRange: '09:00-12:00' },
  descriptionHistory: [], createdAt: '', updatedAt: '',
} as unknown as Initiative
const other = { ...initiative, id: 'initiative-2', name: 'Platform' }
const template = { id: 'template-1', name: 'Launch', description: '', summary: '', priority: 0, initiativeIds: ['initiative-2', 'initiative-gone'] } as unknown as ProjectTemplate

function mount() {
  const data = makeBootstrap({ initiatives: [initiative, other] })
  const onUpdate = vi.fn()
  const props = {
    ...data, data, initiative, initiativeUpdates: [], documents: [], projects: [], projectTemplates: [template], savedViews: [], tab: 'projects', onCreateProject: createProject, onUpdate,
  } as unknown as Parameters<typeof InitiativeDetailPage>[0]
  render(<MemoryRouter><I18nProvider><InitiativeDetailPage {...props}/></I18nProvider></MemoryRouter>)
  return onUpdate
}

describe('a new project of an initiative', () => {
  const stored = new Map<string, unknown>()
  const requests: string[] = []
  let failures = 0
  beforeEach(() => {
    stored.clear()
    requests.length = 0
    failures = 0
    stubEditorEnvironment()
    Element.prototype.scrollTo = vi.fn()
    vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url === '/api/projects') {
        requests.push(String(init.body))
        // The server keeps one result for a key, whatever the answers were.
        const key = new Headers(init.headers).get('Idempotency-Key') ?? crypto.randomUUID()
        if (!stored.has(key)) stored.set(key, JSON.parse(String(init.body)))
        if (failures-- > 0) return new Response('{"error":"busy"}', { status: 503, headers: { 'Retry-After': '0.01' } })
        return new Response('{"id":"project-new"}', { status: 201 })
      }
      return new Response('{}')
    }))
  })
  afterEach(() => { vi.unstubAllGlobals() })

  const create = async (user: ReturnType<typeof userEvent.setup>) => {
    await user.click(screen.getAllByRole('button', { name: 'Add project' })[0])
    await user.click(screen.getByRole('button', { name: /Create new project…/ }))
    await user.type(await screen.findByRole('textbox', { name: 'Project name' }), 'Launch pad')
  }
  const finish = async (user: ReturnType<typeof userEvent.setup>) => {
    await user.click(screen.getByRole('button', { name: 'Create project' }))
    await waitFor(() => expect(screen.queryByRole('textbox', { name: 'Project name' })).toBeNull())
  }

  it.each([[0, 1], [1, 2]])('is stored once, with its link, after %i answers of 503', async (busy, sent) => {
    failures = busy
    const user = userEvent.setup()
    const onUpdate = mount()
    await create(user)
    await finish(user)
    expect(requests).toHaveLength(sent)
    expect([...stored.values()]).toEqual([expect.objectContaining({ name: 'Launch pad', initiatives: ['initiative-1'] })])
    expect(onUpdate).not.toHaveBeenCalled()
  })

  it('keeps the initiatives of its template', async () => {
    const user = userEvent.setup()
    mount()
    await create(user)
    await user.click(screen.getByRole('combobox', { name: 'Apply project template' }))
    await user.click(screen.getByRole('option', { name: 'Launch' }))
    await finish(user)
    expect([...stored.values()]).toEqual([expect.objectContaining({ templateId: 'template-1', initiatives: ['initiative-1', 'initiative-2'] })])
  })
})
