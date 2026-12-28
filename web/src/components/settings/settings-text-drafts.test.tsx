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
