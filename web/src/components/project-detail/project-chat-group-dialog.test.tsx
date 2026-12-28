import { act, renderHook, waitFor, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { SettingsSelect } from '@/components/settings/settings-primitives'
import { I18nProvider } from '@/i18n/i18n'
import * as api from '@/lib/chat-integrations-api'
import { makeBootstrap, project } from '@/test/fixtures'
import type { ChatIntegrationSettings } from '@/types/chat-integrations'

import { ProjectChatGroupDialog } from './project-chat-group-dialog'
import { useChatIntegrationSettings, useChatProjectGroups } from '@/components/settings/chat-binding-support'

vi.mock('@/lib/chat-integrations-api', async (importOriginal) => ({
  ...await importOriginal<typeof import('@/lib/chat-integrations-api')>(),
  fetchChatIntegration: vi.fn(),
  fetchChatIntegrationChats: vi.fn(),
  fetchChatProjectGroups: vi.fn(),
}))

const settings = (): ChatIntegrationSettings => ({
  connection: { id: 'connection-1', provider: 'feishu', name: 'Feishu', status: 'connected', config: {}, scopes: [], channels: [], linkbackEnabled: false, deliveryAttempts: 0, connectedBy: 'u', createdAt: '', updatedAt: '' },
  identity: null, bindings: [], bindableTeamIds: ['team-1'], credentialsConfigured: true, webhookURL: '', canManage: true,
  permissions: { tenant: { status: 'authorized' }, workspace: { canManage: true }, teams: { manageableTeamIds: ['team-1'], privateTeamIds: [] } },
})

beforeEach(() => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  localStorage.setItem('flow:locale', 'en-US')
  vi.mocked(api.fetchChatIntegration).mockResolvedValue(settings())
  vi.mocked(api.fetchChatIntegrationChats).mockResolvedValue({ items: [{ id: 'oc_room', name: 'Room', external: false }], hasMore: false })
  vi.mocked(api.fetchChatProjectGroups).mockResolvedValue({ groups: [], canManage: true })
})
afterEach(() => { vi.unstubAllGlobals(); vi.clearAllMocks() })

async function openForm() {
  render(<MemoryRouter><I18nProvider><ProjectChatGroupDialog open onOpenChange={vi.fn()} provider="feishu" project={{ ...project, teamIds: ['team-1'] }} data={makeBootstrap()}/></I18nProvider></MemoryRouter>)
  return screen.findByRole('form', { name: 'Add group binding' })
}

it('wears the notification panel skin, not the project form dialog or the settings dialog', async () => {
  await openForm()
  const dialog = screen.getByRole('dialog')
  expect(dialog).toHaveClass('chat-group-dialog')
  expect(dialog).not.toHaveClass('project-detail-page__form-dialog', 'feature-dialog', 'dialog-content')
  expect(within(dialog).getByRole('button', { name: 'Close' })).toBeInTheDocument()
})

it('renders selects as the shared settings select with a sized chevron', async () => {
  const form = await openForm()
  for (const name of ['Group', 'Team', 'Default template', 'Card language']) {
    const trigger = within(form).getByRole('combobox', { name })
    expect(trigger).toHaveClass('settings-select')
    const chevron = trigger.querySelector('svg')
    expect(chevron).toHaveAttribute('width', '9')
    expect(chevron).toHaveAttribute('height', '5')
  }
})

it('renders the notification options as checkbox rows and the Flow-only options as the shared switch', async () => {
  const form = await openForm()
  const options = form.querySelector('.chat-group-dialog__options')!
  const checkboxes = [...options.querySelectorAll('button[role="checkbox"]')]
  expect(checkboxes.map(box => box.getAttribute('aria-label'))).toEqual(['Issue created', 'Status changed', 'Assignee changed', 'Comment added', 'Project update published', 'Initiative update published'])
  expect(within(form).getByRole('checkbox', { name: 'Issue created' })).toBeChecked()
  expect(within(form).getByRole('checkbox', { name: 'Comment added' })).not.toBeChecked()
  const switches = [...form.querySelectorAll<HTMLInputElement>('input[type="checkbox"]')]
  expect(switches.length).toBeGreaterThanOrEqual(5)
  for (const input of switches) expect(input).toHaveAttribute('data-control', 'toggle')
  expect(within(form).getByRole('checkbox', { name: 'Allow creating issues' })).toBeChecked()
})

