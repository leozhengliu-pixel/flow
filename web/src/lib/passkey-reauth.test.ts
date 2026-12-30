import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { beginPasskeyRegistration, deletePasskey, finishPasskeyRegistration, verifyMfaWithPasskey } from './api'
import { clearSessionCaches } from './session-cache-registry'

function json(payload: unknown, status = 200) {
  return new Response(JSON.stringify(payload), { status, headers: { 'Content-Type': 'application/json' } })
}

describe('changing a registered passkey', () => {
  const fetchMock = vi.fn()
  const get = vi.fn()

  beforeEach(() => {
    fetchMock.mockReset()
    get.mockReset()
    vi.stubGlobal('fetch', fetchMock)
    Object.defineProperty(navigator, 'credentials', { configurable: true, value: { get } })
  })
  afterEach(() => vi.unstubAllGlobals())

  it('verifies the passkey when the server asks for a recent verification, then retries once', async () => {
    const bytes = new Uint8Array([1, 2, 3]).buffer
    get.mockResolvedValue({ id: 'cred', type: 'public-key', rawId: bytes, response: { clientDataJSON: bytes, authenticatorData: bytes, signature: bytes, userHandle: null } })
    fetchMock
      .mockResolvedValueOnce(json({ error: 'Verify your passkey again', code: 'mfa_reauth_required' }, 403))
      .mockResolvedValueOnce(json({ challengeId: 'passkey_mfa_1', options: { publicKey: { challenge: 'AQID', allowCredentials: [{ id: 'AQID', type: 'public-key' }] } } }))
      .mockResolvedValueOnce(json({ verified: true }))
      .mockResolvedValueOnce(new Response(null, { status: 204 }))
    await deletePasskey('passkey-1')
    expect(fetchMock.mock.calls.map(([url, init]) => `${(init as RequestInit).method} ${url}`)).toEqual([
      'DELETE /api/account/passkeys/passkey-1',
      'POST /api/account/mfa/start',
      'POST /api/account/mfa/finish',
      'DELETE /api/account/passkeys/passkey-1',
    ])
    expect(get).toHaveBeenCalledTimes(1)
  })

  it.each(['registration start', 'registration finish', 'direct verification', 'workspace switch', 'before verification', 'before prompt', 'after verification', 'direct finish'])('cancels a passkey change on scope loss (%s)', async step => {
    const original = location.href
    history.replaceState(null, '', '/workspace/settings')
    const afterVerification = step === 'after verification' || step === 'direct finish'
    const bytes = new ArrayBuffer(2)
    get.mockImplementation(async () => {
      if (step === 'workspace switch') history.replaceState(null, '', '/other/inbox')
      else if (!afterVerification) clearSessionCaches()
      return { id: 'test', type: 'public-key', rawId: bytes, response: { clientDataJSON: bytes, authenticatorData: bytes, signature: bytes } }
    })
    const sent: string[] = []
    fetchMock.mockImplementation(async (url: string) => {
      sent.push(url)
      if (url.endsWith('/mfa/start')) {
        if (step === 'before prompt') clearSessionCaches()
        return json({ challengeId: 'test', options: { publicKey: { challenge: 'AQID' } } })
      }
      if (url.endsWith('/mfa/finish')) {
        if (afterVerification) clearSessionCaches()
        return json({ verified: true })
      }
      if (step === 'before verification') clearSessionCaches()
      if (sent.length === 1) return json({ code: 'mfa_reauth_required' }, 403)
      return json({})
    })
    try {
      const direct = step === 'direct verification' || step === 'direct finish'
      const finish = step === 'registration finish'
      const operation = direct ? verifyMfaWithPasskey() : finish
        ? finishPasskeyRegistration({ registrationId: 'test', credential: {} })
        : beginPasskeyRegistration()
      await expect(operation).rejects.toThrow()
      const expected = direct ? [] : ['/api/account/passkeys/register/' + (finish ? 'finish' : 'start')]
      if (step !== 'before verification') expected.push('/api/account/mfa/start')
      if (afterVerification) expected.push('/api/account/mfa/finish')
      expect(sent).toEqual(expected)
      expect(get).toHaveBeenCalledTimes(step === 'before verification' || step === 'before prompt' ? 0 : 1)
    } finally { history.replaceState(null, '', original) }
  })

  it('does not retry other refusals', async () => {
    fetchMock.mockResolvedValue(json({ error: 'Nope', code: 'something_else' }, 403))
    await expect(deletePasskey('passkey-1')).rejects.toMatchObject({ code: 'something_else' })
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })
})
