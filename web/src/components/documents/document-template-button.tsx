/**
 * The "Template" button at the right of the title row of a document whose body is empty. It exists only while there are
 * templates to start from, opens a plain list (no search field) grouped by workspace and team, and applies the picked
 * template to this document: title, icon and body.
 */
import { LayoutTemplate } from 'lucide-react'
import { useMemo } from 'react'

import { PropertyMenu } from '@/components/property/property-menu'
import { useI18n } from '@/i18n/i18n'
import type { FlowDocument } from '@/types/flow'
import { applyTemplateToDocument, isEmptyDocumentBody, type DocumentActionContext } from './document-actions'
import { documentTemplateOptions } from './document-template-options'
import { useDocumentTemplateChoices } from './use-document-template-choices'
import './document-template-button.css'

export interface DocumentTemplateButtonProps {
  ctx: DocumentActionContext
  document: FlowDocument
  /** The body as the editor holds it now: typing hides the button at once. */
  hasTypedContent?: boolean
}

export function DocumentTemplateButton({ ctx, document, hasTypedContent = false }: DocumentTemplateButtonProps) {
  const { t } = useI18n()
  const eligible = !hasTypedContent && isEmptyDocumentBody(document)
  // The server's picker list says which of the templates the viewer knows they may use here; without it, all of them.
  const allowed = useDocumentTemplateChoices(document.teamIds[0], eligible)
  const { options, byId } = useMemo(() => {
    const all = documentTemplateOptions(ctx, document)
    return allowed ? { options: all.options.filter(option => allowed.has(option.id)), byId: all.byId } : all
  }, [allowed, ctx, document])
  if (!eligible || !options.length) return null
  return <PropertyMenu
    label="Template"
    ariaLabel={t('Template')}
    options={options}
    selectedId=""
    hideSearch
    trigger={<><LayoutTemplate aria-hidden="true" size={14}/><span>{t('Template')}</span></>}
    triggerClassName="document-template-button"
    triggerRole="button"
    closeOnSelect
    highlightOnOpen={false}
    onChange={id => { const template = byId.get(id); if (template) return applyTemplateToDocument(ctx, document, template).then(() => undefined) }}
  />
}
