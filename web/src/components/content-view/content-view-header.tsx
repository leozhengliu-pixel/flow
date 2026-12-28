import type { HTMLAttributes, ReactNode } from 'react'
import { cn } from '@/lib/utils'
import styles from './content-view.module.css'
import { PlusIcon, SidebarLeftIcon } from '@/components/ui/view-action-icons'
import { useOptionalTranslate } from '@/i18n/i18n'

export interface ContentViewHeaderProps extends HTMLAttributes<HTMLElement> {
  children: ReactNode
  compact?: boolean
  /** Carry the horizontal insets on one inner row (desktop) instead of on the header; direct-child selectors then target the row's children. */
  insetRow?: boolean
  onOpenSidebar?: () => void
  sidebarLabel?: string
  onCreateIssue?: () => void
}

/** Header bar host used by ContentView pages (44px the reference app list header). */
export function ContentViewHeader({
  children,
  className,
  compact = false,
  insetRow = false,
  onOpenSidebar,
  sidebarLabel = 'Open sidebar',
  onCreateIssue,
  ...rest
}: ContentViewHeaderProps) {
  const t = useOptionalTranslate()
  return (
    <header
      className={cn(styles.header, className)}
      data-content-view-header=""
      data-compact={compact || undefined}
      data-inset-row={insetRow || undefined}
      {...rest}
    >
      {onOpenSidebar ? (
        <button
          type="button"
          className={styles.mobileSidebarButton}
          aria-label={sidebarLabel}
          data-sidebar-trigger
          onClick={onOpenSidebar}
        >
          <SidebarLeftIcon width={14} height={14} aria-hidden="true" />
        </button>
      ) : null}
      {insetRow ? <div className={styles.headerRow} data-header-row="">{children}</div> : children}
      {onCreateIssue && <button className="phone-create-issue" data-header-new-issue type="button" aria-label={t('New issue')} title={t('New issue')} onClick={onCreateIssue}><PlusIcon width={14} height={14}/></button>}
    </header>
  )
}
