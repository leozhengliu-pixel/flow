import type { AccountBootstrap, AuthSession } from '@/types/flow'
import { announceSessionChange } from './local-store-db'
import { request } from './api-client'
import { rememberChatPlatform } from './chat-platform-cache'

export function fetchAccountBootstrap(init?: RequestInit): Promise<AccountBootstrap> {
  return request<AccountBootstrap>('/api/account/bootstrap', init).then(rememberChatPlatform)
}

export let signedOut = false
let logoutEpoch = 0

export function markSignedOut() {
  logoutEpoch++
  signedOut = true
}

export async function confirmAuthSession(pending: Promise<AuthSession>) {
  const epoch = logoutEpoch
  const session = await pending
  if (session?.user?.id && epoch === logoutEpoch) {
    signedOut = false
    announceSessionChange(session.user.id)
  }
  return session
}

// A single sign-on return can load a workspace directly.
export function fetchAuthSession(): Promise<AuthSession> {
  return confirmAuthSession(readAuthSession())
}

export function readAuthSession(init?: RequestInit): Promise<AuthSession> {
  return request('/api/auth/session', init)
}
