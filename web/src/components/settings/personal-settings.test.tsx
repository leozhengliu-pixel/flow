import { EditorShell } from './mention-field-shell'
import * as navigationDialogs from '@/components/ui/action-dialog-service'
import { VirtuosoMockContext } from "react-virtuoso";
import { DESKTOP_LAYOUT_QUERY } from '@/lib/layout-breakpoints'
import type { ComponentProps } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

vi.hoisted(() => {
  Object.defineProperty(window, 'matchMedia', {
    configurable: true,
    value: () => ({
      matches: false,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    }),
  })
})

import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { I18nProvider } from '@/i18n/i18n'
import type { SettingsPageId } from '@/lib/app-routes'
import { makeBootstrap, viewer } from '@/test/fixtures'
import { Link, MemoryRouter } from 'react-router-dom'
import { clearSessionCaches } from '@/lib/session-cache-registry'

const api = vi.hoisted(() => ({
  updateAccountProfile: vi.fn(), removeMember: vi.fn(), fetchAccountIdentities: vi.fn(), fetchAuthProviders: vi.fn(), fetchAccountSessions: vi.fn(),
  listPushSubscriptions: vi.fn(), deletePushSubscription: vi.fn(), revokeAccountSession: vi.fn(),
  revokeOtherAccountSessions: vi.fn(), revokeOAuthAuthorization: vi.fn(), updateNotificationPreferences: vi.fn(),
  createAPIKey: vi.fn(), updateAPIKey: vi.fn(), revokeAPIKey: vi.fn(), rotateAPIKey: vi.fn(), logoutAccount: vi.fn(),
  fetchPasskeys: vi.fn(), beginPasskeyRegistration: vi.fn(), finishPasskeyRegistration: vi.fn(),
  updatePasskey: vi.fn(), deletePasskey: vi.fn(), fetchCommitSigningKey: vi.fn(),
  addCommitSigningKey: vi.fn(), removeCommitSigningKey: vi.fn(),
  unlinkAccountIdentity: vi.fn(),
  fetchPersonalDataExports: vi.fn().mockResolvedValue([]), requestPersonalDataExport: vi.fn(), deleteAccount: vi.fn(),
}))
vi.mock('@/lib/api', () => api)

import { reconcileThemeSettings, themeNeedsAccountSync } from '@/lib/theme'
import { PersonalSettings } from './personal-settings'

const values = {
  homeView: 'Flow Agent (default)', displayNames: 'Full name', firstDay: 'Monday', emoticons: true,
  sendComments: 'Enter', fontSize: 'Default', pointerCursor: false, underlineLinks: false,
  disableAnimatedImages: false, interfaceTheme: 'System preference', desktopLinks: false,
  autoAssign: false, assignStarted: false,
}

function props(page: SettingsPageId) {
  return {
    page,
    data: makeBootstrap({
      userSettings: { [viewer.id]: { userId: viewer.id, username: viewer.name, jobTitle: 'Engineer' } } as never,
      apiKeys: [], agentSkills: [], integrationConnections: [], oauthAuthorizations: [],
    }),
    values,
    setValue: vi.fn(), onNavigate: vi.fn(), onReload: vi.fn().mockResolvedValue(undefined),
    onBack: vi.fn(), onCustomizeSidebar: vi.fn(),
  } as unknown as ComponentProps<typeof PersonalSettings>
}

