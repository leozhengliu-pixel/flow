import { focusNextFrame } from '@/components/ui/focus-next-frame'
import * as Dialog from '@radix-ui/react-dialog'
import * as Popover from '@radix-ui/react-popover'
import { createPortal } from 'react-dom'
import { Command } from 'cmdk'
import { parseNaturalDateInput } from '@/lib/natural-date'
import { addMonths } from 'date-fns'
import {
  AlarmClock,
  Bell,
  Check,
  ChevronLeft,
  ChevronRight,
  Copy,
  FilePlus2,
  GitPullRequest,
  History,
  Link,
  Link2,
  RefreshCw,
  Repeat2,
  Search,
  Star,
  Trash2,
  UserRoundPlus,
  X,
} from 'lucide-react'
import { Fragment, createRef, useCallback, useEffect, useMemo, useRef, useState, type ReactNode, type RefObject } from 'react'
import { toast } from '@/lib/toast'

import { DueDateCommand } from '@/components/issue/due-date-picker'
import { cycleDueDateOptions } from '@/components/issue/due-date-utils'
import { FlowFavoriteFilledIcon, FlowFavoriteIcon, FlowOptionsIcon, FlowWorkIcon } from '@/components/issue/flow-header-icons'
import { CalendarIcon, TeamIcon } from '@/components/issue/issue-icons'
import { ReleasesIcon } from '@/components/releases/release-icons'
import { confirmAction } from '@/components/ui/action-dialog-service'
import { DateTimeControl } from '@/components/ui/date-time-control'
import './issue-options-select.css'
import './issue-options-menu.css'
import { IssueReleasePicker } from './issue-release-picker'
import { useI18n } from '@/i18n/i18n'
import { useCurrentTime, useCurrentTimeMs } from '@/hooks/use-current-time'
import { useDesktopLayout } from '@/hooks/use-desktop-layout'
import { issueDeleteConfirmation } from '@/lib/issue-delete-confirmation'
import { IssueActionGlyph } from './issue-action-glyphs'
import { FlowGlyph } from '@/components/ui/menu-glyphs'
import { CustomerRequestCreateDialog } from '@/components/customer/customer-request-create-dialog'
import { requestIssueCustomerRequest } from '@/components/customer/customer-request-events'
import { isMacPlatform } from '@/components/project-detail/project-detail-shortcuts'
import { RecurrenceDialog } from './recurrence-picker'
import { MentionBody } from '@/components/editor/mentions/mention-body'
import { configuredIssueBranch, copyIssueForWork } from '@/lib/issue-work-actions'
import { teamHierarchy } from '@/lib/team-hierarchy'
import { issueMoveTeams } from '@/lib/issue-team-move'
import { deleteRelation, refreshIssueSuggestions } from '@/lib/api'
import { issueRemovableLinks, issueEverythingMarkdown, issueMarkdown, type IssueRemovableLink } from './issue-options-model'
import { useIssuesById } from './use-issues-by-id'
import { PRESETS, presetApplies, reminderPresetDate } from '@/components/ui/reminder-presets'
import type { ActivityEvent, BootstrapData, Issue, IssueRelationType, IssueUpdateInput } from '@/types/flow'

export type RelatedIssueCreationKind = 'issue' | 'sub-issue' | 'parent' | 'blocked' | 'blocking' | 'copy'
export type IssueConversionKind = 'project' | 'template'

export interface IssueOptionsActions {
  makeCopy?: () => Promise<void>
  configureRecurring?: () => void
  addLink: (input: { url: string; title?: string }) => Promise<void>
  addCustomerRequest: (input: { customerId?: string; customerName?: string; body: string }) => Promise<void>
  addDocument: () => Promise<void>
  linkReview: (reviewId: string) => Promise<void>
  unlinkReview: (reviewId: string) => Promise<void>
  toggleRelease: (releaseId: string) => Promise<void>
  createRelated: (kind: RelatedIssueCreationKind, title: string) => Promise<void>
  convert: (kind: IssueConversionKind) => Promise<void>
  /** recurrence '' stops recurring (the due date stays); firstDue (YYYY-MM-DD) is sent as the issue's dueDate. */
  setRecurring: (recurrence: string, firstDue?: string) => Promise<void>
  toggleFavorite: () => Promise<void>
  remind: (remindAt: string) => Promise<void>
  runLoop: (prompt: string) => Promise<void>
  restoreDescription: (description: string, descriptionState?: string) => Promise<void>
}

interface IssueOptionsMenuProps {
  issue: Issue
  onUpdate: (input: IssueUpdateInput) => Promise<void>
  onDelete: () => Promise<void>
  onRelation: (type: IssueRelationType) => void
  onDeleteRelation?: (relationId: string) => Promise<void>
  trigger?: ReactNode
  issueUrl?: string
  data?: BootstrapData
  activities?: ActivityEvent[]
  actions?: IssueOptionsActions
  favorited?: boolean
  onFavoriteChange?: () => void
  onRemind?: () => void
  onShowDescriptionHistory?: () => void
  phoneWorkOptions?: (close: () => void) => ReactNode
}

type Submenu = 'team' | 'release' | 'create' | 'mark' | 'remove' | 'copy' | 'convert' | 'remind' | 'work'
type DialogName = 'link' | 'review' | 'related' | 'reminder' | 'loop' | 'history' | 'recurrence' | null

export { Option as IssueMenuOption }

