import type { SnapshotWriteAuthorityCheck } from '@/lib/snapshot-write-gate'
import type { AccountBootstrap } from '@/types/flow'

/** The cached workspace view whose writes are held: who it was cached for, and which workspace it shows. */
export type HeldWorkspaceView = { viewerId: string; workspaceId: string; workspaceKey: string }

/**
 * A fresh account answer from the server confirms write authority for a held cached view when the signed-in viewer
 * is the viewer the view was cached for, and that viewer is still an active member of the very workspace the view
 * shows (same id, not only the same URL key, which a deleted workspace can pass on to another one).
 */
export function accountConfirmsWriteAuthority(account: AccountBootstrap, view: HeldWorkspaceView): boolean {
  return Boolean(view.viewerId && view.workspaceId) && account.viewer?.id === view.viewerId &&
    account.workspaces.some(item => item.workspace.urlKey === view.workspaceKey && item.workspace.id === view.workspaceId)
}

/**
 * Confirms held writes from the account endpoint (signed-in viewer and active memberships, read from the server for
 * this check) instead of the full workspace bootstrap. The view must still be the same when the answer arrives.
 */
export function createSnapshotWriteAuthorityCheck(deps: {
  heldView: () => HeldWorkspaceView | undefined
  fetchAccount: () => Promise<AccountBootstrap>
}): SnapshotWriteAuthorityCheck {
  return async workspaceKey => {
    const before = deps.heldView()
    // The held view is not on screen yet (or changed while the account was read): that is no refusal, so the
    // check fails as unanswered and is asked again while writes wait. Only the account answer itself refuses.
    if (!before || before.workspaceKey !== workspaceKey) throw new Error('The held workspace view is not settled')
    const account = await deps.fetchAccount()
    const after = deps.heldView()
    if (!after || after.viewerId !== before.viewerId || after.workspaceId !== before.workspaceId || after.workspaceKey !== before.workspaceKey) throw new Error('The held workspace view changed')
    return accountConfirmsWriteAuthority(account, before)
  }
}
