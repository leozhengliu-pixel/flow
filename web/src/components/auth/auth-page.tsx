import { useEffect, useMemo, useState, type FormEvent } from 'react'
import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { ArrowLeft, Check, Eye, EyeOff, Mail } from 'lucide-react'
import { useLocation, useNavigate } from 'react-router-dom'

import {
  acceptInvitation,
  fetchInvitationPreview,
  fetchAuthProviders,
  forgotPassword,
  loginAccount,
  registerAccount,
  resendVerification,
  resetPassword,
  verifyEmail,
} from '@/lib/api'
import type { AuthProviderConfig } from '@/lib/api'
import type { AuthSession, InvitationPreview } from '@/types/flow'
import { LanguageSelect } from '@/i18n/i18n'
import { createGoogleLoginState, withClientKey } from '@/lib/google-login-state'
import { workspaceInitials } from '@/lib/workspace-initials'
import { workspaceAvatarColor } from '@/lib/avatar-color'

import './auth-page.css'
import { FlowLogo } from '@/components/ui/flow-logo'
import { GridLoader } from '@/components/ui/grid-loader'

type Props = {
  session: AuthSession | null
  onAuthenticated: (session: AuthSession, returnTo?: string) => void
  onInvitationAccepted: (membership: Awaited<ReturnType<typeof acceptInvitation>>) => void
}

const AUTH_MODES = new Set(['login', 'signup', 'verify-email', 'forgot-password', 'reset-password', 'invite'])

