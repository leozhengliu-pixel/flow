import { AuthPage } from './auth-page'
import { I18nProvider } from '@/i18n/i18n'
import { StrictMode } from 'react'
import { act, fireEvent, render, screen } from '@testing-library/react'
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

it('returns from a SAML start link to the linked document and thread', async () => {
  const target = documentPath('workspace', { slugId: 'plan' }) + '?history=1#comment-thread'
  const authenticated = vi.fn()
  vi.stubGlobal('fetch', async (url: string) => Response.json(url === '/api/auth/providers'
    ? { email: false, providers: [{ id: 'saml', name: 'Company', startUrl: '/api/auth/saml/start' }] }
    : { user: { id: 'reader' } }))
  const page = render(<MemoryRouter initialEntries={[target]}><I18nProvider>
    <AuthPage session={null} onAuthenticated={authenticated} onInvitationAccepted={vi.fn()}/>
  </I18nProvider></MemoryRouter>)
  const start = await screen.findByRole('link', { name: /Company/ })
  start.addEventListener('click', event => event.preventDefault())
  fireEvent.click(start)
  const url = new URL(start.getAttribute('href')!, location.origin)
  expect(url.pathname).toBe('/api/auth/saml/start')
  const key = url.searchParams.get('client_key')
  expect(key).toBeTruthy()
  page.unmount()
  await act(async () => {
    render(<MemoryRouter initialEntries={[withClientKey('/auth/oidc/callback', key!)]}>
      <AuthGoogleCallbackPage onAuthenticated={authenticated}/>
    </MemoryRouter>)
  })
  expect(authenticated).toHaveBeenCalledWith(expect.anything(), target)
  expect(parseAppRoute(new URL(authenticated.mock.calls[0][1], location.origin).pathname)).toMatchObject({ kind: 'document', documentSlugId: 'plan' })
})
