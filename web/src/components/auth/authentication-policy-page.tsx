import {useState} from 'react'
import {ShieldCheck} from 'lucide-react'
import {useI18n} from '@/i18n/i18n'
import {beginPasskeyRegistration,finishPasskeyRegistration,logoutAccount,verifyMfaWithPasskey} from '@/lib/api'
import {toast} from '@/lib/toast'
import {ApiError,captureWriteScope,currentWriteSession} from '@/lib/api-client'
import {toCredentialCreationOptions,serializeCreationCredential} from '@/lib/webauthn'

export function AuthenticationPolicyPage({code}:{code:string}) {
  const {t}=useI18n()
  const [busy,setBusy]=useState(false)
  const [error,setError]=useState('')
  const [enroll,setEnroll]=useState(false)
  const verify=async()=>{
    const isCurrent=captureWriteScope()
    const session=currentWriteSession()
    setBusy(true);setError('')
    try {
      if(enroll) {
        const start=await beginPasskeyRegistration()
        if(!isCurrent())return
        const credential=await navigator.credentials.create({publicKey:toCredentialCreationOptions(start.options)}) as PublicKeyCredential|null
        if(!isCurrent())return
        if(!credential)throw new Error(t('Passkey registration was canceled'))
        await finishPasskeyRegistration({registrationId:start.registrationId,name:'Two-factor passkey',credential:serializeCreationCredential(credential,credential.response as AuthenticatorAttestationResponse)})
        if(!session.aborted)setEnroll(false)
        if(!isCurrent())return
      }
      await verifyMfaWithPasskey(t('Verification was canceled'))
      if(isCurrent())location.reload()
    } catch(reason) {
      if(!isCurrent())return
      if(reason instanceof ApiError&&reason.code==='mfa_enrollment_required') {setEnroll(true);setError(t('Register a passkey, then verify it to access this workspace'))}
      else setError(reason instanceof Error?reason.message:t('Could not verify authentication'))
    } finally {setBusy(false)}
  }
  const signOut=async()=>{
    try { if(await logoutAccount()!==false) location.assign('/login') }
    catch { toast.error(t('Could not log out')) }
  }
  return <main className="auth-page"><div className="auth-brand">Flow</div><div className="auth-form"><ShieldCheck size={24}/><h1>{t(code==='mfa_required'?'Verify your identity':'Authentication method required')}</h1><p>{t(code==='mfa_required'?'This workspace requires a second authentication factor.':'Sign in using a method allowed by your workspace administrator.')}</p>{error&&<p role="alert">{error}</p>}{code==='mfa_required'&&<button type="button" disabled={busy} onClick={()=>void verify()}>{t(enroll?'Register passkey':'Verify with passkey')}</button>}<button type="button" disabled={busy} onClick={signOut}>{t('Sign in with another method')}</button></div></main>
}
