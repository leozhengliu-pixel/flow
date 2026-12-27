import { StrictMode } from 'react'
import { act, render } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import { documentPath, parseAppRoute } from '@/lib/app-routes'
import { clearGoogleLoginState, createGoogleLoginState, withClientKey } from '@/lib/google-login-state'
import { AuthGoogleCallbackPage } from './auth-google-callback-page'

afterEach(() => { vi.unstubAllGlobals(); clearGoogleLoginState() })

it('returns from provider sign-in to the linked document and thread', async () => {
  const target = documentPath('workspace', { slugId: 'plan' }) + '?history=1#comment-thread'
  const state = createGoogleLoginState({ returnTo: target })
  const callback = withClientKey('/auth/oidc/callback', state.key)
  const authenticated = vi.fn()
  vi.stubGlobal('fetch', async () => Response.json({ user: { id: 'reader' } }))
  await act(async () => {
    render(<StrictMode><MemoryRouter initialEntries={[callback]}>
      <AuthGoogleCallbackPage onAuthenticated={authenticated}/>
    </MemoryRouter></StrictMode>)
  })
  expect(authenticated).toHaveBeenCalledExactlyOnceWith(expect.anything(), target)
  const url = new URL(authenticated.mock.calls[0][1], location.origin)
  expect(parseAppRoute(url.pathname)).toMatchObject({ kind: 'document', documentSlugId: 'plan' })
})
