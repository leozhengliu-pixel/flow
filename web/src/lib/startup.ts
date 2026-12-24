import type { BootstrapProjection } from '@/lib/api'
import { ApiError, singleReadAttempt } from '@/lib/api-client'
import { logoutEpoch, markSignedOut } from '@/lib/api-startup'
import { onLocalStoreSessionEnd } from '@/lib/local-store-db'
import { readRememberedWorkspace } from '@/lib/navigation-cache'
import type { AccountBootstrap, AuthSession, BootstrapData } from '@/types/flow'


export interface BootstrapRequest {
  key: string
  promise: Promise<BootstrapData>
  controller: AbortController
  /** Started before account confirmed membership; a 403/404 is retried normally. */
  speculative?: boolean
  release: () => void
}

export interface StartupDeps {
  fetchSession: (init: RequestInit) => Promise<AuthSession>
  fetchAccount: (init: RequestInit) => Promise<AccountBootstrap>
  fetchBootstrap: (workspaceKey: string, projection: BootstrapProjection | undefined, signal: AbortSignal, quiet?: boolean) => Promise<BootstrapData>
}

export interface StartupInput {
  /** Workspace in the URL, or '' on the root route. */
  requestedWorkspaceKey: string
  isRoot: boolean
  routeKey?: string
  projection?: BootstrapProjection
  skipSpeculative?: boolean
}

export const bootstrapRequestKey = (viewerId: string, workspaceKey: string, projection?: string) => `${viewerId}:${workspaceKey}:${projection ?? 'full'}`

/** Wait before retry `attempt` (from 0) while the server is unreachable: 1 s, doubling, at most 15 s. */
export function startupRetryDelay(attempt: number): number {
  return Math.min(15_000, 1000 * 2 ** Math.max(0, attempt))
}

function bootstrapAttempt(controller: AbortController, start: (signal: AbortSignal) => Promise<BootstrapData>) {
  const { signal } = controller
  const timeout = setTimeout(() => controller.abort(), 30_000)
  const release = () => clearTimeout(timeout)
  const promise = new Promise<BootstrapData>((resolve, reject) => {
    const abort = () => reject(signal.reason)
    signal.addEventListener('abort', abort, { once: true })
    singleReadAttempt(signal, () => start(signal)).then(resolve, reject).finally(() => signal.removeEventListener('abort', abort))
  }).finally(release)
  return { promise, release }
}

export function createBootstrapRequest(key: string, start: (signal: AbortSignal) => Promise<BootstrapData>, speculative = false): BootstrapRequest {
  const controller = new AbortController()
  return { key, controller, speculative, ...bootstrapAttempt(controller, start) }
}

export function readStartupIdentity(deps: Pick<StartupDeps, 'fetchSession' | 'fetchAccount'>) {
  const { signal } = new AbortController()
  return singleReadAttempt(signal, () => Promise.all([deps.fetchSession({ signal }), deps.fetchAccount({ signal })]))
}

/**
 * Session and account load together. When the viewer has opened this workspace
 * on this device before, its bootstrap starts alongside them and is only kept
 * once account confirms the same viewer is still a member.
 */
export function startStartup(deps: StartupDeps, input: StartupInput) {
  const epoch = logoutEpoch
  const remembered = readRememberedWorkspace()
  const workspaceKey = input.isRoot ? remembered?.workspaceKey : input.requestedWorkspaceKey === remembered?.workspaceKey ? remembered.workspaceKey : undefined
  const projection = input.isRoot ? undefined : input.projection
  let speculative: BootstrapRequest | undefined
  if (remembered && workspaceKey && !input.skipSpeculative) {
    speculative = createBootstrapRequest(
      bootstrapRequestKey(remembered.viewerId, workspaceKey, projection),
      signal => deps.fetchBootstrap(workspaceKey, projection, signal, true),
      true,
    )
    speculative.promise.catch(() => {})
  }
  const discard = () => { speculative?.controller.abort(); speculative?.release() }
  const ready = readStartupIdentity(deps).then(([session, account]) => {
    if (speculative && (account.viewer.id !== remembered?.viewerId || !account.workspaces.some(item => item.workspace.urlKey === workspaceKey))) {
      discard()
      speculative = undefined
    }
    return { session, account }
  }, error => { discard(); throw error })
  return { speculative, ready, epoch }
}

let early: { input: StartupInput; startup: ReturnType<typeof startStartup>; stop: () => void } | undefined

/** Starts the session, account and remembered-workspace requests before the first render. */
export function beginStartup(deps: StartupDeps, input: StartupInput) {
  early?.stop()
  early = { input, startup: startStartup(deps, input), stop: onLocalStoreSessionEnd(markSignedOut) }
  void early.startup.ready.catch(() => undefined)
  return early.startup
}

export function releaseEarlyStartup() {
  early?.stop()
  early = undefined
}

/** The startup begun before the first render when it was begun for the same page; otherwise a new one. */
export function takeStartup(deps: StartupDeps, input: StartupInput) {
  const begun = early
  releaseEarlyStartup()
  if (begun && begun.input.requestedWorkspaceKey === input.requestedWorkspaceKey && begun.input.isRoot === input.isRoot && begun.input.routeKey === input.routeKey && begun.input.projection === input.projection && begun.input.skipSpeculative === input.skipSpeculative) return begun.startup
  if (begun) {
    begun.startup.speculative?.controller.abort()
    begun.startup.speculative?.release()
    begun.startup.ready.catch(() => undefined)
  }
  return startStartup(deps, input)
}

/** Reuse a speculative request's answer, repeating it as a normal request if it was refused. */
export function settleBootstrapRequest(request: BootstrapRequest, retry: (signal: AbortSignal) => Promise<BootstrapData>): Promise<BootstrapData> {
  if (!request.speculative) return request.promise
  request.speculative = false
  request.promise = request.promise.catch(error => {
    if (!(error instanceof ApiError && [403, 404].includes(error.status))) throw error
    const attempt = bootstrapAttempt(request.controller, retry)
    request.release = attempt.release
    return attempt.promise
  })
  return request.promise
}