export function IssueOptionsMenu({
  issue,
  onUpdate,
  onDelete,
  onRelation,
  onDeleteRelation,
  trigger,
  issueUrl,
  data,
  activities = [],
  actions,
  favorited = false,
  onFavoriteChange,
  onRemind,
  onShowDescriptionHistory,
  phoneWorkOptions,
}: IssueOptionsMenuProps) {
  const { t } = useI18n()
  const [open, setOpen] = useState(false)
  const [submenu, setSubmenu] = useState<Submenu | null>(null)
  const [datePickerOpen, setDatePickerOpen] = useState(false)
  const [dialog, setDialog] = useState<DialogName>(null)
  const [linkUrl, setLinkUrl] = useState('')
  const [linkTitle, setLinkTitle] = useState('')
  const [customerDialogOpen, setCustomerDialogOpen] = useState(false)
  const [reviewQuery, setReviewQuery] = useState('')
  const [relatedKind, setRelatedKind] = useState<RelatedIssueCreationKind>('issue')
  const [relatedTitle, setRelatedTitle] = useState('')
  const [customReminder, setCustomReminder] = useState('')
  const [loopPrompt, setLoopPrompt] = useState(issue.description ?? '')
  const [selectedHistoryId, setSelectedHistoryId] = useState('current')
  const [busy, setBusy] = useState(false)
  const [movingToTeam, setMovingToTeam] = useState<string | null>(null)
  const parentFilterRef = useRef<HTMLInputElement>(null)
  const parentMenuRef = useRef<HTMLDivElement>(null)
  const anchors = useMemo(() => Object.fromEntries(['team','due','release','create','mark','remove','copy','convert','remind','work'].map(key => [key, createRef<HTMLDivElement>()])) as Record<Submenu | 'due', RefObject<HTMLDivElement | null>>, [])
  const [focusNested, setFocusNested] = useState(false)
  const [highlight, setHighlight] = useState(false)
  const [rootQuery, setRootQuery] = useState('')
  const [mobile, setMobile] = useState(() => window.matchMedia?.('(max-width: 767px)').matches ?? false)
  useEffect(() => {
    const media = window.matchMedia?.('(max-width: 767px)')
    if (!media) return
    const update = () => setMobile(media.matches)
    media.addEventListener('change', update)
    return () => media.removeEventListener('change', update)
  }, [])
  // The phone panel lays its rows out top-down (the reference virtualises the list, so every row is
  // absolutely positioned); keep the offsets in sync as filtering removes and restores rows.
  useEffect(() => {
    if (!mobile || !open) return
    const layout = () => {
      const root = parentMenuRef.current ?? document.querySelector<HTMLElement>('.issue-options-popover')
      const sizer = root?.querySelector<HTMLElement>('[cmdk-list-sizer]')
      if (!sizer) return
      let top = 6
      for (const row of Array.from(sizer.children) as HTMLElement[]) {
        if (row.hidden || getComputedStyle(row).display === 'none') continue
        row.style.position = 'absolute'
        row.style.top = `${top}px`
        top += row.classList.contains('issue-options-separator') ? 12 : row.classList.contains('issue-options-empty') ? 42 : 46
      }
      sizer.style.height = `${top + 6}px`
    }
    const raf = requestAnimationFrame(layout)
    const observer = new MutationObserver(layout)
    observer.observe(document.body, { childList: true, subtree: true })
    return () => { cancelAnimationFrame(raf); observer.disconnect() }
  }, [mobile, open, rootQuery])
  const openNested = (name: Submenu | 'due', focus = false) => {
    if (mobile && !focus) return
    setFocusNested(focus)
    setDatePickerOpen(name === 'due')
    setSubmenu(name === 'due' ? null : name)
  }
  const returnToParent = () => {
    setDatePickerOpen(false)
    setSubmenu(null)
    requestAnimationFrame(() => parentFilterRef.current?.focus())
  }

  const history = useMemo(() => descriptionHistory(issue, activities), [activities, issue])
  const selectedHistory = history.find(item => item.id === selectedHistoryId) ?? history[0]
  const confirmDelete = useCallback(async () => {
    const { title, ...options } = issueDeleteConfirmation(issue, t, data)
    if (await confirmAction(title, options)) void onDelete()
  }, [data, issue, onDelete, t])

  const closeMenu = useCallback(() => {
    setOpen(false)
    setSubmenu(null)
    setDatePickerOpen(false)
  }, [])
  const openDialog = useCallback((name: Exclude<DialogName, null>) => {
    closeMenu()
    setDialog(name)
  }, [closeMenu])
  const chooseRelation = (type: IssueRelationType) => {
    closeMenu()
    window.requestAnimationFrame(() => onRelation(type))
  }
  const perform = useCallback(async (work: () => Promise<void>, success?: string) => {
    if (busy) return
    setBusy(true)
    try {
      await work()
      if (success) toast.success(success)
      setDialog(null)
      closeMenu()
    } catch (error) {
      toast.error(error instanceof Error ? error.message : 'Action failed')
    } finally {
      setBusy(false)
    }
  }, [busy, closeMenu])
  const subscribed = Boolean(data?.viewer.id && issue.subscriberIds.includes(data.viewer.id))
  const hasReleaseSurface = Boolean(data && (data.releases.length > 0 || data.releasePipelines.length > 0))
  const nowMs = useCurrentTimeMs()
  const cycleDates = cycleDueDateOptions(data?.cycles ?? [], issue.team.id, nowMs, t)
  const viewerId = data?.viewer.id
  const toggleSubscription = useCallback(() => {
    if (!viewerId) return
    const next = subscribed ? issue.subscriberIds.filter(id => id !== viewerId) : [...issue.subscriberIds, viewerId]
    void perform(() => onUpdate({ subscriberIds: next }), subscribed ? 'Unsubscribed from issue' : 'Subscribed to issue')
  }, [viewerId, issue.subscriberIds, onUpdate, perform, subscribed])

  const relationTargets = useIssuesById(data && !mobile ? [issue.parentId, ...issue.relations.map(relation => relation.relatedIssueId)] : [], data ?? { issues: [], workspace: { urlKey: '' } })
  const removableMenuLinks = useMemo(() => {
    if (!data) return []
    const targets = [...relationTargets.values()].filter(target => target.id === issue.parentId || issue.relations.some(relation => relation.relatedIssueId === target.id))
    return issueRemovableLinks(issue, mobile ? data : { ...data, issues: [...data.issues, ...targets] })
  }, [data, issue, mobile, relationTargets])
  const removeLink = (link: IssueRemovableLink) => {
    closeMenu()
    // The reference app removes the link at once, without a confirmation.
    const work = link.kind === 'parent' ? onUpdate({ parentId: '' }) : link.ownerId === issue.id && onDeleteRelation ? onDeleteRelation(link.relationId) : deleteRelation(link.ownerId, link.relationId)
    void work.catch(error => toast.error(error instanceof Error ? error.message : t('Could not remove relation')))
  }
  const findSuggestions = () => {
    closeMenu()
    // An open Triage Intelligence card runs it (and shows its progress); otherwise start the run here.
    const handled = !window.dispatchEvent(new CustomEvent('flow:find-issue-suggestions', { detail: { issueId: issue.id }, cancelable: true }))
    const started = handled ? Promise.resolve() : refreshIssueSuggestions(issue.id).then(() => undefined)
    void started.then(
      () => toast.info(t('Started identifying suggestions'), { description: t('Identifying suggestions for {identifier}.').replace('{identifier}', () => issue.identifier) }),
      error => toast.error(error instanceof Error ? error.message : t('Could not refresh suggestions')),
    )
  }

  const beginAddLink = useCallback(() => {
    setLinkUrl('')
    setLinkTitle('')
    openDialog('link')
  }, [openDialog])

  const copy = async (value: string, message: string, work?: 'branch'|'prompt') => {
    try {
      if(work) await copyIssueForWork(value,work,issue,data,onUpdate)
      else await navigator.clipboard.writeText(value)
      toast.success(message)
      closeMenu()
    } catch (error) {
      toast.error(error instanceof Error ? error.message : 'Could not write to clipboard')
    }
  }

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (isEditableTarget(event.target)) return
      const key = event.key.toLowerCase()
      if (issue.archivedAt && (key === 'm' || key === 'd' || key === 's')) return
      if (!event.metaKey && !event.ctrlKey && !event.altKey && event.shiftKey && key === 'd') {
        event.preventDefault()
        setSubmenu(null)
        setOpen(true)
        setDatePickerOpen(true)
        setFocusNested(true)
      } else if ((event.ctrlKey || event.metaKey) && !event.shiftKey && key === 'l') {
        event.preventDefault()
        beginAddLink()
      } else if (event.altKey && !event.metaKey && !event.ctrlKey && key === 'f') {
        event.preventDefault()
        if (actions) void perform(actions.toggleFavorite)
        else onFavoriteChange?.()
      } else if (event.shiftKey && !event.metaKey && !event.ctrlKey && !event.altKey && key === 'h') {
        event.preventDefault()
        if (actions) {
          setOpen(true)
          setSubmenu('remind')
          setFocusNested(true)
        } else onRemind?.()
      } else if (event.shiftKey && !event.metaKey && !event.ctrlKey && !event.altKey && key === 's') {
        event.preventDefault()
        toggleSubscription()
      } else if ((event.metaKey || event.ctrlKey) && !event.shiftKey && !event.altKey && event.key === 'Backspace') {
        event.preventDefault()
        confirmDelete()
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [actions, beginAddLink, confirmDelete, data, issue.archivedAt, mobile, onFavoriteChange, onRemind, perform, toggleSubscription])

  const url = issueUrl ?? `${window.location.origin}/${data?.workspace.urlKey ?? ''}/issue/${issue.identifier}`
  const titleLink = `[${issue.title}](${url})`
  const issuePrompt = `# ${issue.identifier}: ${issue.title}\n\n${issue.description || 'No description provided.'}\n\nIssue URL: ${url}`
  const rootFilter = <Command.Input ref={parentFilterRef} className={rootQuery ? 'issue-options-submenu-search' : 'issue-options-filter'} aria-label={t('Filter…')} placeholder={t('Filter…')} value={rootQuery} onValueChange={value => { setRootQuery(value); setHighlight(true); setSubmenu(null); setDatePickerOpen(false) }}/>

  return <>
    <Popover.Root modal={mobile} open={open} onOpenChange={value => {
      setOpen(value)
      setHighlight(false)
      setRootQuery('')
      if (!value) {
        setSubmenu(null)
        setDatePickerOpen(false)
      }
    }}>
      <Popover.Trigger asChild>
        {trigger ?? <button className="issue-header-icon" type="button" aria-label="Issue options" aria-expanded={open}><FlowOptionsIcon/></button>}
      </Popover.Trigger>
      {mobile&&open&&createPortal(<div className="issue-options-mobile-overlay" onPointerDown={closeMenu}/>,document.body)}
      <Popover.Portal>
        <Popover.Content ref={parentMenuRef} data-flow-motion="floating" className="issue-options-popover" data-filtered={Boolean(rootQuery.trim())} data-nested={Boolean(submenu||datePickerOpen)} data-highlight={highlight} side="bottom" align="start" sideOffset={3.75} collisionPadding={16} role="dialog" aria-label={t('Issue options')} onOpenAutoFocus={event => {
          event.preventDefault()
          const focused = document.activeElement
          requestAnimationFrame(() => {
            if (document.activeElement === focused) parentFilterRef.current?.focus()
          })
        }} onEscapeKeyDown={closeMenu} onPointerMoveCapture={event => {
          if (!event.currentTarget.contains(event.target as Node)) return
          setHighlight(true)
          const row = (event.target as Element).closest('[cmdk-item]')
          if (row && !row.hasAttribute('data-submenu')) { setSubmenu(null); setDatePickerOpen(false) }
        }} onKeyDownCapture={event => {
          if (!event.currentTarget.contains(event.target as Node)) return
          if (event.key.startsWith('Arrow')) setHighlight(true)
          if (event.key === 'ArrowRight') {
            const name = parentMenuRef.current?.querySelector<HTMLElement>('[cmdk-item][data-selected=true]')?.dataset.submenu as Submenu | 'due' | undefined
            if (name) { event.preventDefault(); event.stopPropagation(); openNested(name, true) }
          }
        }}>
          <Command loop defaultValue="__no_selection__">
            {mobile ? <div className="issue-options-search">{rootFilter}</div> : rootFilter}
            <div className="issue-options-list-surface">
              <Command.List>
                <Command.Empty className="issue-options-empty">{t('No results')}</Command.Empty>
                {issue.archivedAt && <Option icon={<RefreshCw/>} label="Restore" disabled={busy} onSelect={() => void perform(() => onUpdate({ archived: false }))}/>}
                {data && <Option disabled={Boolean(issue.archivedAt) || data.viewerRole === 'guest'} icon={<FlowGlyph name="leadTeam" size={16}/>} label="Team" shortcut={mobile ? undefined : 'Command Shift M'} nested="team" anchor={anchors.team} expanded={submenu === 'team'} onHover={() => openNested('team')} onSelect={() => openNested('team', true)}/>}
                <Option disabled={Boolean(issue.archivedAt)} icon={<CalendarIcon/>} label="Due date" shortcut="Shift D" nested="due" anchor={anchors.due} expanded={datePickerOpen} onHover={() => openNested('due')} onSelect={() => openNested('due', true)}/>
                {data?.workspaceSettings.featureFlags.releases !== false && hasReleaseSurface && <Option disabled={Boolean(issue.archivedAt)} icon={<ReleasesIcon/>} label="Release" shortcut="Option R" nested="release" anchor={anchors.release} expanded={submenu === 'release'} onHover={() => openNested('release')} onSelect={() => openNested('release', true)}/>}
                <Option icon={<Link/>} label="Add link..." shortcut="Ctrl L" onSelect={beginAddLink}/>
                {data?.workspaceSettings.featureFlags['customer-requests'] !== false && <Option icon={<UserRoundPlus/>} label="Add customer request..." shortcut={isMacPlatform() ? 'Ctrl R' : 'Ctrl Option R'} onSelect={() => {
                  // The issue page shows "Select customer…" and its inline composer; elsewhere the composer opens in a dialog.
                  closeMenu()
                  if (!requestIssueCustomerRequest(issue.id)) setCustomerDialogOpen(true)
                }}/>}
                {Boolean(data?.reviews.length) && <Option icon={<GitPullRequest/>} glyph={mobile ? <PhonePullRequestIcon/> : undefined} label="Add pull request..." onSelect={() => { setReviewQuery(''); openDialog('review') }}/>}
                <Option icon={<FilePlus2/>} label="Add document..." onSelect={() => actions && void perform(actions.addDocument, 'Document created')}/>
                <Separator/>
                <Option icon={<Repeat2/>} label="Create related" nested="create" anchor={anchors.create} expanded={submenu === 'create'} onHover={() => openNested('create')} onSelect={() => openNested('create', true)}/>
                <Option icon={<Link2/>} label="Mark as" nested="mark" anchor={anchors.mark} expanded={submenu === 'mark'} onHover={() => openNested('mark')} onSelect={() => openNested('mark', true)}/>
                {removableMenuLinks.length > 0 && <Option icon={<X/>} label="Remove" nested="remove" anchor={anchors.remove} expanded={submenu === 'remove'} onHover={() => openNested('remove')} onSelect={() => openNested('remove', true)}/>}
                <Separator/>
                <Option icon={<Copy/>} label="Copy" nested="copy" anchor={anchors.copy} expanded={submenu === 'copy'} onHover={() => openNested('copy')} onSelect={() => openNested('copy', true)}/>
                <Option disabled={Boolean(issue.archivedAt)} icon={<RefreshCw/>} label="Convert to" nested="convert" anchor={anchors.convert} expanded={submenu === 'convert'} onHover={() => openNested('convert')} onSelect={() => openNested('convert', true)}/>
                {actions && <Option icon={<Copy/>} label="Make a copy…" onSelect={() => actions.makeCopy ? void perform(actions.makeCopy) : beginRelated('copy')}/>}
                <Separator/>
                <Option icon={<Star/>} glyph={favorited ? <FlowFavoriteFilledIcon/> : <FlowFavoriteIcon/>} label={favorited ? 'Remove from favorites' : 'Favorite'} shortcut="Option F" onSelect={() => {
                  if (actions) void perform(actions.toggleFavorite)
                  else {
                    closeMenu()
                    onFavoriteChange?.()
                  }
                }}/>
                <Option icon={<Bell/>} label="Remind me" shortcut="Shift H" nested="remind" anchor={anchors.remind} expanded={submenu === 'remind'} onHover={() => { if (actions) openNested('remind') }} onSelect={() => actions ? openNested('remind', true) : (closeMenu(), onRemind?.())}/>
                {data?.viewer.id && <Option disabled={Boolean(issue.archivedAt)} icon={<Bell/>} label={subscribed ? 'Unsubscribe' : 'Subscribe'} shortcut="Shift S" onSelect={toggleSubscription}/>}
                <Separator/>
                {data?.workspaceSettings.featureFlags['triage-intelligence'] && <Option icon={<Search/>} label="Find suggestions" onSelect={findSuggestions}/>}
                {data?.workspaceSettings.featureFlags.loops !== false && <Option icon={<Repeat2/>} label="Run loop…" onSelect={() => {
                  setLoopPrompt(issue.description ?? '')
                  openDialog('loop')
                }}/>}
                <Separator/>
                <Option icon={<History/>} label="Show description history" onSelect={() => {
                  if (onShowDescriptionHistory && !actions) {
                    closeMenu()
                    onShowDescriptionHistory()
                  } else {
                    setSelectedHistoryId('current')
                    openDialog('history')
                  }
                }}/>
                <Option danger icon={<Trash2/>} label="Delete" shortcut="Command Backspace" onSelect={() => { closeMenu(); confirmDelete() }}/>
                {mobile && phoneWorkOptions && <Option icon={<FlowWorkIcon/>} label="Work on issue" nested="work" anchor={anchors.work} expanded={submenu === 'work'} onHover={() => openNested('work')} onSelect={() => openNested('work', true)}/>}
              </Command.List>
            </div>
          </Command>

          {submenu === 'team' && <SubmenuSurface label="Team" anchor={anchors.team} autoFocus={focusNested} onReturn={returnToParent} onCloseAll={closeMenu}>
            {data && <IssueTeamChoices data={data} teamId={issue.team.id} movingToTeam={movingToTeam} onSelect={teamId => {
              if (busy) return
              if (teamId === issue.team.id) { closeMenu(); return }
              const name = data.teams.find(team => team.id === teamId)!.name
              setMovingToTeam(teamId)
              void perform(() => onUpdate({ teamId }), t('Moved to {name}').replace('{name}', () => name)).finally(() => setMovingToTeam(null))
            }}/>}
          </SubmenuSurface>}
          {submenu === 'release' && (data ? <IssueReleasePicker data={data} issue={issue} externalAnchor={anchors.release} popoverOpen onPopoverOpenChange={next => !next && returnToParent()} onMenuEscape={closeMenu}/> : <SubmenuSurface label="Release" anchor={anchors.release} autoFocus={focusNested} onReturn={returnToParent} onCloseAll={closeMenu}><div className="issue-options-empty">{t('No releases')}</div></SubmenuSurface>)}
          {submenu === 'create' && <SubmenuSurface label="Create related" anchor={anchors.create} autoFocus={focusNested} onReturn={returnToParent} onCloseAll={closeMenu}>
            <Option icon={<FilePlus2/>} label="Issue..." onSelect={() => beginRelated('issue')}/>
            <Option icon={<FilePlus2/>} label="Sub-issue..." shortcut="Command Shift O" onSelect={() => beginRelated('sub-issue')}/>
            <Option icon={<FilePlus2/>} label="Parent issue..." onSelect={() => beginRelated('parent')}/>
            <Option icon={<Link2/>} label="Blocked issue..." onSelect={() => beginRelated('blocked')}/>
            <Option icon={<Link2/>} label="Blocking issue..." onSelect={() => beginRelated('blocking')}/>
          </SubmenuSurface>}
          {submenu === 'mark' && <SubmenuSurface label="Mark as" anchor={anchors.mark} autoFocus={focusNested} onReturn={returnToParent} onCloseAll={closeMenu}>
            <Option icon={<Link2/>} label="Parent of..." onSelect={() => chooseRelation('parent_of')}/>
            <Option icon={<Link2/>} label="Sub-issue of..." shortcut="Command Shift P" onSelect={() => chooseRelation('sub_issue_of')}/>
            <Option icon={<Link2/>} label="Related to..." shortcut="M, then R" onSelect={() => chooseRelation('related')}/>
            <Option icon={<Link2/>} label="Blocked by..." shortcut="M, then B" onSelect={() => chooseRelation('blocked_by')}/>
            <Option icon={<Link2/>} label="Blocking..." shortcut="M, then X" onSelect={() => chooseRelation('blocks')}/>
            <Option icon={<Copy/>} label="Duplicate of..." shortcut="M, then M" onSelect={() => chooseRelation('duplicate')}/>
          </SubmenuSurface>}
          {submenu === 'remove' && <SubmenuSurface label="Remove" anchor={anchors.remove} autoFocus={focusNested} onReturn={returnToParent} onCloseAll={closeMenu}>
            {removableMenuLinks.map((link, index) => <RemoveOption key={link.key} link={link} separated={index > 0 && removableMenuLinks[index - 1].kind === 'parent'} onSelect={() => removeLink(link)}/>)}
          </SubmenuSurface>}
          {submenu === 'copy' && <SubmenuSurface label="Copy" anchor={anchors.copy} autoFocus={focusNested} onReturn={returnToParent} onCloseAll={closeMenu}>
            <Option icon={<Copy/>} label="Copy ID" shortcut="Command ." onSelect={() => void copy(issue.identifier, 'Issue ID copied to clipboard')}/>
            <Option icon={<Link/>} label="Copy URL" shortcut="Command Shift ," onSelect={() => void copy(url, 'Issue URL copied to clipboard')}/>
            <Option icon={<Copy/>} label="Copy title" shortcut="Command Shift '" onSelect={() => void copy(issue.title, 'Issue title copied to clipboard')}/>
            <Option icon={<Copy/>} label="Copy title as link" shortcut="Command C" onSelect={() => void copy(titleLink, 'Title link copied to clipboard')}/>
            <Option icon={<Copy/>} label="Copy issue as Markdown" onSelect={() => void copy(issueMarkdown(issue), 'Copied to clipboard')}/>
            <Option icon={<Copy/>} label="Copy everything as Markdown" shortcut="Command Option C" onSelect={() => void copy(issueEverythingMarkdown(issue, url, data), 'Copied to clipboard')}/>
            <Option icon={<Copy/>} label="Copy git branch name" shortcut="Command Shift ." onSelect={() => void copy(configuredIssueBranch(issue,data), 'Branch name copied to clipboard','branch')}/>
            <Option icon={<Copy/>} label="Copy as prompt" shortcut="Command Option P" onSelect={() => void copy(issuePrompt, 'Prompt copied to clipboard','prompt')}/>
          </SubmenuSurface>}
          {submenu === 'convert' && <SubmenuSurface label="Convert to" anchor={anchors.convert} autoFocus={focusNested} onReturn={returnToParent} onCloseAll={closeMenu}>
            <Option icon={<RefreshCw/>} label="Project..." onSelect={() => {
              if (actions) void confirmAction(`Convert ${issue.identifier} to a project?`,{description:'The original issue will be deleted.',confirmLabel:'Convert'}).then(confirmed=>{if(confirmed)return perform(() => actions.convert('project'), 'Converted to project')})
            }}/>
            <Option icon={<RefreshCw/>} label="Template..." onSelect={() => actions && void perform(() => actions.convert('template'), 'Issue template created')}/>
            <Option icon={<Repeat2/>} label="Recurring issue..." onSelect={() => {
              if (actions?.configureRecurring) { closeMenu(); actions.configureRecurring() }
              else openDialog('recurrence')
            }}/>
            {issue.recurrence && <Option icon={<X/>} label="Stop recurring" onSelect={() => setRecurrence('')}/>}
          </SubmenuSurface>}
          {submenu === 'remind' && <SubmenuSurface label="Remind me" anchor={anchors.remind} autoFocus={focusNested} onReturn={returnToParent} onCloseAll={closeMenu} searchable bare>
            <ReminderChoices data={data} teamId={issue.team.id} onChoose={remindAt} onCustom={() => {
              setCustomReminder(toLocalDateTime(reminderDate('tomorrow')))
              openDialog('reminder')
            }}/>
          </SubmenuSurface>}
          {submenu === 'work' && phoneWorkOptions && <SubmenuSurface label="Work on issue" anchor={anchors.work} autoFocus={focusNested} onReturn={returnToParent} onCloseAll={closeMenu}>{phoneWorkOptions(closeMenu)}</SubmenuSurface>}
          {datePickerOpen && <SubmenuSurface label="Due date" anchor={anchors.due} autoFocus={focusNested} onReturn={returnToParent} onCloseAll={closeMenu} bare searchable>
            <DueDateCommand autoFocus={false} extraOptions={cycleDates} value={issue.dueDate} allowRemove={!issue.recurrence} onSelect={async dueDate => {
              await onUpdate({ dueDate })
              closeMenu()
            }}/>
          </SubmenuSurface>}
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>

    <RecurrenceDialog open={dialog === 'recurrence'} onOpenChange={value => !value && setDialog(null)} busy={busy || !actions} value={issue.recurrence} dueDate={issue.dueDate} nextOccurrenceAt={issue.nextOccurrenceAt} timeZone={data?.teamSettings?.[issue.team.id]?.timezone} onSave={(value, start) => setRecurrence(value, start)} onStop={() => setRecurrence('')}/>
    <ActionDialog open={dialog === 'link'} title={`Add link to ${issue.identifier}`} onOpenChange={value => !value && setDialog(null)}>
      <label>URL<input autoFocus type="url" placeholder="https://..." value={linkUrl} onChange={event => setLinkUrl(event.target.value)}/></label>
      <label>Title <small>(optional)</small><input value={linkTitle} onChange={event => setLinkTitle(event.target.value)}/></label>
      <IssueOptionsDialogFooter busy={busy} disabled={!linkUrl.trim()} action="Add link" onCancel={() => setDialog(null)} onSubmit={() => actions && void perform(() => actions.addLink({ url: linkUrl.trim(), title: linkTitle.trim() || undefined }), 'Link added')}/>
    </ActionDialog>
    {data && <CustomerRequestCreateDialog open={customerDialogOpen} onOpenChange={setCustomerDialogOpen} data={data} issueId={issue.id}/>}
    <ActionDialog open={dialog === 'review'} title={`Add pull request to ${issue.identifier}`} onOpenChange={value => !value && setDialog(null)}>
      <label className="issue-review-filter"><Search/><input autoFocus value={reviewQuery} placeholder="Filter pull requests…" onChange={event => setReviewQuery(event.target.value)}/></label>
      <div className="issue-review-results" role="listbox">{data?.reviews.filter(review => !review.issueIds.includes(issue.id)).filter(review => `${review.title} ${review.repositoryOwner}/${review.repositoryName}`.toLowerCase().includes(reviewQuery.trim().toLowerCase())).map(review => <button type="button" role="option" key={review.id} disabled={busy} onClick={() => actions && void perform(() => actions.linkReview(review.id), 'Pull request linked')}><GitPullRequest/><span><strong>{review.title}</strong><small>{review.repositoryOwner}/{review.repositoryName} · #{review.number}</small></span></button>)}{!data?.reviews.some(review => !review.issueIds.includes(issue.id) && `${review.title} ${review.repositoryOwner}/${review.repositoryName}`.toLowerCase().includes(reviewQuery.trim().toLowerCase())) && <p>No pull requests found</p>}</div>
      <IssueOptionsDialogFooter busy={busy} disabled={false} action="Close" onCancel={() => setDialog(null)} onSubmit={() => setDialog(null)}/>
    </ActionDialog>
    <ActionDialog open={dialog === 'related'} title={relatedKind === 'copy' ? `Make a copy of ${issue.identifier}` : `Create ${relatedLabel(relatedKind)} for ${issue.identifier}`} onOpenChange={value => !value && setDialog(null)}>
      <label>Issue title<input autoFocus value={relatedTitle} onChange={event => setRelatedTitle(event.target.value)}/></label>
      <IssueOptionsDialogFooter busy={busy} disabled={!relatedTitle.trim()} action="Create issue" onCancel={() => setDialog(null)} onSubmit={() => actions && void perform(() => actions.createRelated(relatedKind, relatedTitle.trim()), 'Related issue created')}/>
    </ActionDialog>
    <ActionDialog open={dialog === 'reminder'} title={`Remind me about ${issue.identifier}`} onOpenChange={value => !value && setDialog(null)}>
      <label>Date and time<DateTimeControl label="Date and time" min={new Date(nowMs).toISOString()} mode="datetime" value={customReminder} onChange={setCustomReminder}/></label>
      <IssueOptionsDialogFooter busy={busy} disabled={!customReminder || new Date(customReminder).getTime() <= nowMs} action="Set reminder" onCancel={() => setDialog(null)} onSubmit={() => remindAt(new Date(customReminder))}/>
    </ActionDialog>
    <ActionDialog open={dialog === 'loop'} title={`Run loop on ${issue.identifier}`} onOpenChange={value => !value && setDialog(null)}>
      <label>Instructions<textarea autoFocus placeholder="What should the loop do?" value={loopPrompt} onChange={event => setLoopPrompt(event.target.value)}/></label>
      <IssueOptionsDialogFooter busy={busy} disabled={!loopPrompt.trim()} action="Run loop" onCancel={() => setDialog(null)} onSubmit={() => actions && void perform(() => actions.runLoop(loopPrompt.trim()), 'Loop run created')}/>
    </ActionDialog>
    <Dialog.Root open={dialog === 'history'} onOpenChange={value => !value && setDialog(null)}>
      <Dialog.Portal>
        <Dialog.Overlay data-flow-motion="backdrop" className="dialog-overlay"/>
        <Dialog.Content data-flow-motion="dialog" className="issue-description-history" aria-label={`Description history for ${issue.identifier}`}>
          <Dialog.Title>Restore version for {issue.identifier} {issue.title}</Dialog.Title>
          <button className="issue-description-history__close" aria-label="Close modal dialog" onClick={() => setDialog(null)}><X size={15}/></button>
          <div className="issue-description-history__body">
            <nav>{history.map(version => <button className={version.id === selectedHistory?.id ? 'selected' : ''} key={version.id} onClick={() => setSelectedHistoryId(version.id)}><strong>{version.id === 'current' ? 'Current' : new Date(version.createdAt).toLocaleString()}</strong><small>{version.actor}</small></button>)}</nav>
            <section><time>{new Date(selectedHistory.createdAt).toLocaleString()}</time>{selectedHistory.description ? <MentionBody body={selectedHistory.description} panel/> : <pre>No description</pre>}<button disabled={selectedHistory.id === 'current' || busy} onClick={() => actions && void perform(() => actions.restoreDescription(selectedHistory.description, selectedHistory.descriptionState), 'Description restored')}>Restore version</button></section>
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  </>

  function beginRelated(kind: RelatedIssueCreationKind) {
    setRelatedKind(kind)
    setRelatedTitle(kind === 'copy' ? issue.title : '')
    openDialog('related')
  }
  function remindAt(date: Date) {
    if (!actions) return
    void perform(() => actions.remind(date.toISOString()), 'Reminder set')
  }
  function setRecurrence(value: string, firstDue?: string) {
    if (!actions) return
    void perform(() => actions.setRecurring(value, firstDue), value ? 'Recurring schedule saved' : 'Recurring stopped')
  }
}

function IssueTeamChoices({ data, teamId, movingToTeam, onSelect }: { data: BootstrapData; teamId: string; movingToTeam: string | null; onSelect: (id: string) => void }) {
  const { t } = useI18n()
  const hierarchy = teamHierarchy(data.teams, data.teamSettings, data.teamParents)
  const active = issueMoveTeams(data).map(item => item.team)
  const joinedIds = new Set((data.teamMembers ?? []).filter(member => member.userId === data.viewer.id).map(member => member.teamId))
  const joined = active.filter(team => joinedIds.has(team.id) || team.id === teamId)
  const others = active.filter(team => !joined.includes(team))
  return <><h3 className="sr-only">{t('Showing all items')}</h3>{[joined, others].map((teams, index) => <Fragment key={index}>
    {index > 0 && joined.length > 0 && teams.length > 0 && <Command.Separator className="issue-options-separator"><span className="issue-options-separator-line"/></Command.Separator>}
    <Command.Group className="issue-options-team-group">
    {hierarchy.rows(teams).map(({ team }) => {
      const ancestors = hierarchy.ancestors.get(team.id) ?? []
      const moving = movingToTeam === team.id
      return <Command.Item key={team.id} className="issue-options-item issue-options-team" aria-label={hierarchy.path(team.id)} title={hierarchy.path(team.id)} value={hierarchy.path(team.id)} keywords={[team.key]} data-current={team.id === teamId || undefined}
        data-moving={moving || undefined} aria-busy={moving || undefined} disabled={movingToTeam !== null} onSelect={() => onSelect(team.id)}>
        <span className="issue-options-icon" aria-hidden="true"><TeamIcon team={team} size={14}/></span>
        <span className="issue-options-team-path" data-i18n-ignore>{moving
          ? <span role="status" data-issue-team-move-pending>{t('Moving to {name}…').replace('{name}', () => team.name)}</span>
          : <>{ancestors.map(parent => <span className="issue-options-team-parent" key={parent.id}><span>{parent.name}</span><ChevronRight viewBox="8 5 8 14"/></span>)}<span>{team.name}</span><span className="issue-options-team-key">{team.key}</span></>}</span>
        {team.id === teamId && <span className="issue-options-detail"><Check size={14}/></span>}
      </Command.Item>
    })}
    </Command.Group>
  </Fragment>)}</>
}

function SubmenuSurface({ label, anchor, children, searchable = false, bare = false, autoFocus, onReturn, onCloseAll }: { label: string; anchor: RefObject<HTMLDivElement | null>; children: ReactNode; searchable?: boolean; bare?: boolean; autoFocus: boolean; onReturn: () => void; onCloseAll: () => void }) {
  const { t } = useI18n()
  const ref = useRef<HTMLDivElement>(null)
  const [highlight, setHighlight] = useState(autoFocus)
  const [query, setQuery] = useState('')
  const [value, setValue] = useState('__no_selection__')
  useEffect(() => {
    if (!autoFocus) return
    setValue(ref.current?.querySelector('[cmdk-item]')?.getAttribute('data-value') ?? '__no_selection__')
    return focusNextFrame(() => ref.current?.querySelector('input'))
  }, [autoFocus])
  return <Popover.Root open onOpenChange={next => !next && onReturn()}><Popover.Anchor virtualRef={anchor}/><Popover.Portal><Popover.Content data-flow-motion="floating" className={bare && label === 'Due date' ? 'issue-options-due-date' : 'issue-options-submenu'} ref={ref} data-menu={label} data-highlight={highlight} data-popper-device-pixels={label === 'Due date' || label === 'Remind me' ? '' : undefined} side="right" align="start" alignOffset={searchable ? -43 : -6.5} sideOffset={-1.5} collisionPadding={16} aria-label={t(label)} onOpenAutoFocus={event => event.preventDefault()} onCloseAutoFocus={event => event.preventDefault()} onFocusOutside={event => event.preventDefault()} onEscapeKeyDown={event => { event.preventDefault(); onCloseAll() }} onPointerMoveCapture={() => setHighlight(true)} onKeyDown={event => {
    if (event.key === 'ArrowLeft') { event.preventDefault(); event.stopPropagation(); onReturn() }
    if (event.key === 'ArrowRight') { const selected = ref.current?.querySelector<HTMLElement>('[cmdk-item][data-selected=true][data-submenu]'); if (selected) { event.preventDefault(); selected.click() } }
    if (event.key.startsWith('Arrow')) setHighlight(true)
  }}><button type="button" className="issue-options-mobile-back" aria-label={t('Back')} onClick={onReturn}><ChevronLeft size={16}/><span>{t(label)}</span></button>{bare ? children : <Command loop value={value} onValueChange={setValue}><Command.Input className={searchable || query ? 'issue-options-submenu-search' : 'issue-options-filter'} placeholder={t(searchable && label === 'Remind me' ? 'Try: 4 pm, 2 days, in 5 weeks…' : 'Filter…')} aria-label={`${t('Filter')} ${t(label)}`} value={query} onValueChange={setQuery}/><Command.List><Command.Empty className="issue-options-empty">{t('No results')}</Command.Empty>{children}</Command.List></Command>}</Popover.Content></Popover.Portal></Popover.Root>
}

function ActionDialog({ open, title, onOpenChange, children }: { open: boolean; title: string; onOpenChange: (open: boolean) => void; children: ReactNode }) {
  return <Dialog.Root open={open} onOpenChange={onOpenChange}><Dialog.Portal><Dialog.Overlay data-flow-motion="backdrop" className="dialog-overlay"/><Dialog.Content data-flow-motion="dialog" className="issue-action-dialog" aria-label={title}><Dialog.Title>{title}</Dialog.Title>{children}</Dialog.Content></Dialog.Portal></Dialog.Root>
}

function IssueOptionsDialogFooter({ busy, disabled, action, onCancel, onSubmit }: { busy: boolean; disabled: boolean; action: string; onCancel: () => void; onSubmit: () => void }) {
  return <footer><button type="button" onClick={onCancel}>Cancel</button><button type="button" className="primary" disabled={disabled || busy} onClick={onSubmit}>{busy ? 'Working...' : action}</button></footer>
}

function PhonePullRequestIcon() {
  return <svg width={16} height={16} viewBox="0 0 16 16" fill="currentColor" aria-hidden="true">
    <path d="M12.5 10C13.8807 10 15 11.1193 15 12.5C15 13.8807 13.8807 15 12.5 15C11.1193 15 10 13.8807 10 12.5C10 11.1193 11.1193 10 12.5 10ZM12.5 11.5C11.9477 11.5 11.5 11.9477 11.5 12.5C11.5 13.0523 11.9477 13.5 12.5 13.5C13.0523 13.5 13.5 13.0523 13.5 12.5C13.5 11.9477 13.0523 11.5 12.5 11.5Z"/>
    <path d="M3.5 4.5C3.91414 4.50009 4.25 4.83584 4.25 5.25V14.249C4.24982 14.663 3.91403 14.9989 3.5 14.999C3.0859 14.999 2.75018 14.6631 2.75 14.249V5.25C2.75 4.83579 3.08579 4.5 3.5 4.5Z"/>
    <path d="M10 2.75C11.7949 2.75 13.25 4.20507 13.25 6V10.75C13.25 11.1642 12.9142 11.5 12.5 11.5C12.0858 11.5 11.75 11.1642 11.75 10.75V6C11.75 5.0335 10.9665 4.25 10 4.25H8C7.58579 4.25 7.25 3.91421 7.25 3.5C7.25 3.08579 7.58579 2.75 8 2.75H10Z"/>
    <path d="M3.5 1C4.88071 1 6 2.11929 6 3.5C6 4.88071 4.88071 6 3.5 6C2.11929 6 1 4.88071 1 3.5C1 2.11929 2.11929 1 3.5 1ZM3.5 2.5C2.94772 2.5 2.5 2.94772 2.5 3.5C2.5 4.05228 2.94772 4.5 3.5 4.5C4.05228 4.5 4.5 4.05228 4.5 3.5C4.5 2.94772 4.05228 2.5 3.5 2.5Z"/>
  </svg>
}

function Option({ icon, glyph, label, detail, shortcut, nested, anchor, expanded, danger, checked, disabled, onHover, onSelect }: { icon: ReactNode; /** Replaces the label's action glyph. */ glyph?: ReactNode; label: string; detail?: string; shortcut?: string; nested?: Submenu | 'due'; anchor?: RefObject<HTMLDivElement | null>; expanded?: boolean; danger?: boolean; checked?: boolean; disabled?: boolean; onHover?: () => void; onSelect?: () => void }) {
  const { t } = useI18n()
  const text = t(label.replaceAll('...', '…'))
  return <Command.Item ref={anchor} disabled={disabled} className={`issue-options-item${danger ? ' danger' : ''}`} value={label} keywords={[text]} data-submenu={nested} data-submenu-open={expanded || undefined} aria-expanded={nested ? Boolean(expanded) : undefined} onPointerEnter={disabled?undefined:onHover} onSelect={onSelect}>
    <span className="issue-options-icon" aria-hidden="true">{glyph ?? <IssueActionGlyph label={label} fallback={icon}/>}</span>
    <span className="issue-options-label">{text}</span>
    {detail && <small className="issue-options-detail">{detail}</small>}
    {checked && <span className="issue-options-detail"><Check size={16}/></span>}
    {shortcut && <IssueOptionsShortcut value={shortcut}/>}
    {nested && <span className="issue-options-chevron" aria-hidden="true"><ChevronRight size={14} strokeWidth={1.5}/></span>}
  </Command.Item>
}

function IssueOptionsShortcut({ value }: { value: string }) {
  // The reference app spells Control out as "Ctrl", even on macOS.
  const glyph: Record<string,string> = {Command:'⌘',Shift:'⇧',Option:'⌥',Control:'Ctrl',Ctrl:'Ctrl',Backspace:'⌫'}
  const keys = value.split(' ').map(key => glyph[key] ?? key.replace(/^M,$/, 'M'))
  // Sequences ("M, then R") put a plain "then" between the keys, not a key cap.
  return <span className="issue-options-shortcut"><span className="sr-only">{value}</span>{keys.map((key,index) => key === 'then' ? <span className="issue-options-then" aria-hidden="true" key={`then-${index}`}>then</span> : <kbd key={`${key}-${index}`}>{key}</kbd>)}</span>
}

function Separator() {
  return <div className="issue-options-separator" role="separator"><span className="issue-options-separator-line"/></div>
}

/** "Remove ▸" row: "<Relation> <ID>" then the linked issue's title, muted. */
function RemoveOption({ link, separated, onSelect }: { link: IssueRemovableLink; separated: boolean; onSelect: () => void }) {
  const { t } = useI18n()
  const label = `${t(link.label)} ${link.identifier}`
  return <>
    {separated && <Separator/>}
    <Command.Item className="issue-options-item issue-options-remove-item" value={`${link.key} ${label} ${link.title}`} onSelect={onSelect}>
      <span className="issue-options-icon" aria-hidden="true"><IssueActionGlyph label={link.glyph} fallback={<X/>}/></span>
      <span className="issue-options-remove-text"><span className="issue-options-label" data-i18n-ignore>{label}</span><span className="issue-options-remove-title" data-i18n-ignore>{link.title}</span></span>
    </Command.Item>
  </>
}

function descriptionHistory(issue: Issue, activities: ActivityEvent[]) {
  const previous = activities
    .filter(activity => activity.metadata.descriptionBefore !== undefined)
    .sort((left, right) => new Date(right.createdAt).getTime() - new Date(left.createdAt).getTime())
    .map(activity => ({ id: activity.id, createdAt: activity.createdAt, actor: activity.actor.displayName, description: activity.metadata.descriptionBefore, descriptionState: activity.metadata.descriptionStateBefore }))
  return [{ id: 'current', createdAt: issue.updatedAt, actor: issue.creator.displayName, description: issue.description, descriptionState: issue.descriptionState }, ...previous]
}

function reminderDate(kind: 'hour' | 'tomorrow' | 'week' | 'month') {
  const date = new Date()
  if (kind === 'hour') return new Date(date.getTime() + 60 * 60 * 1000)
  date.setHours(9, 0, 0, 0)
  if (kind === 'tomorrow') date.setDate(date.getDate() + 1)
  if (kind === 'week') date.setDate(date.getDate() + ((8 - date.getDay()) % 7 || 7))
  if (kind === 'month') return addMonths(date, 1)
  return date
}

export function ReminderChoices({ data, teamId, onChoose, onCustom }: { data?: BootstrapData; teamId?: string; onChoose: (date: Date) => void; onCustom: () => void }) {
  const { t, locale } = useI18n()
  const desktop = useDesktopLayout()
  const [query, setQuery] = useState('')
  const now = useCurrentTime()
  const nextCycle = data?.cycles.filter(cycle => cycle.teamId === teamId && new Date(cycle.startsAt).getTime() > now.getTime()).sort((a,b) => a.startsAt.localeCompare(b.startsAt))[0]
  const options = [
    {label:'An hour from now',date:reminderDate('hour')},
    ...(desktop ? (['threeHours', 'evening'] as const).filter(kind => presetApplies(kind, now)).map(kind => ({ label: PRESETS.find(preset => preset.id === kind)!.label, date: reminderPresetDate(kind, now) })) : []),
    {label:'Tomorrow',date:reminderDate('tomorrow')},
    {label:'Next week',date:reminderDate('week')}, {label:'A month from now',date:reminderDate('month')},
    ...(nextCycle ? [{label:'Next cycle',date:new Date(nextCycle.startsAt)}] : []),
  ]
  const matches = options.filter(option => `${option.label} ${t(option.label)}`.toLowerCase().includes(query.toLowerCase()))
  const parsed = query.trim() && !matches.length ? parseNaturalDateInput(query, now) : undefined
  const format = (date: Date) => {
    if (!desktop || !locale.startsWith('en')) return date.toLocaleString(locale, {weekday:'short',month:'short',day:'numeric',hour:'numeric',minute:'2-digit'})
    const parts = new Intl.DateTimeFormat('en-GB', {weekday:'short',month:'short',day:'numeric',hour:'numeric',minute:'2-digit',hour12:true}).formatToParts(date)
    const part = (type: Intl.DateTimeFormatPartTypes) => parts.find(item => item.type === type)?.value ?? ''
    return `${part('weekday')}, ${part('day')} ${part('month')}, ${part('hour')}:${part('minute')} ${part('dayPeriod').toUpperCase()}`
  }
  const icon = desktop ? <AlarmClock/> : <CalendarIcon/>
  return <Command loop defaultValue="__no_selection__" shouldFilter={false}><Command.Input className="issue-options-submenu-search" aria-label={t('Remind me')} placeholder={t('Try: 4 pm, 2 days, in 5 weeks…')} value={query} onValueChange={setQuery}/><Command.List>{matches.map(option => <Option key={option.label} icon={icon} label={option.label} detail={format(option.date)} onSelect={() => onChoose(option.date)}/>)}{parsed && parsed.getTime() > now.getTime() && <Option icon={icon} label={format(parsed)} onSelect={() => onChoose(parsed)}/>}<Option icon={icon} label="Custom…" onSelect={onCustom}/></Command.List></Command>
}

function toLocalDateTime(date: Date) {
  const offset = date.getTimezoneOffset() * 60_000
  return new Date(date.getTime() - offset).toISOString().slice(0, 16)
}

function relatedLabel(kind: RelatedIssueCreationKind) {
  return kind === 'sub-issue' ? 'sub-issue' : kind === 'parent' ? 'parent issue' : kind === 'blocked' ? 'blocked issue' : kind === 'blocking' ? 'blocking issue' : 'related issue'
}

function isEditableTarget(target: EventTarget | null) {
  return target instanceof HTMLInputElement || target instanceof HTMLTextAreaElement || (target instanceof HTMLElement && target.isContentEditable)
}
