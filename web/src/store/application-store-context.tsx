import { useIssueReadGeneration } from '@/hooks/use-issue-read-generation'
import { useMemo, useState, type ReactNode } from 'react'
import type { AccountBootstrap, AuthSession, BootstrapData } from '@/types/flow'
import { ApplicationStoreContext, EntityStoreContext, WorkflowContext, type ApplicationStoreValue } from './application-store-contexts'
import { createWorkspaceStore, type WorkspaceStore } from './workspace-store'

export type WorkspaceStoreProviderProps = {
  data: BootstrapData | null
  session: AuthSession | null
  account: AccountBootstrap | null
  children: ReactNode
  /** Optional prebuilt store (tests). Defaults to createWorkspaceStore(data). */
  store?: WorkspaceStore
}

export function WorkspaceStoreProvider({
  data,
  session,
  account,
  children,
  store: storeProp,
}: WorkspaceStoreProviderProps) {
  const [cached, setCached] = useState(() => ({ data, store: storeProp ?? createWorkspaceStore(data) }))
  let entityStore = storeProp ?? cached.store
  if (cached.data !== data || storeProp && cached.store !== storeProp) {
    entityStore = storeProp ?? createWorkspaceStore(data, cached.store)
    setCached({ data, store: entityStore })
  }
  const applicationStore = useMemo<ApplicationStoreValue>(
    () => ({
      data,
      session,
      account,
      userSettings: data ? data.userSettings?.[data.viewer.id] : undefined,
      workspaceSettings: data?.workspaceSettings,
    }),
    [data, session, account],
  )

  const states = data?.states, teamSettings = data?.teamSettings
  const [generation] = useIssueReadGeneration(data?.workspace.urlKey ?? '', false)
  const authority = JSON.stringify([data?.viewer.id, data?.viewerRole, data?.workspace.id, data?.workspace.urlKey, data?.sync?.authzEpoch, generation])
  const workflow = useMemo(() => states ? { states, teamSettings, authority } : undefined, [states, teamSettings, authority])

  return (
    <ApplicationStoreContext.Provider value={applicationStore}>
      <EntityStoreContext.Provider value={entityStore}>
        <WorkflowContext.Provider value={workflow}>{children}</WorkflowContext.Provider>
      </EntityStoreContext.Provider>
    </ApplicationStoreContext.Provider>
  )
}
