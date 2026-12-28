import * as Tooltip from '@radix-ui/react-tooltip'
import { Building2, Copy } from 'lucide-react'
import { useContext, type ReactElement } from 'react'
import { useI18n } from '@/i18n/i18n'
import { EntityStoreContext } from '@/store/application-store-contexts'
import type { IssueLabel, LabelResourceType } from '@/types/flow'

export interface LabelHoverPreviewData {
  name: string
  color: string
  description?: string
  issueCount?: number
  scope?: string
  resourceType?: LabelResourceType
}

type LabelDirectory = readonly Pick<IssueLabel, 'id' | 'issueCount' | 'description'>[]
type LabelPreviewProps =
  | { label: LabelHoverPreviewData; directory?: undefined }
  | { label: LabelHoverPreviewData & { id: string }; directory: LabelDirectory | (() => LabelDirectory) }

export function LabelHoverPreview(props: LabelPreviewProps & { children: ReactElement; side?:'top'|'right'|'bottom'|'left'; align?:'start'|'center'|'end' }) {
  const { children, side = 'left', align = 'start' } = props
  return <Tooltip.Provider delayDuration={450} skipDelayDuration={400}>
    <Tooltip.Root>
      <Tooltip.Trigger asChild>{children}</Tooltip.Trigger>
      <Tooltip.Portal>
        <Tooltip.Content data-flow-motion="tooltip" className="label-hover-preview" side={side} align={align} sideOffset={5} collisionPadding={8}>
          <LabelHoverPreviewContent {...props}/>
        </Tooltip.Content>
      </Tooltip.Portal>
    </Tooltip.Root>
  </Tooltip.Provider>
}

export function LabelHoverPreviewContent({ label, directory }: LabelPreviewProps) {
  const { t } = useI18n()
  // Only mounted previews look up embedded labels. Standalone pickers use their own directory.
  const store = useContext(EntityStoreContext)
  const current = directory
    ? (store ? store.entities.label.get(label.id) : (typeof directory === 'function' ? directory() : directory).find(item => item.id === label.id))
    : label
  const issueCount = current?.issueCount
  // A label missing from the directory keeps the text saved with the issue.
  const description = (current ?? label).description
  const resource = label.resourceType === 'project' ? 'project' : label.resourceType === 'initiative' ? 'initiative' : 'issue'
  const unverifiedZero = directory && resource === 'issue' && issueCount === 0 && (!store?.data || store.data.issueCollectionPaged)
  const issueCountLabel = issueCount === undefined || unverifiedZero ? undefined : t(`${issueCount} labeled ${resource}${issueCount === 1 ? '' : 's'}`)
  return <div className="label-hover-preview-inner">
            <div className="label-hover-preview-summary">
              <div className="label-hover-preview-title"><i style={{ backgroundColor: label.color }}/><strong data-i18n-ignore>{label.name}</strong></div>
              <span data-i18n-ignore={description ? true : undefined}>{description || 'No description'}</span>
            </div>
            <div className="label-hover-preview-footer">
              <span>{issueCountLabel && <><Copy size={12}/>{issueCountLabel}</>}</span>
              <span><Building2 size={12}/>{label.scope || 'Workspace'}</span>
            </div>
          </div>
}
