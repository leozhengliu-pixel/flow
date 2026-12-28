import { act, fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { beforeEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { updateUserSettings, updateWorkspacePreferences } from '@/lib/api'
import { makeBootstrap } from '@/test/fixtures'
import type { UserSettings } from '@/types/flow'
import { CodingToolsSettingsPage } from './coding-tools-settings-page'
import { WelcomeMessageSettingsPage } from './welcome-message-settings-page'

vi.mock('@/lib/api', async original => ({
  ...await original<typeof import('@/lib/api')>(), updateUserSettings: vi.fn(), updateWorkspacePreferences: vi.fn(),
}))
beforeEach(() => { vi.clearAllMocks(); localStorage.setItem('flow:locale', 'en-US') })

for (const [Page, save, label, body] of [
  [WelcomeMessageSettingsPage, updateWorkspacePreferences, 'Welcome message title', 'Welcome message content'],
  [CodingToolsSettingsPage, updateUserSettings, 'Custom link URL', 'Prompt template'],
] as const) {
  it.each(['sibling', 'own'])(`${body} keeps later typing through a delayed %s save`, async kind => {
    let finish!: () => void
    vi.mocked(save).mockReturnValueOnce(new Promise<void>(resolve => { finish = resolve }) as never)
    const data = makeBootstrap()
    const reload = vi.fn().mockResolvedValue(undefined)
    const page = (title: string, message: string, viewer = data.viewer) => {
      const current = {
        ...data, viewer,
        workspaceSettings: { ...data.workspaceSettings, welcomeMessageTitle: title, welcomeMessage: message },
        userSettings: { [viewer.id]: { enabledCodingTools: ['customUrl'], customDeepLinkUrlTemplate: title, codingPromptTemplate: message } as UserSettings },
      }
      return <I18nProvider><MemoryRouter><Page data={current} onBack={vi.fn()} onReload={reload}/></MemoryRouter></I18nProvider>
    }
    const { rerender } = render(page('', 'Original'))
    const first = screen.getByLabelText(label)
    const second = screen.getByLabelText(body)
    const sent = kind === 'sibling' ? first : second
    sent.focus()
    fireEvent.change(sent, { target: { value: 'https://example.test' } })
    second.focus()
    if (sent === second) { second.blur(); second.focus() }
    expect(save).toHaveBeenCalledTimes(1)
    fireEvent.change(second, { target: { value: 'Later text' } })
    await act(async () => finish())
    expect(reload).toHaveBeenCalledTimes(1)
    rerender(kind === 'sibling' ? page('https://example.test', 'Original') : page('', 'https://example.test'))
    expect(second).toHaveFocus()
    expect(second).toHaveValue('Later text')
    rerender(page('https://new.test', 'Later text'))
    expect(first).toHaveValue('https://new.test')
    rerender(page('', 'Teammate'))
    expect(second).toHaveValue('Teammate')
    fireEvent.change(first, { target: { value: 'Draft' } })
    rerender(page('', 'Another message'))
    expect(first).toHaveValue('Draft')
    rerender(page('', '', { ...data.viewer, id: 'another-viewer' }))
    expect(screen.getByLabelText(label)).toHaveValue('')
    expect(save).toHaveBeenCalledTimes(1)
  })
}

for (const [Page, save, label, key] of [
  [WelcomeMessageSettingsPage, updateWorkspacePreferences, 'Welcome message title', 'welcomeMessageTitle'],
  [WelcomeMessageSettingsPage, updateWorkspacePreferences, 'Welcome message content', 'welcomeMessage'],
  [CodingToolsSettingsPage, updateUserSettings, 'Custom link URL', 'customDeepLinkUrlTemplate'],
  [CodingToolsSettingsPage, updateUserSettings, 'Prompt template', 'codingPromptTemplate'],
] as const) {
  const mine = 'https://mine.test'
  const peer = 'https://peer.test'
  const data = makeBootstrap()
  const page = (value: string, workspace = data.workspace) => {
    const current = {
      ...data, workspace, workspaceSettings: { ...data.workspaceSettings, [key]: value },
      userSettings: { [data.viewer.id]: { ...data.userSettings?.[data.viewer.id], userId: data.viewer.id, enabledCodingTools: ['customUrl'], [key]: value } },
    }
    return <I18nProvider><MemoryRouter><Page data={current} onBack={vi.fn()} onReload={vi.fn()}/></MemoryRouter></I18nProvider>
  }
  const change = (input: HTMLElement, value: string) => {
    input.focus()
    fireEvent.change(input, { target: { value } })
  }
  it(`${label} sends refused text again only after another edit`, async () => {
    vi.mocked(save).mockRejectedValueOnce(new Error('Refused'))
    const { rerender } = render(page(''))
    const input = screen.getByLabelText(label)
    change(input, mine)
    await act(async () => input.blur())
    rerender(page(peer))
    expect(input).toHaveValue(mine)
    await act(async () => { input.focus(); input.blur() })
    expect(save).toHaveBeenCalledOnce()
    change(input, mine + '/edit')
    await act(async () => input.blur())
    expect(save).toHaveBeenCalledTimes(2)
  })
  it.each([true, false])(`${label} preserves a reversal, early blur %s`, async early => {
    let finish!: () => void
    vi.mocked(save).mockReturnValueOnce(new Promise<void>(resolve => { finish = resolve }) as never)
    const { rerender } = render(page(''))
    const input = screen.getByLabelText(label)
    change(input, mine)
    act(() => input.blur())
    change(input, '')
    if (early) act(() => input.blur())
    expect(save).toHaveBeenCalledOnce()
    await act(async () => finish())
    rerender(page(mine))
    expect(input).toHaveValue('')
    if (!early) await act(async () => input.blur())
    expect(vi.mocked(save).mock.calls.map(call => call[0])).toEqual([{ [key]: mine }, { [key]: '' }])
    rerender(page(''))
    rerender(page(peer))
    expect(input).toHaveValue(peer)
  })
  if (key === 'customDeepLinkUrlTemplate') it('follows another tab after a trimmed link save without resending', async () => {
    const { rerender } = render(page(''))
    const input = screen.getByLabelText(label)
    change(input, mine + ' ')
    await act(async () => input.blur())
    rerender(page(mine))
    rerender(page(peer))
    await act(async () => { input.focus(); input.blur() })
    expect(save).toHaveBeenCalledExactlyOnceWith({ customDeepLinkUrlTemplate: mine }, data.workspace.urlKey)
    expect(input).toHaveValue(peer)
  })
}
