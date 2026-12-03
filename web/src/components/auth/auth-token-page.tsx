import { useEffect, useMemo, useRef } from 'react'
import { useLocation, useNavigate } from 'react-router-dom'

import { tokenAuthLogin } from '@/lib/api'
import type { AuthSession } from '@/types/flow'

import './auth-page.css'
import { FlowLogo } from '@/components/ui/flow-logo'
import { GridLoader } from '@/components/ui/grid-loader'

type Props = {
  onAuthenticated: (session: AuthSession, returnTo?: string) => void
}

/**
 * LS-0083 AuthToken — email + authToken login / forceReauth path for magic-link and SSO bounce.
 * Also covers thin LS-0077 desktop email handoff via /auth/email.
 */
export function AuthTokenPage({ onAuthenticated }: Props) {
  const location = useLocation()
  const navigate = useNavigate()
  const params = useMemo(() => new URLSearchParams(location.search), [location.search])
  const login = useRef<{ params: URLSearchParams; service: string; result: Promise<AuthSession> } | undefined>(undefined)
  const message = 'Signing in…'

  const service =
    location.pathname.startsWith('/auth/saml') || location.pathname.startsWith('/auth/web-saml')
      ? 'saml'
      : 'email'

  useEffect(() => {
    const email = params.get('email') ?? ''
    const token = params.get('token') ?? params.get('authToken') ?? ''
    const forceReauth =
      params.get('forceReauth') === '1' ||
      params.get('forceReauth') === 'true' ||
      params.has('force_reauth')
    const inviteLink = params.get('inviteLink') ?? params.get('invite') ?? undefined
    const isMobileAppLogin =
      params.get('isMobileAppLogin') === '1' ||
      params.get('mobile') === '1' ||
      Boolean(params.get('mobileRedirectUri'))

    if (!email || !token) {
      navigate('/auth/error', {
        replace: true,
        state: { error: 'Invalid auth token parameters' },
      })
      return
    }

    // Effect replay must keep listening to the same single-use token exchange.
    if (login.current?.params !== params || login.current.service !== service) {
      login.current = { params, service, result: tokenAuthLogin({ email, authToken: token, service, inviteLink, forceReauth }) }
    }
    const { result } = login.current
    let cancelled = false
    void (async () => {
      try {
        const session = await result
        if (cancelled) return
        if (isMobileAppLogin) {
          const redirectUri = params.get('mobileRedirectUri') ?? params.get('redirectUri') ?? ''
          const search = redirectUri ? `?redirectUri=${encodeURIComponent(redirectUri)}` : ''
          onAuthenticated(session, `/mobile-auth${search}`)
          return
        }
        onAuthenticated(session, '/')
      } catch (error) {
        if (cancelled) return
        navigate('/auth/error', {
          replace: true,
          state: {
            error: error instanceof Error ? error.message : 'Something went wrong, please try again.',
          },
        })
      }
    })()

    return () => {
      cancelled = true
    }
  }, [navigate, onAuthenticated, params, service])

  return (
    <main className="auth-page">
      <div className="auth-brand">
        <FlowLogo className="auth-brand-mark" />
        Flow
      </div>
      <section className="auth-panel">
        <GridLoader className="auth-spinner" />
        <h1>{message}</h1>
        <p>Completing your sign-in link…</p>
      </section>
    </main>
  )
}

export default AuthTokenPage
