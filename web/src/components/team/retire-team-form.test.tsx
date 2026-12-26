import { LOCALE_STORAGE_KEY } from '@/i18n/locale'
import { loadChineseDictionary } from '@/i18n/translate'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, makeIssue, started, viewer } from '@/test/fixtures'

import { RetireTeamForm } from './retire-team-form'

describe('RetireTeamForm', () => {
  it('requires move or cancel for open issues and shows progress controls', async () => {
    const user = userEvent.setup()
    const team = { id: 'team-1', key: 'TST', name: 'Test team', color: '#5e6ad2' }
    const data = makeBootstrap({
      teams: [
        team,
        { id: 'team-2', key: 'OTH', name: 'Other', color: '#222' },
      ],
      teamMembers: [
        { teamId: 'team-1', userId: viewer.id, role: 'owner', joinedAt: '' },
        { teamId: 'team-2', userId: viewer.id, role: 'member', joinedAt: '' },
      ],
      issues: [makeIssue({ state: started })],
      states: [
        started,
        { id: 'state-canceled', name: 'Canceled', color: '#999', type: 'canceled', position: 3 },
      ],
    })
    render(
      <I18nProvider>
        <RetireTeamForm
          open
          onOpenChange={vi.fn()}
          data={data}
          team={team}
          onReload={vi.fn()}
        />
      </I18nProvider>,
    )
    expect(screen.getByRole('heading', { name: 'Retire team' })).toBeInTheDocument()
    expect(screen.getByText('Move to team')).toBeInTheDocument()
    expect(screen.getByText('Cancel issues')).toBeInTheDocument()
    await user.click(screen.getByRole('radio', { name: 'Cancel issues' }))
    expect(screen.getByText(/will be canceled/i)).toBeInTheDocument()
  })
})

it('translates the issue retry button directly in the retirement form', async () => {
  await loadChineseDictionary()
  localStorage.setItem(LOCALE_STORAGE_KEY, 'zh-CN')
  document.body.setAttribute('data-i18n-ignore', '')
  const read = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(Response.json({ error: 'busy' }, { status: 403 }))
    .mockResolvedValueOnce(Response.json({ items: [], hasMore: false }))
  try {
    const data = makeBootstrap({ issueCollectionPaged: true, issues: [], teamMembers: [] })
    render(<I18nProvider><RetireTeamForm open onOpenChange={vi.fn()} data={data} team={data.teams[0]} onReload={vi.fn()}/></I18nProvider>)
    await screen.findByRole('alert')
    await userEvent.click(screen.getByRole('button', { name: '重试' }))
    expect(read).toHaveBeenCalledTimes(2)
    expect(screen.queryByRole('alert')).toBeNull()
  } finally {
    read.mockRestore()
    document.body.removeAttribute('data-i18n-ignore')
    localStorage.removeItem(LOCALE_STORAGE_KEY)
  }
})

it.each(['Move to team', 'Cancel issues'])('keeps all retirement batches in the team workspace for %s', async option => {
  const user = userEvent.setup()
  const team = { id: 'team-1', key: 'TST', name: 'Test team', color: '#5e6ad2' }
  const data = makeBootstrap({
    teamMembers: [], teams: [team, { ...team, id: 'team-2', key: 'OTH' }],
    issues: Array.from({ length: 26 }, (_, index) => makeIssue({ id: 'i' + index, state: started })),
    states: [started, { id: 'cancel', name: 'Canceled', color: '#999', type: 'canceled', position: 3 }],
  })
  const original = location.href
  const batches: (string | null)[] = []
  history.replaceState(null, '', '/workspace/settings')
  const send = vi.spyOn(globalThis, 'fetch').mockImplementation(async (url, init) => {
    if (String(url).endsWith('/batch')) {
      batches.push(new Headers(init?.headers).get('X-Workspace-Key'))
      history.replaceState(null, '', '/other/settings')
      return Response.json([])
    }
    return Response.json(team)
  })
  try {
    render(<I18nProvider><RetireTeamForm open onOpenChange={vi.fn()} data={data} team={team} onReload={vi.fn()}/></I18nProvider>)
    await user.click(screen.getByRole('radio', { name: option }))
    await user.click(screen.getByRole('button', { name: 'Retire team' }))
    expect(batches).toEqual(['workspace', 'workspace'])
  } finally {
    send.mockRestore()
    history.replaceState(null, '', original)
  }
})