it("leads with the project notifications switch, as the reference's Slack window does", async () => {
  const form = await openForm()
  const head = form.querySelector('.chat-dialog-head')!
  expect(head).toHaveTextContent('Project notifications')
  expect(head).toHaveTextContent('Send notifications to a Feishu group.')
  expect(within(head as HTMLElement).getByRole('checkbox', { name: 'Binding enabled' })).toBeChecked()
  expect(screen.getByRole('dialog')).toHaveTextContent('Feishu notifications for')
})

it('gives every icon in the dialog an explicit size (the project glyph is sized by its own class)', async () => {
  await openForm()
  const dialog = screen.getByRole('dialog')
  const unsized = [...dialog.querySelectorAll('svg, img')].filter(icon => !icon.matches('svg[class*="glyph"]') && (!icon.getAttribute('width') || !icon.getAttribute('height')))
  expect(unsized.map(icon => icon.outerHTML.slice(0, 80))).toEqual([])
})

it('lays rows out as copy on the left and the control on the right', async () => {
  const form = await openForm()
  const row = within(form).getByRole('combobox', { name: 'Card language' }).closest('.feature-row')!
  expect(row.firstElementChild?.tagName).toBe('DIV')
  expect(row.firstElementChild).toHaveTextContent('Card language')
  expect(row.lastElementChild?.tagName).toBe('ASIDE')
})

it('shows the placeholder on the phone select while no option is chosen', () => {
  const original = window.matchMedia
  window.matchMedia = ((query: string) => ({ matches: true, media: query, onchange: null, addEventListener: () => undefined, removeEventListener: () => undefined, addListener: () => undefined, removeListener: () => undefined, dispatchEvent: () => false })) as typeof window.matchMedia
  try {
    const { container } = render(<I18nProvider><SettingsSelect label="Group" options={[{ value: 'a', label: 'Alpha' }]} value="__none__" placeholder="Select group" onChange={vi.fn()}/></I18nProvider>)
    const native = container.querySelector<HTMLSelectElement>('select.settings-select-native')!
    expect(native.value).toBe('__none__')
    expect(native.selectedOptions[0]).toHaveTextContent('Select group')
  } finally { window.matchMedia = original }
})

it("lists a member's view of the connected groups read-only, without the binding configuration", async () => {
  vi.mocked(api.fetchChatProjectGroups).mockResolvedValue({ groups: [{ id: 'binding-1', chatName: 'Release room', provider: 'feishu' }], canManage: false })
  render(<MemoryRouter><I18nProvider><ProjectChatGroupDialog open onOpenChange={vi.fn()} provider="feishu" project={{ ...project, teamIds: ['team-1'] }} data={makeBootstrap()} canManage={false}/></I18nProvider></MemoryRouter>)
  const dialog = await screen.findByRole('dialog')
  expect(await within(dialog).findByText('Release room')).toBeInTheDocument()
  expect(dialog).toHaveTextContent("Only owners of this project's teams can change its groups.")
  expect(dialog).toHaveTextContent('The Feishu groups connected to this project receive its notifications.')
  expect(within(dialog).queryByRole('form')).not.toBeInTheDocument()
  expect(within(dialog).getAllByRole('button').map(button => button.getAttribute('aria-label') ?? button.textContent)).toEqual(['Close'])
  expect(api.fetchChatIntegration).not.toHaveBeenCalled()
})

