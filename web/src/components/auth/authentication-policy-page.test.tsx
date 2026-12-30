import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { ApiError } from '@/lib/api-client'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { AuthenticationPolicyPage } from './authentication-policy-page'

const api = vi.hoisted(() => ({
  beginPasskeyRegistration: vi.fn(), finishPasskeyRegistration: vi.fn(), verifyMfaWithPasskey: vi.fn(),
}))
vi.mock('@/lib/api', () => api)

it.each(['prompt', 'registration', 'workspace switch'])('checks required enrollment after %s', async step => {
  const original = location.href
  history.replaceState(null, '', '/workspace/settings')
  vi.clearAllMocks()
  api.verifyMfaWithPasskey.mockRejectedValue(new ApiError('Register', 403, 'mfa_enrollment_required'))
  api.beginPasskeyRegistration.mockResolvedValue({ registrationId: 'test', options: { challenge: 'AQ', user: { id: 'Ag' } } })
  api.finishPasskeyRegistration.mockImplementation(async () => {
    if (step === 'workspace switch') history.replaceState(null, '', '/other/inbox')
    else clearSessionCaches()
  })
  const create = vi.fn(async () => {
    if (step === 'prompt') clearSessionCaches()
    return { id: 'test', type: 'public-key', rawId: new ArrayBuffer(1), response: { clientDataJSON: new ArrayBuffer(1), attestationObject: new ArrayBuffer(1) } }
  })
  const previous = Object.getOwnPropertyDescriptor(navigator, 'credentials')
  Object.defineProperty(navigator, 'credentials', { configurable: true, value: { create } })
  try {
    const user = userEvent.setup()
    render(<I18nProvider><AuthenticationPolicyPage code="mfa_required"/></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Verify with passkey' }))
    await user.click(await screen.findByRole('button', { name: 'Register passkey' }))
    expect(create).toHaveBeenCalledOnce()
    expect(api.finishPasskeyRegistration).toHaveBeenCalledTimes(step === 'prompt' ? 0 : 1)
    expect(api.verifyMfaWithPasskey).toHaveBeenCalledOnce()
    if (step === 'workspace switch') expect(screen.getByRole('button', { name: 'Verify with passkey' })).toBeEnabled()
  } finally {
    history.replaceState(null, '', original)
    if (previous) Object.defineProperty(navigator, 'credentials', previous)
    else Reflect.deleteProperty(navigator, 'credentials')
  }
})

it.each(['sign-out', 'workspace switch'])('skips the policy reload after %s during verification', async change => {
  const loc = { ...location, pathname: '/workspace/settings', reload: vi.fn() }
  vi.stubGlobal('location', loc)
  try {
    api.verifyMfaWithPasskey.mockImplementationOnce(async () => {
      if (change === 'sign-out') clearSessionCaches()
      else loc.pathname = '/other/inbox'
    })
    render(<I18nProvider><AuthenticationPolicyPage code="mfa_required"/></I18nProvider>)
    await userEvent.click(screen.getByRole('button', { name: 'Verify with passkey' }))
    expect(loc.reload).not.toHaveBeenCalled()
  } finally { vi.unstubAllGlobals() }
})
