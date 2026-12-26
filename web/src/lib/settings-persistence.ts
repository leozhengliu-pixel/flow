import { sessionWrite } from './api-client'
import { allSaved, registerSessionEditor } from './session-cache-registry'
import { updateUserSettings, type UserSettingsPatch } from './api'
import type { UserSettings } from '@/types/flow'

const pending = new Map<string, Promise<UserSettings>>()
registerSessionEditor(() => allSaved(pending.values()), () => pending.clear(), undefined, () => pending.size > 0)

// The queue belongs to the workspace/user, not the Settings component, so
// navigating away cannot cancel edits or send them to a different workspace.
export function persistUserSettings(workspaceKey: string, userId: string, patch: UserSettingsPatch): Promise<UserSettings> {
  const key = `${workspaceKey}:${userId}`
  const previous = pending.get(key)
  const write = sessionWrite(() => updateUserSettings(patch, workspaceKey))
  const result = previous ? previous.then(write, write) : write()
  pending.set(key,result)
  void result.then(() => {if(pending.get(key) === result) pending.delete(key)},() => {if(pending.get(key) === result) pending.delete(key)})
  return result
}