export function AuthPage({ session, onAuthenticated, onInvitationAccepted }: Props) {
  const location = useLocation()
  const navigate = useNavigate()
  const params = useMemo(() => new URLSearchParams(location.search), [location.search])
  const route = location.pathname.split('/').filter(Boolean)
  const requestedMode = route[0] || 'login'
  const mode = AUTH_MODES.has(requestedMode) ? requestedMode : 'login'
  const inviteToken = mode === 'invite' ? route[1] ?? '' : ''
  const returnTo = requestedMode !== mode ? `${location.pathname}${location.search}${location.hash}` : params.get('returnTo') || undefined
  const authLink = (path: string) => returnTo ? `${path}${path.includes('?') ? '&' : '?'}returnTo=${encodeURIComponent(returnTo)}` : path
  const invitationToken = returnTo?.match(/^\/invite\/([A-Za-z0-9_-]+)$/)?.[1]
  const [email, setEmail] = useState(params.get('email') ?? '')
  const [name, setName] = useState('')
  const [password, setPassword] = useState('')
  const [showPassword, setShowPassword] = useState(false)
  const [pending, setPending] = useState(Boolean(inviteToken))
  const [error, setError] = useState('')
  const [message, setMessage] = useState('')
  const [devToken, setDevToken] = useState('')
  const [invitation, setInvitation] = useState<InvitationPreview | null>(null)
  const [providers,setProviders]=useState<AuthProviderConfig>({email:true,providers:[]})

  useEffect(()=>{fetchAuthProviders().then(setProviders).catch(()=>undefined)},[])

  useResetOnChange([inviteToken], () => { if (inviteToken) setPending(true) })
  useEffect(() => {
    if (!inviteToken) return
    fetchInvitationPreview(inviteToken)
      .then(setInvitation)
      .catch(error => setError(error instanceof Error ? error.message : 'This invitation is no longer valid.'))
      .finally(() => setPending(false))
  }, [inviteToken])

  const run = async (action: () => Promise<void>) => {
    setPending(true)
    setError('')
    try { await action() }
    catch (error) { setError(error instanceof Error ? error.message : 'Something went wrong.') }
    finally { setPending(false) }
  }

  const submit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const form = new FormData(event.currentTarget)
    const submittedName = String(form.get('name') ?? name).trim()
    const submittedEmail = String(form.get('email') ?? email).trim()
    const submittedPassword = String(form.get('password') ?? password)
    setName(submittedName)
    setEmail(submittedEmail)
    setPassword(submittedPassword)
    if (mode === 'login') void run(async () => {
      const authenticated = await loginAccount(submittedEmail, submittedPassword)
      onAuthenticated(authenticated, returnTo)
    })
    if (mode === 'signup') void run(async () => {
      const result = await registerAccount({ invitationToken, name: submittedName, email: submittedEmail, password: submittedPassword })
      const next = new URLSearchParams({ email: submittedEmail, ...(returnTo ? { returnTo } : {}) })
      if (result.verificationToken) next.set('token', result.verificationToken)
      navigate(`/verify-email?${next}`)
    })
    if (mode === 'forgot-password') void run(async () => {
      const result = await forgotPassword(submittedEmail)
      setMessage('Check your email for a password reset link.')
      setDevToken(result.resetToken ?? '')
    })
    if (mode === 'reset-password') void run(async () => {
      const token = params.get('token') ?? ''
      await resetPassword(token, submittedPassword)
      setMessage('Your password has been updated.')
    })
  }

  if (mode === 'invite') {
    return <AuthShell>
      <div className="auth-invite-mark" style={invitation ? { background: workspaceAvatarColor(invitation.workspace) } : undefined}>{invitation ? workspaceInitials(invitation.workspace.name) : 'L'}</div>
      <h1>{invitation ? `Join ${invitation.workspace.name}` : 'Workspace invitation'}</h1>
      {pending && !invitation ? <GridLoader className="auth-spinner"/> : invitation && <>
        <p><strong>{invitation.email}</strong> was invited as {invitation.role === 'guest' ? 'a guest' : invitation.role === 'admin' ? 'an admin' : 'a member'}.</p>
        {session ? <button className="auth-primary" disabled={pending || session.user.email.toLowerCase() !== invitation.email.toLowerCase()} onClick={() => void run(async () => {
          onInvitationAccepted(await acceptInvitation(inviteToken))
        })}>{pending ? <GridLoader className="auth-spinner"/> : 'Join workspace'}</button> : <div className="auth-invite-actions">
          <button className="auth-primary" onClick={() => navigate(`/signup?email=${encodeURIComponent(invitation.email)}&returnTo=${encodeURIComponent(location.pathname)}`)}>Create account</button>
          <button className="auth-secondary" onClick={() => navigate(`/login?email=${encodeURIComponent(invitation.email)}&returnTo=${encodeURIComponent(location.pathname)}`)}>Sign in</button>
        </div>}
        {session && session.user.email.toLowerCase() !== invitation.email.toLowerCase() && <div className="auth-error" role="alert">Sign in as {invitation.email} to accept this invitation.</div>}
      </>}
      {error && <div className="auth-error" role="alert">{error}</div>}
    </AuthShell>
  }

  if (mode === 'verify-email') {
    const token = params.get('token') ?? ''
    return <AuthShell>
      <div className="auth-mail-icon"><Mail/></div>
      <h1>Verify your email</h1>
      <p>We sent a verification link to <strong>{params.get('email')}</strong>.</p>
      {token && !message && <button className="auth-primary" disabled={pending} onClick={() => void run(async () => { await verifyEmail(token); setMessage('Email verified. You can now sign in.') })}>{pending ? <GridLoader className="auth-spinner"/> : 'Verify email'}</button>}
      {message && <div className="auth-success" role="status"><Check/>{message}</div>}
      <button className="auth-text-button" onClick={() => navigate(`/login?email=${encodeURIComponent(params.get('email') ?? '')}${returnTo ? `&returnTo=${encodeURIComponent(returnTo)}` : ''}`)}>Continue to login</button>
      <button className="auth-text-button" disabled={pending} onClick={() => void run(async () => {
        const result = await resendVerification(params.get('email') ?? '', invitationToken)
        if (result.verificationToken) {
          const next = new URLSearchParams(params)
          next.set('token', result.verificationToken)
          navigate(`/verify-email?${next}`)
        } else setMessage('A new verification email has been sent.')
      })}>Resend verification email</button>
      {error && <div className="auth-error" role="alert">{error}</div>}
    </AuthShell>
  }

  const isSignup = mode === 'signup'
  const isForgot = mode === 'forgot-password'
  const isReset = mode === 'reset-password'
  return <AuthShell>
    {(isForgot || isReset) && <button className="auth-back" onClick={() => navigate(authLink('/login'))}><ArrowLeft/>Back</button>}
    <h1>{isSignup ? 'Create your account' : isForgot ? 'Reset your password' : isReset ? 'Choose a new password' : 'Log in to Flow'}</h1>
    {!isReset&&!isForgot&&providers.providers.map(provider=><a className="auth-google auth-provider" href={provider.startUrl} key={provider.id} onClick={(event) => {
      if (provider.id === 'saml') {
        if (returnTo) event.currentTarget.href = withClientKey(provider.startUrl, createGoogleLoginState({ returnTo }).key)
        return
      }
      event.preventDefault()
      const state = createGoogleLoginState({ returnTo })
      window.location.assign(withClientKey(provider.startUrl, state.key))
    }}><span>{provider.id==='google'?'G':provider.id==='saml'?'S':'O'}</span>Continue with <b>{provider.name}</b></a>)}
    {!isReset && !isForgot && providers.email&&providers.providers.length>0&&<div className="auth-divider"><span>or</span></div>}
    {providers.email&&!(isReset&&message)&&<form onSubmit={submit}>
      {isSignup && <label>Full name<input name="name" autoFocus autoComplete="name" value={name} onChange={event => setName(event.target.value)} placeholder="Your name" required/></label>}
      {!isReset && <label>Email address<input name="email" autoFocus={!isSignup} type="email" autoComplete="email" value={email} onChange={event => setEmail(event.target.value)} placeholder="name@company.com" required/></label>}
      {!isForgot && <label>Password<div className="auth-password"><input name="password" autoFocus={isReset} type={showPassword ? 'text' : 'password'} autoComplete={isSignup ? 'new-password' : 'current-password'} value={password} onChange={event => setPassword(event.target.value)} placeholder={isSignup || isReset ? 'At least 8 characters' : 'Enter your password'} minLength={8} required/><button type="button" aria-label={showPassword ? 'Hide password' : 'Show password'} onClick={() => setShowPassword(value => !value)}>{showPassword ? <EyeOff/> : <Eye/>}</button></div></label>}
      {!isSignup && !isForgot && !isReset && <button type="button" className="auth-forgot" onClick={() => navigate(authLink(`/forgot-password?email=${encodeURIComponent(email)}`))}>Forgot password?</button>}
      <button className="auth-primary" disabled={pending}>{pending ? <GridLoader className="auth-spinner"/> : isSignup ? 'Create account' : isForgot ? 'Send reset link' : isReset ? 'Update password' : 'Continue'}</button>
    </form>}
    {message && <div className="auth-success" role="status"><Check/>{message}</div>}
    {isReset&&message&&<button className="auth-primary auth-continue" onClick={()=>navigate(authLink('/login'))}>Continue to login</button>}
    {devToken && <button className="auth-dev-link" onClick={() => navigate(authLink(`/reset-password?token=${encodeURIComponent(devToken)}`))}>Open development reset link</button>}
    {error && <div className="auth-error" role="alert">{error}</div>}
    {providers.email&&!isForgot && !isReset && <p className="auth-switch">{isSignup ? 'Already have an account?' : 'New to Flow?'} <button onClick={() => navigate(authLink(isSignup ? '/login' : '/signup'))}>{isSignup ? 'Log in' : 'Create an account'}</button></p>}
  </AuthShell>
}

function AuthShell({ children }: { children: React.ReactNode }) {
  return <main className="auth-page"><LanguageSelect className="auth-language"/><div className="auth-brand"><FlowLogo className="auth-brand-mark"/>Flow</div><section className="auth-panel">{children}</section><footer><a href="https://flow.app/privacy" rel="noreferrer" target="_blank">Privacy</a><span>·</span><a href="https://flow.app/terms" rel="noreferrer" target="_blank">Terms</a></footer></main>
}

