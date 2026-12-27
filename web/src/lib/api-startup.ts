import { migrateLocalDrafts } from './composer-drafts'
import type { AccountBootstrap, AuthSession } from '@/types/flow'
import { announceSessionChange } from './local-store-db'
import { ApiError, request } from './api-client'
import { rememberChatPlatform } from './chat-platform-cache'

export function fetchAccountBootstrap(init?: RequestInit): Promise<AccountBootstrap> {
  return request<AccountBootstrap>('/api/account/bootstrap', init).catch(error => {
    if (!(error instanceof ApiError) || error.status !== 404) throw error
    // A former workspace key can be absent from the current catalog.
    const headers = new Headers(init?.headers)
    headers.set('X-Workspace-Key', '')
    return request<AccountBootstrap>('/api/account/bootstrap', { ...init, headers })
  }).then(rememberChatPlatform)
}

export let signedOut = false
export let logoutEpoch = 0

export function markSignedOut() {
  logoutEpoch++
  signedOut = true
}

export function acceptAuthSession(session: AuthSession) {
  signedOut = false
  announceSessionChange(session.user.id)
  if (session.user.id && (!session.expiresAt || Date.parse(session.expiresAt) > Date.now())) migrateLocalDrafts(session.user.id)
}

export async function confirmAuthSession(pending: Promise<AuthSession>) {
  const epoch = logoutEpoch
  const session = await pending
  if (session?.user?.id && epoch === logoutEpoch) acceptAuthSession(session)
  return session
}

// A single sign-on return can load a workspace directly.
export function fetchAuthSession(): Promise<AuthSession> {
  return confirmAuthSession(readAuthSession())
}

export function readAuthSession(init?: RequestInit): Promise<AuthSession> {
  return request('/api/auth/session', init)
}