it('places personal comment suggestions between guidance and skills and saves the choice', async () => {
  const input = props('agents')
  render(<MemoryRouter><I18nProvider><PersonalSettings {...input} /></I18nProvider></MemoryRouter>)
  const toggle = screen.getByRole('checkbox', { name: 'Enable suggested actions on comments' })
  expect(toggle).toBeChecked()
  expect(screen.getByText('Allow the Flow Agent to identify and suggest next steps on comment threads')).toBeInTheDocument()
  const guidance = screen.getByRole('textbox', { name: 'AI prompt rules' })
  const skills = screen.getByText('Skills')
  expect(guidance.compareDocumentPosition(toggle) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
  expect(toggle.compareDocumentPosition(skills) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
  await userEvent.click(screen.getByText('Enable suggested actions on comments', { selector: 'label' }))
  expect(input.setValue).toHaveBeenCalledWith('suggestedActionsOnComments', false)
})

describe('personal settings workflows', () => {
  it('keeps the desktop sidebar action compact with a descriptive accessible name', async () => {
    const media = vi.spyOn(window, 'matchMedia').mockImplementation(query => ({ matches: query === DESKTOP_LAYOUT_QUERY, addEventListener: vi.fn(), removeEventListener: vi.fn() }) as unknown as MediaQueryList)
    try {
      const input = props('preferences')
      render(<I18nProvider><PersonalSettings {...input}/></I18nProvider>)
      const customize = screen.getByRole('button', { name: 'Customize sidebar' })
      expect(customize).toHaveTextContent(/^Customize$/)
      await userEvent.click(customize)
      expect(input.onCustomizeSidebar).toHaveBeenCalledOnce()
    } finally { media.mockRestore() }
  })

  it('omits the extra Refresh control only on desktop', async () => {
    const media=vi.spyOn(window,'matchMedia').mockImplementation(query=>({matches:query===DESKTOP_LAYOUT_QUERY,addEventListener:vi.fn(),removeEventListener:vi.fn()}) as unknown as MediaQueryList)
    try {
      api.fetchAccountSessions.mockResolvedValue([{id:'audit',current:true,name:'Audit browser',createdAt:'2026-01-01',lastSeenAt:'2026-01-01',expiresAt:'2027-01-01'}])
      render(<MemoryRouter><I18nProvider><PersonalSettings {...props('account-security')}/></I18nProvider></MemoryRouter>)
      expect(await screen.findByText('Audit browser')).toBeVisible()
      expect(screen.queryByRole('button',{name:'Refresh'})).toBeNull()
    } finally {media.mockRestore()}
  })
  it('shows session geography only when supplied and refreshes the actual session list', async () => {
    const session = { id: 'audit', current: true, name: 'Audit browser', createdAt: '2026-01-01', lastSeenAt: '2026-01-01', expiresAt: '2027-01-01' }
    api.fetchAccountSessions.mockResolvedValueOnce([{ ...session, location: 'Test city', countryCodes: ['US', 'JP'] }]).mockResolvedValue([session])
    render(<MemoryRouter><I18nProvider><PersonalSettings {...props('account-security')}/></I18nProvider></MemoryRouter>)
    expect(await screen.findByText(/Test city/)).toHaveTextContent('(US, JP)')
    await userEvent.click(screen.getByRole('button', { name: 'Refresh' }))
    await waitFor(() => expect(screen.queryByText(/Test city/)).not.toBeInTheDocument())
    expect(api.fetchAccountSessions).toHaveBeenCalledTimes(2)
  })
  it('shows the account email and a truthful empty state when the account has no email', () => {
    const input = props('profile')
    const wrap = (data: typeof input.data) => <MemoryRouter><I18nProvider><PersonalSettings {...input} data={data}/></I18nProvider></MemoryRouter>
    const { rerender } = render(wrap({ ...input.data, viewer: { ...input.data.viewer, email: 'audit@example.test' } }))
    expect(screen.getByText('audit@example.test')).toBeVisible()
    rerender(wrap({ ...input.data, viewer: { ...input.data.viewer, email: '' } }))
    expect(screen.queryByText('audit@example.test')).not.toBeInTheDocument()
  })
  const credentialsDescriptor = Object.getOwnPropertyDescriptor(navigator, 'credentials')
  afterEach(() => {
    vi.unstubAllGlobals()
    if (credentialsDescriptor) Object.defineProperty(navigator, 'credentials', credentialsDescriptor)
    else Reflect.deleteProperty(navigator, 'credentials')
  })
  beforeEach(() => {
    localStorage.removeItem('flow:locale')
    Object.values(api).forEach(mock => mock.mockReset())
    api.updateAccountProfile.mockResolvedValue({})
    api.removeMember.mockResolvedValue(undefined)
    api.listPushSubscriptions.mockResolvedValue([])
    api.fetchAccountSessions.mockResolvedValue([])
    api.fetchPersonalDataExports.mockResolvedValue([])
    api.createAPIKey.mockResolvedValue({ key: { id: 'key-1' }, secret: 'flow_test_secret' })
    api.updateAPIKey.mockResolvedValue({ id: 'key-1', name: 'Updated key', scopes: ['read'], teamIds: [] })
    api.revokeAPIKey.mockResolvedValue(undefined)
    api.rotateAPIKey.mockResolvedValue({ key: { id: 'key-1' }, secret: 'flow_rotated_secret' })
    api.fetchAccountIdentities.mockResolvedValue([])
    api.fetchAuthProviders.mockResolvedValue({ email: true, providers: [] })
    api.fetchPasskeys.mockResolvedValue([])
    api.fetchCommitSigningKey.mockResolvedValue(null)
    api.addCommitSigningKey.mockResolvedValue({ name: 'Laptop key', type: 'ssh', fingerprint: 'SHA256:test', addedAt: '2026-09-04T00:00:00.000Z' })
    api.removeCommitSigningKey.mockResolvedValue(undefined)
    api.deletePasskey.mockResolvedValue(undefined)
    api.logoutAccount.mockResolvedValue(undefined)
    api.updateNotificationPreferences.mockImplementation(async value => value)
  })

  it('shows the locale default first day until the user picks one', () => {
    const input = { ...props('preferences'), values: { ...values, firstDay: '' } } as ComponentProps<typeof PersonalSettings>
    const { unmount } = render(<I18nProvider><PersonalSettings {...input}/></I18nProvider>)
    expect(screen.getByRole('combobox', { name: 'First day of the week' })).toHaveTextContent('Sunday')
    unmount()
    render(<I18nProvider><PersonalSettings {...props('preferences')}/></I18nProvider>)
    expect(screen.getByRole('combobox', { name: 'First day of the week' })).toHaveTextContent('Monday')
  })

  it('keeps an explicit System choice over another device’s cached theme', async () => {
    const input = props('preferences')
    const user = userEvent.setup()
    const view = (interfaceTheme: string) => (
      <I18nProvider><PersonalSettings {...input} values={{ ...input.values, interfaceTheme }}/></I18nProvider>
    )
    const { rerender } = render(view('Dark'))
    screen.getByRole('combobox', { name: 'Interface theme' }).focus()
    await user.keyboard('{Enter}')
    await user.click(await screen.findByRole('option', { name: 'System preference' }))
    expect(input.setValue).toHaveBeenCalledWith('interfaceTheme', expect.any(String))
    const interfaceTheme = String(vi.mocked(input.setValue).mock.calls[0][1])
    for (const cached of ['Light', 'Dark']) {
      const applied = reconcileThemeSettings({ interfaceTheme }, { interfaceTheme: cached })
      expect(themeNeedsAccountSync({ interfaceTheme }, applied)).toBe(false)
      expect(applied.interfaceTheme).toBe('System preference')
    }
    rerender(view(interfaceTheme))
    expect(screen.getByRole('combobox', { name: 'Interface theme' })).toHaveTextContent('System preference')
    expect(screen.getByRole('combobox', { name: 'Light theme' })).toBeVisible()
    expect(screen.getByRole('combobox', { name: 'Dark theme' })).toBeVisible()
  })

  it('updates preference toggles, menus, and sidebar customization', async () => {
    const user = userEvent.setup()
    const input = props('preferences')
    render(<I18nProvider><PersonalSettings {...input}/></I18nProvider>)
    await user.click(screen.getByRole('checkbox', { name: 'Auto-assign to self' }))
    expect(input.setValue).toHaveBeenCalledWith('autoAssign', true)
    screen.getByRole('combobox', { name: 'Default home view' }).focus()
    await user.keyboard('{Enter}')
    await user.click(await screen.findByRole('option', { name: 'Inbox' }))
    expect(input.setValue).toHaveBeenCalledWith('homeView', 'Inbox')
    await user.click(screen.getByRole('button', { name: 'Customize' }))
    expect(input.onCustomizeSidebar).toHaveBeenCalledOnce()
  })

  it('enrolls a passkey using binary WebAuthn options and serializes the credential for verification', async () => {
    const user = userEvent.setup()
    class Credential {
      id = 'credential-one'
      type = 'public-key'
      rawId = new Uint8Array([251, 255]).buffer
      response = {
        clientDataJSON: new Uint8Array([1, 2, 3]).buffer,
        attestationObject: new Uint8Array([4, 5]).buffer,
        getTransports: () => ['internal'],
      }
    }
    vi.stubGlobal('PublicKeyCredential', Credential)
    vi.stubGlobal('isSecureContext', true)
    const create = vi.fn().mockResolvedValue(new Credential())
    Object.defineProperty(navigator, 'credentials', {configurable:true,value:{create}})
    api.beginPasskeyRegistration.mockResolvedValue({registrationId:'registration-one',options:{publicKey:{challenge:'AQID',rp:{name:'Flow',id:'localhost'},user:{id:'-_8',name:'viewer',displayName:'Viewer'},pubKeyCredParams:[{type:'public-key',alg:-7}],excludeCredentials:[{type:'public-key',id:'BAU',transports:['usb']}]}}})
    api.finishPasskeyRegistration.mockResolvedValue({id:'passkey-one',name:'Passkey',createdAt:'2026-09-01T00:00:00Z'})
    render(<I18nProvider><PersonalSettings {...props('account-security')}/></I18nProvider>)
    await user.click(await screen.findByRole('button',{name:'New passkey'}))
    await screen.findByText('Passkey', {exact:true})
    const options = create.mock.calls[0][0].publicKey
    expect([...new Uint8Array(options.challenge)]).toEqual([1,2,3])
    expect([...new Uint8Array(options.user.id)]).toEqual([251,255])
    expect([...new Uint8Array(options.excludeCredentials[0].id)]).toEqual([4,5])
    expect(options.rp.id).toBe('localhost')
    expect(api.finishPasskeyRegistration).toHaveBeenCalledWith({registrationId:'registration-one',name:'Passkey',credential:{id:'credential-one',type:'public-key',rawId:'-_8',response:{clientDataJSON:'AQID',attestationObject:'BAU',transports:['internal']}}})
  })

  it('checks the session when the passkey prompt finishes', async () => {
    class Credential {
      id = 'test'
      type = 'public-key'
      rawId = new ArrayBuffer(1)
      response = { clientDataJSON: new ArrayBuffer(1), attestationObject: new ArrayBuffer(1) }
    }
    vi.stubGlobal('PublicKeyCredential', Credential)
    vi.stubGlobal('isSecureContext', true)
    const create = vi.fn(async () => { clearSessionCaches(viewer.id); return new Credential() })
    Object.defineProperty(navigator, 'credentials', { configurable: true, value: { create } })
    api.finishPasskeyRegistration.mockResolvedValue({ id: 'test', name: 'Passkey', createdAt: '2026-09-01T00:00:00Z' })
    api.beginPasskeyRegistration.mockResolvedValue({ registrationId: 'test', options: { challenge: 'AQ', user: { id: 'Ag' } } })
    render(<I18nProvider><PersonalSettings {...props('account-security')}/></I18nProvider>)
    await userEvent.click(await screen.findByRole('button', { name: 'New passkey' }))
    expect(create).toHaveBeenCalledOnce()
    expect(api.finishPasskeyRegistration).not.toHaveBeenCalled()
  })

  it('does not save a cancelled passkey enrollment and permits retry', async () => {
    const user = userEvent.setup()
    vi.stubGlobal('PublicKeyCredential', class {})
    vi.stubGlobal('isSecureContext', true)
    const create = vi.fn().mockResolvedValue(null)
    Object.defineProperty(navigator, 'credentials', {configurable:true,value:{create}})
    api.beginPasskeyRegistration.mockResolvedValue({registrationId:'canceled',options:{challenge:'AQ',user:{id:'Ag'}}})
    render(<I18nProvider><PersonalSettings {...props('account-security')}/></I18nProvider>)
    const enroll = await screen.findByRole('button',{name:'New passkey'})
    await user.click(enroll)
    await waitFor(()=>expect(enroll).toBeEnabled())
    expect(create).toHaveBeenCalledOnce()
    expect(api.finishPasskeyRegistration).not.toHaveBeenCalled()
    expect(screen.getByText('No passkeys registered')).toBeVisible()
    await user.click(enroll)
    await waitFor(()=>expect(create).toHaveBeenCalledTimes(2))
  })

  it('renames and revokes a passkey only after confirming, preserving it after cancellation', async () => {
    const user = userEvent.setup()
    const passkey = {id:'passkey-one',name:'Laptop',createdAt:'2026-09-01T00:00:00Z',lastUsedAt:'2026-09-02T00:00:00Z'}
    api.fetchPasskeys.mockResolvedValue([passkey])
    api.updatePasskey.mockImplementation(async (id,name)=>({...passkey,id,name}))
    render(<I18nProvider><PersonalSettings {...props('account-security')}/></I18nProvider>)
    await user.click(await screen.findByRole('button',{name:'Rename'}))
    await user.clear(screen.getByRole('textbox',{name:'Passkey name'}))
    await user.type(screen.getByRole('textbox',{name:'Passkey name'}), '  Work laptop  {Enter}')
    await screen.findByText('Work laptop', {exact:true})
    expect(api.updatePasskey).toHaveBeenCalledWith('passkey-one','Work laptop')
    await user.click(screen.getByRole('button',{name:'Revoke'}))
    await user.click(within(screen.getByRole('dialog',{name:'Revoke passkey?'})).getByRole('button',{name:'Cancel'}))
    expect(api.deletePasskey).not.toHaveBeenCalled()
    expect(screen.getByText('Work laptop')).toBeVisible()
    await user.click(screen.getByRole('button',{name:'Revoke'}))
    await user.click(within(screen.getByRole('dialog',{name:'Revoke passkey?'})).getByRole('button',{name:'Revoke'}))
    await screen.findByText('No passkeys registered')
    expect(api.deletePasskey).toHaveBeenCalledWith('passkey-one')
  })

  it('skips leading punctuation in profile initials', () => {
    const input = props('profile')
    input.data.viewer = { ...input.data.viewer, displayName: '[mobile] Skyler Anderson' }
    render(<I18nProvider><PersonalSettings {...input}/></I18nProvider>)
    expect(screen.getByText('SA').closest('.personal-avatar')).not.toBeNull()
  })

  it('shows the viewer\'s profile picture when one is set', () => {
    const input = props('profile')
    input.data.viewer = { ...input.data.viewer, avatarUrl: '/uploads/me.png' }
    const { container } = render(<I18nProvider><PersonalSettings {...input}/></I18nProvider>)
    expect(container.querySelector('.personal-avatar img')).toHaveAttribute('src', '/uploads/me.png')
  })

  it('validates and persists profile edits and workspace departure', async () => {
    const user = userEvent.setup()
    const input = props('profile')
    render(<I18nProvider><PersonalSettings {...input}/></I18nProvider>)
    const editGlyph = screen.getByRole('button', { name: 'Change email' }).querySelector('svg')
    expect(editGlyph).toHaveAttribute('viewBox', '0 0 16 16')
    expect(editGlyph?.querySelectorAll('path')).toHaveLength(3)
    const fullName = screen.getByRole('textbox', { name: 'Full name' })
    await user.clear(fullName)
    await user.type(fullName, 'Updated Viewer')
    await user.click(screen.getByRole('button', { name: 'Update' }))
    await waitFor(() => expect(api.updateAccountProfile).toHaveBeenCalledWith(expect.objectContaining({ displayName: 'Updated Viewer', username: viewer.name, jobTitle: 'Engineer' })))
    expect(input.onReload).toHaveBeenCalled()

    await user.click(screen.getByRole('button', { name: 'Leave workspace' }))
    await user.click(await screen.findByRole('button', { name: 'Leave workspace' }))
    await waitFor(() => expect(api.removeMember).toHaveBeenCalledWith('workspace', viewer.id))
    expect(input.onBack).toHaveBeenCalled()
  })

  it('localizes every personal page and its portal controls in Chinese', async () => {
    localStorage.setItem('flow:locale', 'zh-CN')
    const user = userEvent.setup()
    const view = render(<I18nProvider><PersonalSettings {...props('preferences')}/></I18nProvider>)
    expect(screen.getByRole('heading', { name: '偏好设置' })).toBeInTheDocument()
    await user.click(screen.getByRole('combobox', { name: '每周第一天' }))
    expect(await screen.findByRole('option', { name: '星期六' })).toBeInTheDocument()
    await user.keyboard('{Escape}')

    view.rerender(<I18nProvider><PersonalSettings {...props('notifications')}/></I18nProvider>)
    await user.click(screen.getByRole('button', { name: /桌面端/ }))
    expect(await screen.findByRole('heading', { name: '桌面端' })).toBeInTheDocument()
    expect(screen.getByRole('checkbox', { name: '通知声音' })).toBeInTheDocument()
    expect(screen.getByRole('heading', { name: '通用通知' })).toBeInTheDocument()
    expect(screen.getByText('适用于所有已启用通知的浏览器')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '通知' }))
    expect(screen.getByRole('heading', { name: '通知' })).toBeInTheDocument()

    view.rerender(<I18nProvider><PersonalSettings {...props('code-and-reviews')}/></I18nProvider>)
    await user.click(screen.getByRole('combobox', { name: 'Git 附件格式' }))
    expect(await screen.findByRole('option', { name: '标题' })).toBeInTheDocument()
    expect(screen.getByRole('option', { name: '标题和 URL' })).toBeInTheDocument()
  })

  it.each([null, '/join', '/other/settings/notifications'])('refreshes removed devices only in the original workspace (navigation: %s)', async destination => {
    const input = props('notifications')
    const original = location.href
    let finish!: () => void
    api.deletePushSubscription.mockReturnValueOnce(new Promise<void>(resolve => { finish = resolve }))
    api.listPushSubscriptions.mockResolvedValueOnce([{ id: 'device', userAgent: 'Test browser', createdAt: '2026-01-01' }])
    try {
      history.replaceState(null, '', `/${input.data.workspace.urlKey}/settings/notifications`)
      const view = render(<I18nProvider><PersonalSettings {...input} notificationChannel="desktop" /></I18nProvider>)
      await userEvent.click(await screen.findByRole('button', { name: 'Remove' }))
      expect(api.deletePushSubscription).toHaveBeenCalledWith('device')
      if (destination) {
        history.replaceState(null, '', destination)
        view.unmount()
      }
      await act(async () => { finish() })
      expect(api.listPushSubscriptions).toHaveBeenCalledTimes(destination ? 1 : 2)
    } finally {
      history.replaceState(null, '', original)
    }
  })

  it('uses full-row phone channel links while keeping unavailable channels disabled', async () => {
    vi.stubGlobal('matchMedia', (query: string) => ({ matches: query === '(max-width: 767px)', addEventListener: vi.fn(), removeEventListener: vi.fn() }))
    const user = userEvent.setup()
    const input = props('notifications')
    render(<MemoryRouter><I18nProvider><PersonalSettings {...input}/></I18nProvider></MemoryRouter>)
    expect(await screen.findByRole('checkbox', { name: 'Priority inbox' })).toBeVisible()
    expect(screen.getByRole('button', { name: 'Mobile' })).toBeDisabled()
    expect(screen.getByRole('button', { name: 'Slack' })).toBeDisabled()
    const desktop = screen.getByRole('link', { name: 'Desktop' })
    expect(desktop).toHaveClass('personal-channel-action')
    expect(desktop.closest('.personal-channel')?.querySelector('.personal-channel-status')).toBeInTheDocument()
    await user.click(desktop)
    expect(await screen.findByRole('checkbox', { name: 'Enable desktop notifications' })).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Notifications' }))
    await user.click(screen.getByRole('link', { name: 'Email' }))
    expect(await screen.findByRole('checkbox', { name: 'Enable email notifications' })).toBeVisible()
  })

  it.each(['desktop', 'email'] as const)('offers Pulse summaries on the %s channel, on by default and user-toggleable', async channel => {
    const user = userEvent.setup()
    const base = props('notifications')
    // Legacy saved preferences have no Pulse entry; the category still defaults on.
    const categories = { assignments: true, statusChanges: true, comments: true, mentions: true, reactions: true, subscriptions: true, documents: true, updates: true, reminders: true, loops: true, integrations: true, customerRequests: true, triage: true }
    const preferences = { userId: viewer.id, inbox: { enabled: true, categories }, email: { enabled: true, categories }, desktop: { enabled: true, categories }, emailFormat: 'digest', delayLowPriority: true, immediateUrgent: true, soundEnabled: true, updatedAt: '' }
    const input = { ...base, data: { ...base.data, notificationPreferences: { [viewer.id]: preferences } }, notificationChannel: channel } as unknown as ComponentProps<typeof PersonalSettings>
    render(<I18nProvider><PersonalSettings {...input}/></I18nProvider>)
    expect(screen.getByText('Daily or weekly summaries of your subscribed project and initiative updates')).toBeInTheDocument()
    const toggle = screen.getByRole('checkbox', { name: 'Pulse summaries' })
    expect(toggle).toBeChecked()
    await user.click(toggle)
    await waitFor(() => expect(api.updateNotificationPreferences).toHaveBeenCalled())
    const saved = api.updateNotificationPreferences.mock.calls.at(-1)?.[0]
    expect(saved[channel].categories.pulse).toBe(false)
    expect(saved[channel].categories.comments).toBe(true)
  })

  it('localizes the Pulse summaries notification category', () => {
    localStorage.setItem('flow:locale', 'zh-CN')
    const input = { ...props('notifications'), notificationChannel: 'email' } as ComponentProps<typeof PersonalSettings>
    render(<I18nProvider><PersonalSettings {...input}/></I18nProvider>)
    expect(screen.getByRole('checkbox', { name: '动态摘要' })).toBeInTheDocument()
    expect(screen.getByText('你订阅的项目和目标更新的每日或每周摘要')).toBeInTheDocument()
  })

  it.each([
    ['profile', '个人资料'],
    ['account-security', '安全与访问'],
    ['connections', '已连接账户'],
    ['agents', 'Agent 个性化'],
  ] as const)('localizes the %s page heading', async (page, heading) => {
    localStorage.setItem('flow:locale', 'zh-CN')
    render(<MemoryRouter><I18nProvider><PersonalSettings {...props(page)}/></I18nProvider></MemoryRouter>)
    expect(await screen.findByRole('heading', { name: heading })).toBeInTheDocument()
  })

  it('renders the complete security inventory and supports session revocation', async () => {
    const user = userEvent.setup()
    const sessions = [
      { id: 'session-current', current: true, createdAt: '2026-08-01T00:00:00.000Z', lastSeenAt: '2026-09-04T06:30:00.000Z', expiresAt: '2026-10-04T06:30:00.000Z' },
      { id: 'session-other-1', current: false, createdAt: '2026-08-02T00:00:00.000Z', lastSeenAt: '2026-08-20T10:00:00.000Z', expiresAt: '2026-10-05T06:30:00.000Z' },
      { id: 'session-other-2', current: false, createdAt: '2026-08-03T00:00:00.000Z', lastSeenAt: '2026-08-19T10:00:00.000Z', expiresAt: '2026-10-06T06:30:00.000Z' },
    ]
    api.fetchAccountSessions.mockResolvedValue(sessions)
    api.revokeAccountSession.mockResolvedValue(undefined)
    api.revokeOtherAccountSessions.mockResolvedValue(undefined)
    render(<MemoryRouter><I18nProvider><PersonalSettings {...props('account-security')}/></I18nProvider></MemoryRouter>)
    expect(await screen.findByRole('heading', { name: 'Security & access' })).toBeVisible()
    expect(screen.getByRole('heading', { name: 'Sessions' })).toBeVisible()
    expect(screen.getByRole('heading', { name: '2 other sessions' })).toBeVisible()
    expect(screen.getByRole('heading', { name: 'Passkeys' })).toBeVisible()
    expect(screen.getByRole('heading', { name: 'Personal API keys' })).toBeVisible()
    expect(screen.getByText('No passkeys registered')).toBeVisible()
    expect(screen.getByText('No API keys created')).toBeVisible()
    expect(screen.getByRole('heading', { name: 'Commit signing key' })).toBeVisible()
    expect(screen.getByRole('heading', { name: 'Authorized applications' })).toBeVisible()
    const revokeButtons = screen.getAllByRole('button', { name: 'Revoke' })
    expect(revokeButtons).toHaveLength(2)
    await user.click(revokeButtons[0])
    const revokeDialog = await screen.findByRole('dialog')
    await user.click(within(revokeDialog).getByRole('button', { name: 'Revoke' }))
    expect(api.revokeAccountSession).toHaveBeenCalledWith('session-other-1')
    await user.click(screen.getByRole('button', { name: 'Revoke all' }))
    const dialog = await screen.findByRole('dialog')
    expect(dialog).toHaveTextContent('Revoke all other sessions?')
    await user.click(within(dialog).getByRole('button', { name: 'Revoke all' }))
    expect(api.revokeOtherAccountSessions).toHaveBeenCalledOnce()
  })

  it('clears only the deleted account’s recovered titles after confirmation', async () => {
    const { keepTitleRecovery, readTitleRecovery, titleRecoveryKey } = await import('@/lib/issue-title-recovery')
    const { readQueuedMessages, writeQueuedMessages } = await import('@/components/coding-sessions/coding-session-stream-model')
    const queues = [viewer.id, viewer.id + '2'].map(id => JSON.stringify(['one', id]))
    const message = { id: 'q', text: 'Next', createdAt: '' }
    for (const queue of queues) writeQueuedMessages(queue, 'cs-1', [message])
    const mine = titleRecoveryKey(viewer.id, 'one', 'issue')
    const theirs = titleRecoveryKey(viewer.id + '2', 'one', 'issue')
    keepTitleRecovery(mine, 'my words')
    keepTitleRecovery(theirs, 'other words')
    const user = userEvent.setup()
    api.fetchAccountSessions.mockResolvedValue([])
    api.deleteAccount.mockResolvedValueOnce(undefined)
    render(<MemoryRouter><I18nProvider><PersonalSettings {...props('account-security')}/></I18nProvider></MemoryRouter>)
    await user.click(await screen.findByRole('button', { name: 'Delete account…' }))
    const dialog = within(await screen.findByRole('dialog'))
    await user.type(dialog.getByRole('textbox', { name: 'Type your email to confirm' }), viewer.email)
    expect(readTitleRecovery(mine)).toBe('my words')
    await user.click(dialog.getByRole('button', { name: 'Delete account' }))
    expect(api.deleteAccount).toHaveBeenCalledWith(viewer.email)
    expect(readTitleRecovery(mine)).toBeUndefined()
    expect(readTitleRecovery(theirs)).toBe('other words')
    expect(readQueuedMessages(queues[0], 'cs-1')).toEqual([])
    expect(readQueuedMessages(queues[1], 'cs-1')).toEqual([message])
    localStorage.clear()
  })

  it('offers your data and account deletion below the security sections, not on the profile page', async () => {
    const user = userEvent.setup()
    const { unmount } = render(<I18nProvider><PersonalSettings {...props('profile')}/></I18nProvider>)
    expect(screen.queryByRole('button', { name: 'Request export' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Delete account…' })).toBeNull()
    unmount()

    api.fetchAccountSessions.mockResolvedValue([])
    render(<MemoryRouter><I18nProvider><PersonalSettings {...props('account-security')}/></I18nProvider></MemoryRouter>)
    const headings = (await screen.findAllByRole('heading')).map((heading) => heading.textContent)
    expect(headings.indexOf('Your data')).toBeGreaterThan(headings.indexOf('Authorized applications'))
    expect(headings.indexOf('Danger zone')).toBeGreaterThan(headings.indexOf('Your data'))
    await user.click(screen.getByRole('button', { name: 'Request export' }))
    expect(api.requestPersonalDataExport).toHaveBeenCalledOnce()

    await user.click(screen.getByRole('button', { name: 'Delete account…' }))
    const dialog = await screen.findByRole('dialog')
    const confirm = within(dialog).getByRole('button', { name: 'Delete account' })
    expect(confirm).toBeDisabled()
    await user.type(within(dialog).getByRole('textbox', { name: 'Type your email to confirm' }), viewer.email)
    expect(confirm).toBeEnabled()
  })

  it('keeps security empty states actionable and localizes them', async () => {
    localStorage.setItem('flow:locale', 'zh-CN')
    api.fetchAccountSessions.mockResolvedValue([])
    const input = props('account-security')
    render(<MemoryRouter><I18nProvider><PersonalSettings {...input}/></I18nProvider></MemoryRouter>)
    expect(await screen.findByRole('heading', { name: '安全与访问' })).toBeVisible()
    expect(screen.getByRole('heading', { name: '通行密钥' })).toBeVisible()
    expect(screen.getByText('尚未注册通行密钥')).toBeVisible()
    expect(screen.getByRole('heading', { name: '个人 API 密钥' })).toBeVisible()
    expect(screen.getByText('尚未创建 API 密钥')).toBeVisible()
    expect(screen.getByRole('button', { name: '新建 API 密钥' })).toBeVisible()
    expect(screen.getByRole('button', { name: '添加密钥' })).toBeEnabled()
    await userEvent.setup().click(screen.getByRole('button', { name: '新建 API 密钥' }))
    expect(input.onNavigate).toHaveBeenCalledWith('api')
  })

  it('windows a large list of personal keys and keeps the open menu mounted', async ({ onTestFinished }) => {
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
    onTestFinished(() => { vi.unstubAllGlobals() })
    const input = props('account-security')
    const apiKeys = Array.from({ length: 200 }, (_, i) => ({
      id: 'key' + i, name: 'Key ' + i, scopes: [], teamIds: [], creatorId: viewer.id, prefix: 'example', createdAt: '2026-09-01T00:00:00Z',
    }))
    input.data = { ...input.data, apiKeys }
    render(<MemoryRouter><I18nProvider><VirtuosoMockContext.Provider value={{ itemHeight: 66, viewportHeight: 500 }}>
      <div className="settings-main"><PersonalSettings {...input}/></div>
    </VirtuosoMockContext.Provider></I18nProvider></MemoryRouter>)
    expect(await screen.findByText('Key 4')).toBeVisible()
    expect(document.querySelectorAll('.personal-security-api-key-list .personal-security-api-key-row').length).toBeLessThan(40)
    const trigger = within(screen.getByText('Key 4').closest<HTMLElement>('.personal-security-api-key-row')!).getByLabelText('Open menu')
    await userEvent.setup().click(trigger)
    fireEvent.scroll(document.querySelector('.settings-main')!, { target: { scrollTop: 6600 } })
    expect(screen.getByText('Key 100')).toBeInTheDocument()
    expect(trigger).toBeInTheDocument()
    expect(screen.getByRole('dialog', { name: 'API key menu' })).toBeVisible()
  })

  it('keeps the create action in the API-key card header and existing-key actions in a menu', async () => {
    const user = userEvent.setup()
    const input = props('account-security')
    const key = { id: 'key-existing', name: 'CI key', scopes: null, teamIds: null, creatorId: viewer.id, prefix: 'flow_api_test', createdAt: '2026-09-01T00:00:00.000Z' }
    // OAuth access tokens (MCP sign-ins) are not personal keys.
    const oauthToken = { id: 'oauth_token_1', name: 'MCP OAuth token', scopes: ['read'], teamIds: [], creatorId: viewer.id, prefix: 'flow_oauth_test', oauthClientId: 'mcp-client', createdAt: '2026-09-02T00:00:00.000Z' }
    input.data = { ...input.data, apiKeys: [key, oauthToken] } as never
    input.onEditAPIKey = vi.fn()
    render(<MemoryRouter><I18nProvider><PersonalSettings {...input}/></I18nProvider></MemoryRouter>)

    expect(await screen.findByRole('heading', { name: 'Personal API keys' })).toBeVisible()
    expect(screen.getByRole('heading', { name: '1 API key' })).toBeVisible()
    expect(screen.getByRole('button', { name: 'New API key' })).toBeVisible()
    expect(screen.queryByRole('button', { name: 'Rotate' })).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    const menu = screen.getByRole('dialog', { name: 'API key menu' })
    expect(within(menu).getAllByRole('option').map(button => button.textContent)).toEqual(['Edit API key', 'Revoke API key'])
    expect(within(menu).getAllByRole('option').every(option => option.getAttribute('aria-selected') === 'false')).toBe(true)
    await user.click(within(menu).getByRole('option', { name: 'Edit API key' }))
    expect(input.onEditAPIKey).toHaveBeenCalledWith(expect.objectContaining({ id: 'key-existing' }))
  })

  it('uses the compact two-item menu on an existing API-key detail page', async () => {
    const user = userEvent.setup()
    const input = props('account-security')
    const key = { id: 'key-detail', name: 'Detail key', scopes: null, teamIds: null, creatorId: viewer.id, prefix: 'flow_api_hidden', createdAt: '2026-09-01T00:00:00.000Z' }
    input.data = { ...input.data, apiKeys: [key] } as never
    input.apiKeyMode = 'detail'
    input.apiKeyId = key.id
    input.onEditAPIKey = vi.fn()
    render(<MemoryRouter><I18nProvider><PersonalSettings {...input}/></I18nProvider></MemoryRouter>)

    expect(screen.getByRole('heading', { name: 'Detail key' })).toBeVisible()
    expect(screen.queryByText(/flow_api_hidden/)).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Rotate' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Edit' })).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    const menu = screen.getByRole('dialog', { name: 'API key menu' })
    expect(within(menu).getAllByRole('option').map(option => option.textContent)).toEqual(['Edit API key', 'Revoke API key'])
    await user.click(within(menu).getByRole('option', { name: 'Edit API key' }))
    expect(input.onEditAPIKey).toHaveBeenCalledWith(expect.objectContaining({ id: 'key-detail' }))
  })

  it.each(['apiKeyMode', 'signingKeyMode'] as const)('leaves a handled Escape to the top dialog in %s', async mode => {
    const input = props('account-security')
    input[mode] = 'new'
    api.fetchCommitSigningKey.mockResolvedValue(null)
    render(<MemoryRouter><I18nProvider><PersonalSettings {...input}/></I18nProvider></MemoryRouter>)
    await screen.findByRole('textbox', { name: 'Key name' })
    const escape = new KeyboardEvent('keydown', { key: 'Escape', cancelable: true })
    escape.preventDefault()
    window.dispatchEvent(escape)
    expect(input.onNavigate).not.toHaveBeenCalled()
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    expect(input.onNavigate).toHaveBeenCalledWith('account-security')
  })

  it('completes the API key creation flow with scoped team access', async () => {
    const user = userEvent.setup()
    const input = props('account-security')
    input.apiKeyMode = 'new'
    render(<MemoryRouter><I18nProvider><PersonalSettings {...input}/></I18nProvider></MemoryRouter>)
    expect(screen.getByRole('heading', { name: 'Create API key' })).toBeVisible()

    await user.click(screen.getByRole('button', { name: 'Create' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('Key name is required')

    await user.type(screen.getByRole('textbox', { name: 'Key name' }), 'CI integration')
    await user.click(screen.getByRole('radio', { name: 'Only select permissions…' }))
    await user.click(screen.getAllByRole('checkbox', { name: /Read/ })[0])
    await user.click(screen.getByRole('radio', { name: 'Only select teams…' }))
    const teams = screen.getByRole('combobox', { name: 'Select teams…' })
    await user.click(teams)
    await user.click(await screen.findByRole('option', { name: 'Test team' }))
    await user.click(screen.getByRole('button', { name: 'Create' }))

    await waitFor(() => expect(api.createAPIKey).toHaveBeenCalledWith(expect.objectContaining({
      name: 'CI integration', scopes: ['read'], teamIds: ['team-1'], teamRestriction: 'selected',
    })))
    expect(await screen.findByRole('heading', { name: 'API key created' })).toBeVisible()
    expect(screen.getByRole('textbox', { name: 'API key' })).toHaveValue('flow_test_secret')
    expect(screen.getByRole('button', { name: 'Done' })).toBeVisible()
  })

  it('keeps full-access keys unrestricted and hands the one-time secret to the detail route', async () => {
    const user = userEvent.setup()
    const input = props('account-security')
    const onOpenAPIKey = vi.fn()
    input.onOpenAPIKey = onOpenAPIKey
    api.createAPIKey.mockResolvedValue({
      key: { id: 'key-full', name: 'Full access', scopes: null, teamIds: null },
      secret: 'flow_full_secret',
    })
    input.apiKeyMode = 'new'
    render(<MemoryRouter><I18nProvider><PersonalSettings {...input}/></I18nProvider></MemoryRouter>)
    await user.type(screen.getByRole('textbox', { name: 'Key name' }), 'Full access')
    await user.click(screen.getByRole('button', { name: 'Create' }))
    await waitFor(() => expect(api.createAPIKey).toHaveBeenCalledWith(expect.objectContaining({
      name: 'Full access', scopes: undefined, teamIds: [], teamRestriction: 'all',
    })))
    expect(onOpenAPIKey).toHaveBeenCalledWith(expect.objectContaining({ id: 'key-full' }))
    expect(sessionStorage.getItem('flow.api-key-secret:key-full')).toBeNull()
  })

  describe('one-time API key secret hand-off', () => {
    const created = { id: 'key-full', name: 'Full access', scopes: null, teamIds: null, creatorId: viewer.id, prefix: 'flow_api_hidden', createdAt: '2026-09-01T00:00:00.000Z' }
    async function createWithoutOpeningDetail() {
      const user = userEvent.setup()
      const input = props('account-security')
      input.onOpenAPIKey = vi.fn()
      api.createAPIKey.mockResolvedValue({ key: created, secret: 'flow_full_secret' })
      input.apiKeyMode = 'new'
      const view = render(<MemoryRouter><I18nProvider><PersonalSettings {...input}/></I18nProvider></MemoryRouter>)
      await user.type(screen.getByRole('textbox', { name: 'Key name' }), 'Full access')
      await user.click(screen.getByRole('button', { name: 'Create' }))
      await waitFor(() => expect(input.onOpenAPIKey).toHaveBeenCalled())
      return { view, input }
    }
    function detailProps() {
      const input = props('account-security')
      input.data = { ...input.data, apiKeys: [created] } as never
      input.apiKeyMode = 'detail'
      input.apiKeyId = created.id
      return input
    }

    it('drops an unopened secret when the settings view unmounts', async () => {
      const { view } = await createWithoutOpeningDetail()
      view.unmount()
      render(<MemoryRouter><I18nProvider><PersonalSettings {...detailProps()}/></I18nProvider></MemoryRouter>)
      expect(screen.queryByText('flow_full_secret')).not.toBeInTheDocument()
    })

    it('drops an unopened secret on logout or account switch', async () => {
      await createWithoutOpeningDetail()
      clearSessionCaches()
      render(<MemoryRouter><I18nProvider><PersonalSettings {...detailProps()}/></I18nProvider></MemoryRouter>)
      expect(screen.queryByText('flow_full_secret')).not.toBeInTheDocument()
    })

    it('still shows the secret once to the detail page opened right after creation', async () => {
      const { view, input } = await createWithoutOpeningDetail()
      view.rerender(<MemoryRouter><I18nProvider><PersonalSettings {...{ ...detailProps(), onOpenAPIKey: input.onOpenAPIKey }}/></I18nProvider></MemoryRouter>)
      expect(await screen.findByText('flow_full_secret')).toBeVisible()
    })
  })

  it('edits API-key permissions and team policy through the dedicated form', async () => {
    const user = userEvent.setup()
    const input = props('account-security')
    const key = { id: 'key-edit', name: 'Scoped key', scopes: ['read'], teamIds: [], teamRestriction: 'all', creatorId: viewer.id, prefix: 'flow_api_test', createdAt: '2026-09-01T00:00:00.000Z' }
    input.data = { ...input.data, apiKeys: [key] } as never
    const onOpenAPIKey = vi.fn()
    input.onOpenAPIKey = onOpenAPIKey
    input.apiKeyId = key.id
    input.apiKeyMode = 'edit'
    render(<MemoryRouter><I18nProvider><PersonalSettings {...input}/></I18nProvider></MemoryRouter>)
    const name = screen.getByRole('textbox', { name: 'Key name' })
    await user.clear(name)
    await user.type(name, 'Renamed key')
    await user.click(screen.getByRole('radio', { name: 'Full access' }))
    await user.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(api.updateAPIKey).toHaveBeenCalledWith('key-edit', expect.objectContaining({
      name: 'Renamed key', scopes: null, teamIds: null, teamRestriction: 'all',
    })))
    expect(onOpenAPIKey).toHaveBeenCalledWith(expect.objectContaining({ id: 'key-1' }))
  })

  it('uses a dedicated signing-key route and uploads the key form', async () => {
    const user = userEvent.setup()
    const input = props('account-security')
    input.signingKeyMode = 'new'
    api.fetchCommitSigningKey.mockResolvedValue(null)
    render(<MemoryRouter><I18nProvider><PersonalSettings {...input}/></I18nProvider></MemoryRouter>)

    expect(await screen.findByRole('heading', { name: 'Add commit signing key' })).toBeVisible()
    const name = screen.getByRole('textbox', { name: 'Key name' })
    const privateKey = screen.getByRole('textbox', { name: 'Private key' })
    expect(screen.getByRole('button', { name: 'Upload key' })).toBeDisabled()
    await user.type(name, 'Laptop key')
    await user.type(privateKey, '-----BEGIN OPENSSH PRIVATE KEY-----\\nmock\\n-----END OPENSSH PRIVATE KEY-----')
    await user.click(screen.getByRole('button', { name: 'Upload key' }))

    await waitFor(() => expect(api.addCommitSigningKey).toHaveBeenCalledWith({
      name: 'Laptop key',
      privateKey: '-----BEGIN OPENSSH PRIVATE KEY-----\\nmock\\n-----END OPENSSH PRIVATE KEY-----',
    }))
    expect(input.onReload).toHaveBeenCalled()
    expect(input.onNavigate).toHaveBeenCalledWith('account-security')
  })

  it('asks to upload a signing key again when coding sessions cannot use it', async () => {
    const user = userEvent.setup()
    const input = props('account-security')
    const onCreateSigningKey = vi.fn()
    input.onCreateSigningKey = onCreateSigningKey
    api.fetchCommitSigningKey.mockResolvedValue({ name: 'Old key', type: 'ssh', fingerprint: 'SHA256:old', addedAt: '2026-01-01T00:00:00.000Z', needsReupload: true })
    render(<MemoryRouter><I18nProvider><PersonalSettings {...input}/></I18nProvider></MemoryRouter>)

    expect(await screen.findByText('Upload this key again so coding sessions can sign your commits')).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Upload again' }))
    expect(onCreateSigningKey).toHaveBeenCalledOnce()
    expect(screen.getByRole('button', { name: 'Remove' })).toBeVisible()
  })

  it('shows no re-upload notice for a usable signing key', async () => {
    const input = props('account-security')
    api.fetchCommitSigningKey.mockResolvedValue({ name: 'Laptop key', type: 'ssh', fingerprint: 'SHA256:ok', addedAt: '2026-01-01T00:00:00.000Z' })
    render(<MemoryRouter><I18nProvider><PersonalSettings {...input}/></I18nProvider></MemoryRouter>)

    expect(await screen.findByText('Laptop key')).toBeVisible()
    expect(screen.queryByText('Upload this key again so coding sessions can sign your commits')).toBeNull()
    expect(screen.queryByRole('button', { name: 'Upload again' })).toBeNull()
  })

  it('shows the profile the server confirms after mounting from cached data', () => {
    const input = props('profile')
    const view = render(<I18nProvider><PersonalSettings {...input}/></I18nProvider>)
    expect(screen.getByRole('textbox', { name: 'Full name' })).toHaveValue(input.data.viewer.displayName)
    view.rerender(<I18nProvider><PersonalSettings {...input} data={{ ...input.data, viewer: { ...input.data.viewer, displayName: 'Renamed Elsewhere' } }}/></I18nProvider>)
    expect(screen.getByRole('textbox', { name: 'Full name' })).toHaveValue('Renamed Elsewhere')
    expect(screen.queryByRole('button', { name: 'Update' })).not.toBeInTheDocument()
  })
})

it('keeps unsaved changes on canceled navigation', async () => {
  const confirm = vi.spyOn(navigationDialogs, 'confirmAction').mockResolvedValue(false)
  try {
    const input = props('profile')
    render(<EditorShell data={input.data}><Link to="/other">Leave editor</Link><PersonalSettings {...input}/></EditorShell>)
    const field = screen.getByRole('textbox', { name: 'Full name' })
    fireEvent.change(field, { target: { value: 'Example' } })
    await userEvent.click(screen.getByText('Leave editor'))
    expect(confirm).toHaveBeenCalledOnce()
    expect(field).toHaveValue('Example')
  } finally { confirm.mockRestore() }
})
