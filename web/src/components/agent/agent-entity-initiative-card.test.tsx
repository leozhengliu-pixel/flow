import { act, render, screen } from '@testing-library/react'
import { useState } from 'react'
import { afterEach, expect, it, vi } from 'vitest'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { I18nProvider } from '@/i18n/i18n'
import * as api from '@/lib/api'
import { useEntityUpdatesLoader } from '@/lib/entity-updates'
import { makeBootstrap, project, viewer } from '@/test/fixtures'
import type { BootstrapData, Initiative, InitiativeUpdate } from '@/types/flow'
import { AgentEntityHover } from './agent-entity-hover'

afterEach(() => vi.restoreAllMocks())

it('keeps the focused initiative date during reconnect and shows the new date on refocus', async () => {
  const initiative = { ...project, id: 'initiative', status: 'active' } as unknown as Initiative
  const report: InitiativeUpdate = { id: 'report', initiativeId: initiative.id, user: viewer, health: 'onTrack',
    body: 'Shipped', createdAt: '2026-09-01T12:00:00Z', comments: [], attachments: [], reactions: {} }
  let finish!: (rows: InitiativeUpdate[]) => void
  const read = vi.spyOn(api, 'listInitiativeUpdates').mockResolvedValueOnce([report])
    .mockReturnValue(new Promise(resolve => { finish = resolve }))
  function Page() {
    const [data, setData] = useState<BootstrapData | null>(() => makeBootstrap({
      issueCollectionPaged: true, initiatives: [initiative], initiativeUpdates: { [initiative.id]: [report] },
    }))
    useEntityUpdatesLoader(data, setData)
    return <I18nProvider><AgentEntityHover data={data!} entity={{ kind: 'initiative', initiative }}>
      <button>Focus</button>
    </AgentEntityHover></I18nProvider>
  }
  render(<Page/>)
  const button = screen.getByText('Focus')
  const card = () => document.querySelector('[data-agent-entity-card="initiative"]')
  await act(async () => button.focus())
  expect(card()).toHaveTextContent('Sep 1')
  await act(async () => {
    window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', force: true, reconnect: true } }))
  })
  expect(card()).toHaveTextContent('Sep 1')
  await act(async () => finish([{ ...report, id: 'next', createdAt: '2026-09-02T12:00:00Z' }]))
  expect(card()).toHaveTextContent('Sep 2')
  act(() => button.blur())
  expect(card()).toBeNull()
  await act(async () => button.focus())
  expect(card()).toHaveTextContent('Sep 2')
  expect(read).toHaveBeenCalledTimes(2)
})
