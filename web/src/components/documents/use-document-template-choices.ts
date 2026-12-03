import { useEffect, useState } from 'react'

import { DOCUMENT_TEMPLATES_CHANGED_EVENT, listDocumentTemplateChoices } from '@/lib/document-templates-api'

/**
 * The ids of the templates the server says the viewer can start a document in `teamId` from. `undefined` while the answer is
 * pending and when the server has no such list (or fails): the picker then offers the workspace's templates as it knows them.
 */
export function useDocumentTemplateChoices(teamId: string | undefined, enabled: boolean) {
  const [answer, setAnswer] = useState<{ teamId: string; ids: Set<string> }>()
  const [version, setVersion] = useState(0)
  useEffect(() => {
    if (!enabled) return
    const onChange = () => setVersion(value => value + 1)
    window.addEventListener(DOCUMENT_TEMPLATES_CHANGED_EVENT, onChange)
    return () => window.removeEventListener(DOCUMENT_TEMPLATES_CHANGED_EVENT, onChange)
  }, [enabled])
  useEffect(() => {
    if (!enabled) return
    const controller = new AbortController()
    listDocumentTemplateChoices(teamId, controller.signal)
      .then(choices => { if (!controller.signal.aborted) setAnswer({ teamId: teamId ?? '', ids: new Set(choices.map(choice => choice.id)) }) })
      .catch(() => { if (!controller.signal.aborted) setAnswer(undefined) })
    return () => controller.abort()
  }, [enabled, teamId, version])
  return answer && answer.teamId === (teamId ?? '') ? answer.ids : undefined
}
