import type { AccountBootstrap, AuthSession } from '@/types/flow'
import { announceSessionChange } from './local-store-db'
import { request } from './api-client'
import { rememberChatPlatform } from './chat-platform-cache'

export function fetchAccountBootstrap(init?: RequestInit): Promise<AccountBootstrap> {
  return request<AccountBootstrap>('/api/account/bootstrap', init).then(rememberChatPlatform)
}

export function confirmAuthSession(session: AuthSession) {
  if (session?.user?.id) announceSessionChange(session.user.id)
  return session
}

// A single sign-on return can load a workspace directly.
export function fetchAuthSession(): Promise<AuthSession> {
  return readAuthSession().then(confirmAuthSession)
}

export function readAuthSession(init?: RequestInit): Promise<AuthSession> {
  return request('/api/auth/session', init)
}
