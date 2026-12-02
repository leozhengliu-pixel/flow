import { describe, expect, it, vi } from 'vitest'
import { accountConfirmsWriteAuthority, createSnapshotWriteAuthorityCheck, type HeldWorkspaceView } from './snapshot-write-authority'
import type { AccountBootstrap } from '@/types/flow'

const view: HeldWorkspaceView = { viewerId: 'u1', workspaceId: 'w1', workspaceKey: 'acme' }

function account(viewerId: string, workspaces: Array<{ id: string; urlKey: string }>): AccountBootstrap {
  return {
    viewer: { id: viewerId } as AccountBootstrap['viewer'],
    workspaces: workspaces.map(workspace => ({ workspace, role: 'Member', joinedAt: '', issueCount: 0 })) as unknown as AccountBootstrap['workspaces'],
    workspaceRegionSelectorEnabled: false,
    workspaceDefaultRegion: 'us',
  }
}

describe('write authority from the account answer', () => {
  it('confirms the same viewer with an active membership of the same workspace', () => {
    expect(accountConfirmsWriteAuthority(account('u1', [{ id: 'w0', urlKey: 'other' }, { id: 'w1', urlKey: 'acme' }]), view)).toBe(true)
  })

  it('refuses another signed-in viewer, a lost membership, or a URL key that now names another workspace', () => {
    expect(accountConfirmsWriteAuthority(account('u2', [{ id: 'w1', urlKey: 'acme' }]), view)).toBe(false)
    expect(accountConfirmsWriteAuthority(account('u1', [{ id: 'w0', urlKey: 'other' }]), view)).toBe(false)
    expect(accountConfirmsWriteAuthority(account('u1', [{ id: 'w9', urlKey: 'acme' }]), view)).toBe(false)
    expect(accountConfirmsWriteAuthority(account('u1', [{ id: 'w1', urlKey: 'acme' }]), { ...view, workspaceId: '' })).toBe(false)
  })

  it('asks the server only for the held workspace, and only keeps an answer for an unchanged view (else it asks again)', async () => {
    let current: HeldWorkspaceView | undefined = view
    let answer!: (value: AccountBootstrap) => void
    const fetchAccount = vi.fn(() => new Promise<AccountBootstrap>(resolve => { answer = resolve }))
    const check = createSnapshotWriteAuthorityCheck({ heldView: () => current, fetchAccount })

    // Not the held view: unanswered (asked again while writes wait), never a refusal.
    await expect(check('beta')).rejects.toThrow()
    expect(fetchAccount).not.toHaveBeenCalled()

    const confirmed = check('acme')
    answer(account('u1', [{ id: 'w1', urlKey: 'acme' }]))
    await expect(confirmed).resolves.toBe(true)

    // The cached view changed (another viewer signed in here) while the answer was on its way.
    const stale = check('acme')
    current = { ...view, viewerId: 'u2' }
    answer(account('u1', [{ id: 'w1', urlKey: 'acme' }]))
    await expect(stale).rejects.toThrow()

    current = undefined
    await expect(check('acme')).rejects.toThrow()
    expect(fetchAccount).toHaveBeenCalledTimes(2)
  })

  it('lets a failed account request fail the check', async () => {
    const check = createSnapshotWriteAuthorityCheck({ heldView: () => view, fetchAccount: async () => { throw new TypeError('offline') } })
    await expect(check('acme')).rejects.toBeInstanceOf(TypeError)
  })
})
