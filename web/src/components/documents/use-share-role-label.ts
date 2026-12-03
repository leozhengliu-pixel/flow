import { useI18n } from '@/i18n/i18n'
import type { DocumentShareRole } from '@/lib/document-access-api'

const EN: Record<DocumentShareRole, string> = { editor: 'Edit', commenter: 'Comment', viewer: 'View' }
// "View" is already the noun 视图 elsewhere; as a role it reads 查看.
const ZH: Record<DocumentShareRole, string> = { editor: '编辑', commenter: '评论', viewer: '查看' }

/** The name of a share role in the current language: Edit, Comment and View. */
export function useShareRoleLabel() {
  const { locale } = useI18n()
  return (role: DocumentShareRole) => (locale.toLowerCase().startsWith('zh') ? ZH : EN)[role]
}
