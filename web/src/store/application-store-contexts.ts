import type { WorkflowData } from '@/lib/team-workflow'
import { createContext } from 'react'
import type { AccountBootstrap, AuthSession, BootstrapData, UserSettings, WorkspaceSettings } from '@/types/flow'
import type { WorkspaceStore } from './workspace-store'

/**
 * Dual contexts mirroring the reference app ApplicationStoreContext (LS-0063):
 * - EntityStoreContext → useWorkspaceStore / useStore (synced entity root)
 * - ApplicationStoreContext → useApplicationStore (bootstrap / session / UI prefs shell)
 */
export type ApplicationStoreValue = {
  data: BootstrapData | null
  session: AuthSession | null
  account: AccountBootstrap | null
  userSettings: UserSettings | undefined
  workspaceSettings: WorkspaceSettings | undefined
}

export const EntityStoreContext = createContext<WorkspaceStore | null>(null)
export const ApplicationStoreContext = createContext<ApplicationStoreValue | null>(null)

/** @deprecated Alias kept for the reference app naming parity (LS-0063). Prefer EntityStoreContext. */
export const WorkspaceStoreContext = EntityStoreContext
export const WorkflowContext = createContext<(WorkflowData & { scope: string }) | undefined>(undefined)
export const StatusHistoryContext = createContext<{ authority: string; controller: AbortController } | undefined>(undefined)
