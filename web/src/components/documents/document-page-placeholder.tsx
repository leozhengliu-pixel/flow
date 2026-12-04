import { SidebarLeftIcon } from '@/components/ui/view-action-icons'
import { useI18n } from '@/i18n/i18n'
import type { BootstrapData } from '@/types/flow'
import { DocumentBreadcrumb, type DocumentBreadcrumbRecord, type DocumentOrigin } from './document-breadcrumb'
import { DocumentGlyph } from './document-icon'
import './document-page.css'

export function DocumentEditorPlaceholder({ showStatus = true }: { showStatus?: boolean }) {
  const { t } = useI18n()
  return <div className="issue-description-root document-editor">
    <div className="description-editor document-editor-placeholder">{showStatus && <p role="status">{t('Loading document')}</p>}</div>
  </div>
}

export function DocumentPagePlaceholder({ data, document, origin, onOpenSidebar, onBack, onDocumentsClick, onProjectClick }: {
  data: BootstrapData
  document: DocumentBreadcrumbRecord
  origin?: DocumentOrigin
  onOpenSidebar: () => void
  onBack: () => void
  onDocumentsClick?: () => void
  onProjectClick?: () => void
}) {
  const { t } = useI18n()
  return <main className="main-panel document-page" aria-busy="true">
    <header className="document-header">
      <div className="document-header-row"><div className="document-header-context">
        <button aria-label={t('Open sidebar')} className="document-mobile-menu" data-sidebar-trigger onClick={onOpenSidebar} type="button"><SidebarLeftIcon/></button>
        <div className="document-header-title-group"><DocumentBreadcrumb data={data} document={document} origin={origin} onBack={onBack} onDocumentsClick={onDocumentsClick} onProjectClick={onProjectClick}/></div>
      </div></div>
    </header>
    <article className="document-canvas">
      <div className="document-icon-row"><span className={`document-icon${document.icon ? '' : ' is-empty'}`}><DocumentGlyph document={document}/></span></div>
      <div className="document-title-editor"><input aria-label={t('Document title')} className="document-title" placeholder={t('New document')} readOnly value={document.title}/></div>
      <DocumentEditorPlaceholder showStatus={false}/>
    </article>
  </main>
}