it("shows a manager the project's other groups by name next to the ones they manage", async () => {
  vi.mocked(api.fetchChatIntegration).mockResolvedValue({ ...settings(), bindings: [{ id: 'binding-own', connectionId: 'connection-1', chatId: 'oc_own', chatName: 'Own room', teamId: 'team-1', projectIds: [project.id], events: ['issue.created'], enabled: true, allowCreate: false, allowUpdate: false }] })
  vi.mocked(api.fetchChatProjectGroups).mockResolvedValue({ groups: [{ id: 'binding-own', chatName: 'Own room', provider: 'feishu' }, { id: 'binding-other', chatName: 'Other team room', provider: 'feishu' }], canManage: true })
  render(<MemoryRouter><I18nProvider><ProjectChatGroupDialog open onOpenChange={vi.fn()} provider="feishu" project={{ ...project, teamIds: ['team-1'] }} data={makeBootstrap()}/></I18nProvider></MemoryRouter>)
  const dialog = await screen.findByRole('dialog')
  expect(await within(dialog).findByText('Other team room')).toBeInTheDocument()
  expect(within(dialog).getAllByText('Own room')).toHaveLength(1)
})

it("starts on the project's only shareable team", async () => {
  const form = await openForm()
  expect(within(form).getByRole('combobox', { name: 'Team' })).not.toHaveTextContent('Select team')
})

it('saves the project scope after the team is picked', async () => {
  const save = vi.spyOn(api, 'saveChatBinding').mockResolvedValue({})
  const form = await openForm()
  const user = userEvent.setup()
  await user.click(await within(form).findByRole('combobox', { name: 'Group' }))
  await user.click(await screen.findByRole('option', { name: 'Room' }))
  await user.click(within(form).getByLabelText(/I approve sharing/))
  await user.click(within(form).getByRole('button', { name: 'Save group binding' }))
  expect(save).toHaveBeenCalledWith('feishu', expect.objectContaining({ chatId: 'oc_room', projectIds: [project.id] }))
})

it.each([
  ['answer', 'provider change'], ['failure', 'provider change'],
  ['answer', 'reload'], ['failure', 'reload'],
])('ignores an older group and settings %s after a %s', async (result, change) => {
  let finishGroups!: () => void, finishSettings!: () => void
  vi.mocked(api.fetchChatProjectGroups).mockImplementationOnce(() => new Promise((resolve, reject) => {
    finishGroups = () => result === 'failure' ? reject(new Error('Old group error')) : resolve({ groups: [], canManage: true })
  })).mockResolvedValueOnce({ groups: [{ id: 'new', provider: 'lark', chatName: 'Current' }], canManage: false })
  vi.mocked(api.fetchChatIntegration).mockImplementationOnce(() => new Promise((resolve, reject) => {
    finishSettings = () => result === 'failure' ? reject(new Error('Old settings error')) : resolve(settings())
  })).mockResolvedValueOnce({ ...settings(), canManage: false })
  const hook = renderHook((provider: 'feishu' | 'lark') => ({
    groups: useChatProjectGroups(provider, project.id), integration: useChatIntegrationSettings(provider),
  }), { initialProps: 'feishu' as 'feishu' | 'lark', wrapper: I18nProvider })
  await waitFor(() => expect(finishSettings).toBeDefined())
  if (change === 'provider change') hook.rerender('lark')
  else await act(async () => {
    await Promise.all([hook.result.current.groups.reload(), hook.result.current.integration.reload()])
  })
  await waitFor(() => expect(hook.result.current.groups.groups?.[0].chatName).toBe('Current'))
  await act(async () => { finishGroups(); finishSettings() })
  expect.soft(hook.result.current.groups).toMatchObject({ canManage: false, groups: [{ chatName: 'Current' }] })
  expect.soft(hook.result.current.integration).toMatchObject({ settings: { canManage: false }, error: '', loading: false })
  await act(async () => {
    await hook.result.current.groups.reload()
    await hook.result.current.integration.reload()
  })
  expect(hook.result.current.groups.canManage).toBe(true)
  expect(hook.result.current.integration.settings?.canManage).toBe(true)
  hook.rerender(change === 'provider change' ? 'feishu' : 'lark')
  expect(hook.result.current.groups.groups).toBeUndefined()
  expect(hook.result.current.integration.settings).toBeNull()
  await waitFor(() => expect(hook.result.current.groups.loading).toBe(false))
})
