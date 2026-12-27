import { act, fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { AuthPage } from './auth-page'

afterEach(() => { vi.unstubAllGlobals() })

it('keeps the invitation through signup, verification resend and login', async () => {
  const authenticated = vi.fn()
  const requests: string[] = []
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/providers') return Response.json({ email: true, providers: [] })
    if (url === '/api/auth/register' || url === '/api/auth/resend-verification') {
      requests.push(JSON.parse(String(init.body)).invitationToken)
      return Response.json({ verificationToken: 'verify' })
    }
    return Response.json({ user: { id: 'reader' } })
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={['/signup?email=reader@example.test&returnTo=%2Finvite%2Fmail']}>
      <I18nProvider><AuthPage session={null} onAuthenticated={authenticated} onInvitationAccepted={vi.fn()}/></I18nProvider>
    </MemoryRouter>)
  })
  const click = async (name: string) => act(async () => { fireEvent.click(screen.getByRole('button', { name })) })
  fireEvent.change(screen.getByLabelText('Full name'), { target: { value: 'Reader' } })
  fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'test-password' } })
  await click('Create account')
  await click('Resend verification email')
  expect(requests).toEqual(['mail', 'mail'])
  await click('Verify email')
  await click('Continue to login')
  await click('Continue')
  expect(authenticated).toHaveBeenCalledWith(expect.anything(), '/invite/mail')
})
