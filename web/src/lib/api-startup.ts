import type { AccountBootstrap, AuthSession } from '@/types/flow'
import { request } from './api-client'
import { rememberChatPlatform } from './chat-platform-cache'

export function fetchAccountBootstrap(init?: RequestInit): Promise<AccountBootstrap> {
  return request<AccountBootstrap>('/api/account/bootstrap', init).then(rememberChatPlatform)
}

export function fetchAuthSession(init?: RequestInit): Promise<AuthSession> {
  return request('/api/auth/session', init)
}
