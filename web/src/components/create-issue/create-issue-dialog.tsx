import { draftCleanup, issueDraft, issueDraftPrefix, issueDraftSession } from '@/lib/composer-drafts'
import { useLatestRef, useStableCallback } from '@/hooks/use-latest-ref'
import { useLocalDraftSave } from '@/hooks/use-local-draft-save'
import { startTransition, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type ChangeEvent, type ReactNode, type RefObject } from 'react'
import { assigneeMenuOptions } from '@/components/issue/assignee-menu-options'
import { agentsAvailable } from '@/lib/agent-members'
import { ProjectGlyph } from '@/components/views/project-glyph'
import { estimateLabel, estimateShortLabel, NO_ESTIMATE } from '@/lib/estimates'
import { EstimateIcon } from '@/components/issue/estimate-icon'
import { estimateMenuProps } from '@/components/issue/estimate-menu'
import { flushSync } from 'react-dom'
import * as Dialog from '@radix-ui/react-dialog'
import * as DropdownMenu from '@radix-ui/react-dropdown-menu'
import type { Editor } from '@tiptap/react'
import { Selection } from '@tiptap/pm/state'
import { focusEditorStart } from '@/components/issue/editor/focus-editor-start'
import { ChevronRight, CircleDashed, Diamond, ExternalLink, Link2, Maximize2, Minimize2, MoreHorizontal, Paperclip, Repeat2, Trash2, X } from 'lucide-react'
import type { BootstrapData, Draft, Issue, IssueLabel, IssueSuggestionPreview } from '@/types/flow'
import { useCycleIssueProgress } from '@/components/cycles/use-cycle-issue-progress'
import { PropertyMenu } from '@/components/property/property-menu'
import { teamTreeOptions } from '@/components/property/team-tree-options'
import { CalendarIcon, CycleIcon, LabelIcon, NoAssigneeIcon, NoProjectIcon, PriorityIcon, ProjectIcon, StatusIcon, TeamIcon } from '@/components/issue/issue-icons'
import { Avatar } from '@/components/issue/issue-row'
import { IssueTitleEditor } from '@/components/issue/issue-title-editor'
import type { DescriptionSnapshot } from '@/components/issue/editor/editor-content'
import { DueDateCommand } from '@/components/issue/due-date-picker'
import styles from './create-issue-dialog.module.css'
import { createDraft, createRelation, deleteDraft, fetchIssueSuggestionPreview, updateDraft, updateIssue } from '@/lib/api'
import { ApiError, currentWorkspaceKey, currentWriteSession, sessionWrite, singleReadAttempt } from '@/lib/api-client'
import { toast } from '@/lib/toast'
import { uploadCreatedIssueFiles } from '@/lib/issue-uploads'
import { heldSnapshotWorkspace } from '@/lib/snapshot-write-gate'
import { labelTeamScopeIds, labelsForResource, toggleGroupedLabelIds } from '@/lib/labels'
import { resolvedTeamSettings } from '@/lib/team-hierarchy'
import { AttachmentRemoveButton } from '@/components/ui/attachment-remove-button'
import { Toggle } from '@/components/ui/toggle'
import type { MyIssuesCreateContext } from '@/components/my-issues/my-issues-list'
import { RecurrenceDialog } from '@/components/issue/recurrence-picker'
import { useRecurrenceSummary } from '@/components/issue/use-recurrence-summary'
import { useI18n } from '@/i18n/i18n'
import { useUserPreferences } from '@/lib/runtime-preferences'
import { defaultRecurrenceFirstDue, recurrenceDate, recurrencePresetOptions, toDateInput } from '@/lib/recurrence'
import { AiBurstGlyph } from '@/components/ui/agent-glyph'
import { FlowGlyph } from '@/components/ui/menu-glyphs'
import { teamContentAccessible } from '@/lib/team-access'
import { isBuiltInWorkflowState, teamDefaultState, teamForWorkflowState, teamHasWorkflowState, teamStateIdFor, teamWorkflowStates } from '@/lib/team-workflow'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { lazyPage } from '@/lib/lazy-page'
import { ComposerStatusGlyph } from './composer-status-glyph'

export interface CreateIssueInput {
  title: string
  description: string
  descriptionState?: string
  descriptionData?: Record<string, unknown>
  contentState?: string
  stateId?: string
  priority?: number
  estimate?: number
  assigneeId?: string
  projectId?: string
  projectMilestoneId?: string
  cycleId?: string
  dueDate?: string
  labelIds?: string[]
  templateId?: string
  /** Preset or RRULE subset (see lib/recurrence); '' does not repeat. */
  recurrence?: string
  /** Legacy alias of the first due date; recurring issues now send `dueDate`. */
  nextOccurrenceAt?: string
  teamId?: string
  parentId?: string
  createMore?: boolean
}

export interface CreateIssueDialogProps {
  suspended?: boolean
  open: boolean
  /** Opened by "Create issue in fullscreen…" (V): start in the expanded composer. */
  initialExpanded?: boolean
  data: BootstrapData
  initialStateId?: string
  initialProjectId?: string
  initialProjectMilestoneId?: string
  initialTeamId?: string
  initialTemplateId?: string
  initialContext?: MyIssuesCreateContext
  draftId?: string
  onOpenChange: (open: boolean) => void
  onCreate: (input: CreateIssueInput) => Promise<Issue>
  onCreateLabel?: (name: string, groupId?: string) => Promise<IssueLabel>
  onUploadError?: (error: unknown) => void
  onUpload?: (issueId: string, file: File) => Promise<void>
  onDraftSaved?: (draft: Draft) => Promise<void> | void
  onDraftDeleted?: (draftId: string) => Promise<void> | void
}

const priorityNames = ['No priority', 'Urgent', 'High', 'Medium', 'Low']
const IssueDescriptionEditor = lazyPage(() => import('@/components/issue/issue-description-editor'), 'IssueDescriptionEditor', { mountPreloaded: true })

/** Teams new issues can go to: a workspace admin outside a private team manages it but cannot add issues. */
function issueTeams(data: BootstrapData) {
  return data.teams.filter(item => !item.retiredAt && teamContentAccessible(data, item))
}
const defaultIssueTeamId = (data: BootstrapData) => issueTeams(data)[0]?.id || data.teams[0]?.id || ''

type DraftDescription = Pick<DescriptionSnapshot, 'markdown'> & Partial<DescriptionSnapshot>

interface StoredIssueDraft {
  title: string
  teamId: string
  description: DraftDescription | null
  stateId: string
  priority: number
  estimate: number
  assigneeId: string
  projectId: string
  projectMilestoneId: string
  cycleId: string
  dueDate: string
  labelIds: string[]
  templateId?: string
  formValues?: TemplateFormValues
  recurrence?: string
  /** Legacy drafts: the first occurrence, now stored as dueDate. */
  recurrenceStart?: string
  updatedAt?: string
}

/** The statuses an automatic status asked for, in order, or a status the user picked (which is never replaced by a request). */
type StatusRequest = { candidates: (string | undefined)[]; picked: boolean }
function statusRequest(...candidates: (string | undefined)[]): StatusRequest { return { candidates, picked: false } }

export function CreateIssueDialog(props: CreateIssueDialogProps) {
  const [opening, setOpening] = useState({ open: props.open, id: 0 })
  if (opening.open !== props.open) setOpening({ open: props.open, id: opening.id + (props.open ? 1 : 0) })
  return <IssueDialogForViewer key={issueDraftPrefix(props.data.viewer.id, props.data.workspace.id) + opening.id} {...props}/>
}
function IssueDialogForViewer({ suspended, data, draftId, initialContext, initialExpanded = false, initialProjectId, initialProjectMilestoneId, initialTeamId, initialStateId, initialTemplateId, onCreate, onCreateLabel, onDraftDeleted, onDraftSaved, onOpenChange: changeVisibility, onUpload, onUploadError, open }: CreateIssueDialogProps) {
  // Only the front composer can pop its layer. A covered save may finish first.
  const [finished, setFinished] = useState(false)
  const onOpenChange = useStableCallback((next: boolean) => !next && suspended ? setFinished(true) : changeVisibility(next))
  useLayoutEffect(() => { if (finished && open && !suspended) changeVisibility(false) }, [changeVisibility, finished, open, suspended])
  const phone = usePhoneLayout()
  const { t, locale } = useI18n()
  // "Auto-assign to self" (Settings › Preferences) is off by default, so a new issue starts unassigned.
  const { autoAssign } = useUserPreferences()
  // Read through a ref inside the open/reset effects so a preference load never re-runs them over the user's draft.
  const autoAssignRef = useRef(autoAssign)
  autoAssignRef.current = autoAssign
  const defaultAssigneeId = initialContext?.assigneeId ?? (autoAssignRef.current ? data.viewer.id : '')
  const requestedTeamId = initialContext?.teamId ?? initialTeamId
  const requestedStateId = initialContext?.stateId ?? initialStateId
  // A status preset without a team (a status group's "+") opens in a team whose workflow has that status.
  const fallbackTeamId = teamForWorkflowState(data, issueTeams(data).map(item => item.id), requestedStateId) ?? defaultIssueTeamId(data)
  const [teamId, setTeamId] = useState(requestedTeamId || fallbackTeamId)
  // Only the team's effective workflow is offered or sent; the API rejects any other status.
  const availableStates = useMemo(() => teamWorkflowStates({ states: data.states, teamSettings: data.teamSettings }, teamId), [data.states, data.teamSettings, teamId])
  const defaultState = useMemo(() => teamDefaultState({ states: data.states, teamSettings: data.teamSettings }, teamId, availableStates), [availableStates, data.states, data.teamSettings, teamId])
  const [title, setTitle] = useState(initialContext?.title ?? '')
  const [description, setDescription] = useState<DraftDescription | null>(null)
  const [descriptionReady, setDescriptionReady] = useState(false)
  const [stateId, setStateId] = useState(() => teamStateIdFor(data, requestedTeamId || fallbackTeamId, requestedStateId))
  const state = availableStates.find(item => item.id === stateId) ?? defaultState
  const [selectedCycleId, setCycleId] = useState(initialContext?.cycleId ?? '')
  const cycleId = state?.type === 'backlog' ? '' : selectedCycleId
  const firstUnstarted = availableStates.find(item => item.type === 'unstarted' && !item.reserved)
    ?? availableStates.find(item => item.type === 'unstarted')
  // Where the status came from: a status the user picked is theirs; an automatic one (the explicit, preset,
  // template or draft request, else the team default) is re-applied once the team's statuses can take it.
  const statusRequestRef = useRef<StatusRequest>(statusRequest(requestedStateId))
  const pickStatus = (id: string) => {
    statusRequestRef.current = { candidates: [], picked: true }
    setStateId(id)
    if (availableStates.find(item => item.id === id)?.type === 'backlog') setCycleId('')
  }
  const pickCycle = (id: string) => {
    if (id && state?.type === 'backlog') {
      if (!firstUnstarted) return
      pickStatus(firstUnstarted.id)
    }
    setCycleId(id)
  }
  const [priority, setPriority] = useState<number>(initialContext?.priority ?? 0)
  const [estimate, setEstimate] = useState(NO_ESTIMATE)
  const [assigneeId, setAssigneeId] = useState(defaultAssigneeId)
  const [projectId, setProjectId] = useState(initialContext?.projectId ?? '')
  const [projectMilestoneId, setProjectMilestoneId] = useState(initialContext?.projectMilestoneId ?? '')
  const [dueDate, setDueDate] = useState('')
  const [labelIds, setLabelIds] = useState<string[]>(initialContext?.labelIds ?? [])
  const [templateId, setTemplateId] = useState('')
  const [formValues, setFormValues] = useState<TemplateFormValues>({})
  const [invalidFields, setInvalidFields] = useState<Set<string>>(new Set())
  // What the last applied template filled in, so switching templates replaces it but never the user's own text.
  const appliedTemplateRef = useRef<{ title: string; body: string }>({ title: '', body: '' })
  const [recurrence, setRecurrence] = useState('')
  const [serverDraft, setServerDraft] = useState<Draft>()
  const serverDraftId = serverDraft?.id
  const [createMore, setCreateMore] = useState(false)
  const [expanded, setExpanded] = useState(initialExpanded)
  const [saving, setSaving] = useState(false)
  const [submissionHidden, setSubmissionHidden] = useState(false)
  const submitting = useRef(false)
  const [error, setError] = useState<string>()
  const [files, setFiles] = useState<File[]>([])
  const [quickSuggestions, setQuickSuggestions] = useState<IssueSuggestionPreview[]>([])
  const [quickSuggestionsLoading, setQuickSuggestionsLoading] = useState(false)
  const [linkOpen, setLinkOpen] = useState(false)
  const [confirmOpen, setConfirmOpen] = useState(false)
  const [discardConfirmOpen, setDiscardConfirmOpen] = useState(false)
  const titleEditorRef = useRef<Editor | null>(null)
  const descriptionEditorRef = useRef<Editor | null>(null)
  const descriptionAction = useRef<((editor: Editor) => void) | null>(null)
  const setDescriptionEditor = useCallback((editor: Editor | null) => {
    descriptionEditorRef.current = editor
    if (!editor) return
    descriptionAction.current?.(editor)
    descriptionAction.current = null
  }, [])
  const editDescription = (action: (editor: Editor) => void) => {
    const editor = descriptionEditorRef.current
    if (editor) action(editor)
    else descriptionAction.current = action
  }
  const applyTemplateBody = useCallback((markdown: string) => {
    const editor = descriptionEditorRef.current
    if (!editor) setDescription(markdown ? { markdown } : null)
    else if (markdown) editor.commands.setContent(markdown, { contentType: 'markdown' })
    else editor.commands.clearContent(true)
  }, [])
  const fileRef = useRef<HTMLInputElement>(null)
  const initializationKey = [open, draftId ?? '', initialProjectId ?? '', initialProjectMilestoneId ?? '', requestedStateId ?? '', requestedTeamId ?? '', JSON.stringify(initialContext ?? {})].join('\u001f')
  const initializedKeyRef = useRef('')
  const prefix = issueDraftPrefix(data.viewer.id, data.workspace.id)
  const draftKey = prefix + (teamId || data.teams[0]?.key || 'default')
  const resumeLocal = !!draftId?.startsWith('local:')
  const resumedServerDraft = !!serverDraftId && serverDraftId === draftId
  const localDraft = useMemo(() => open ? issueDraft<StoredIssueDraft>(draftKey, resumeLocal) : undefined, [draftKey, open, resumeLocal])
  const templateOptions = useMemo(() => issueTemplatesForTeam(data, teamId), [data, teamId])
  const selectedTemplate = templateOptions.find(item => item.id === templateId) ?? data.issueTemplates.find(item => item.id === templateId)
  const formTemplate = selectedTemplate?.templateType === 'customForm' && (selectedTemplate.formFields?.length ?? 0) > 0 ? selectedTemplate : undefined
  const answers = useMemo(() => selectedTemplate
    ? currentFormAnswers(formTemplate?.formFields ?? [], formValues) : formValues, [formTemplate, formValues, selectedTemplate])
  const savedAnswers = useMemo(() => {
    if (!templateId) return
    // A field can change type while the draft is closed. Validate for display and submission only.
    const stored = selectedTemplate ? Object.fromEntries(Object.entries(formValues).filter(([id]) =>
      selectedTemplate.formFields?.some(field => field.id === id))) : formValues
    return hasFormAnswers(stored) ? stored : undefined
  }, [formValues, selectedTemplate, templateId])
  const hasDraftContent = Boolean(title.trim() || description?.markdown.trim() || files.length || savedAnswers)

  useEffect(() => {
    if (!open || descriptionReady) return
    let active = true
    // Let the dialog and title paint before the rich editor mounts.
    void IssueDescriptionEditor.preload().then(() => {
      if (active) startTransition(() => setDescriptionReady(true))
    }).catch(() => undefined)
    return () => { active = false }
  }, [descriptionReady, open])

  const owned = useRef<{ key: string; clear: () => void; retire?: () => void }>(undefined)
  const editedSinceCreate = useRef<() => boolean>(undefined)
  const scheduleDraft = useLocalDraftSave(issueDraftSession)
  const clearLocalDraft = useCallback(() => {
    scheduleDraft()
    owned.current?.clear()
    owned.current = undefined
  }, [scheduleDraft])
  useEffect(() => {
    if (editedSinceCreate.current?.() === false) return clearLocalDraft()
    const previous = owned.current
    if (!localDraft || resumedServerDraft || !hasDraftContent) return scheduleDraft()
    const persist = () => {
      // An extra slot follows this draft even if the team's own slot becomes free.
      const origin = previous?.key
      const key = origin?.startsWith(prefix + 'extra:') ? origin
        : origin !== draftKey && issueDraft(draftKey).value ? prefix + 'extra:' + Date.now() + '-' + Math.random().toString(36).slice(2)
        : draftKey
      const saved = writeStoredDraft(key, {
        title, description, stateId, priority, estimate, assigneeId, projectId,
        projectMilestoneId, cycleId, dueDate, labelIds, templateId, recurrence, teamId, formValues: savedAnswers,
      }, key === draftKey ? localDraft.retire : previous?.retire)
      if (!saved) return
      if (previous && saved.key !== previous.key) previous.clear()
      owned.current = saved
    }
    if (!previous || previous.key === draftKey || previous.key.startsWith(prefix + 'extra:')) return scheduleDraft(persist)
    scheduleDraft()
    persist()
  }, [clearLocalDraft, scheduleDraft, assigneeId, cycleId, description, resumedServerDraft, draftKey, localDraft, prefix, dueDate, estimate, hasDraftContent, labelIds, priority, projectId, projectMilestoneId, recurrence, savedAnswers, stateId, teamId, templateId, title])

  useEffect(() => {
    if (!open) {
      owned.current = undefined
      initializedKeyRef.current = ''
      descriptionAction.current = null
      return
    }
    if (initializedKeyRef.current === initializationKey) return
    initializedKeyRef.current = initializationKey
    // A new issue action must always start clean. Drafts are restored only when
    // the user explicitly resumes one from the drafts page (local or remote).
    const draft = draftId?.startsWith('local:') ? localDraft?.value : null
    if (draft && localDraft) owned.current = { key: draftKey, retire: localDraft.retire, clear: draftCleanup(draftKey, localDraft.retire) }
    const remoteDraft = draftId && !draftId.startsWith('local:')
      ? data.drafts.find(item => item.id === draftId)
      : undefined
    const remote = remoteDraft?.metadata as Partial<StoredIssueDraft> | undefined
    const requestedProject = initialProjectId ? data.projects.find(project => project.id === initialProjectId) : undefined
    const requestedMilestone = requestedProject?.milestones.find(milestone => milestone.id === initialProjectMilestoneId)
    const workflow = { states: data.states, teamSettings: data.teamSettings }
    const restoredAnswers = draft?.formValues ?? remote?.formValues
    setFormValues(restoredAnswers && hasFormAnswers(restoredAnswers) ? restoredAnswers : {})
    if (draft || remote) {
      const restored = draft ?? remote as StoredIssueDraft
      const restoredTeamId = restored.teamId || (remoteDraft?.metadata?.teamId as string | undefined) || fallbackTeamId
      setTeamId(restoredTeamId)
      setTitle(restored.title ?? remoteDraft?.title ?? '')
      setDescription(restored.description ?? null)
      statusRequestRef.current = statusRequest(restored.stateId, requestedStateId)
      setStateId(teamStateIdFor(workflow, restoredTeamId, restored.stateId, requestedStateId))
      setPriority(restored.priority ?? initialContext?.priority ?? 0)
      setEstimate(restored.estimate ?? NO_ESTIMATE)
      setAssigneeId(restored.assigneeId ?? initialContext?.assigneeId ?? (autoAssignRef.current ? data.viewer.id : ''))
      setProjectId(restored.projectId ?? initialContext?.projectId ?? '')
      setProjectMilestoneId(restored.projectMilestoneId ?? initialContext?.projectMilestoneId ?? '')
      setCycleId(restored.cycleId ?? initialContext?.cycleId ?? '')
      setDueDate(restored.dueDate || (restored.recurrence && restored.recurrenceStart) || '')
      setLabelIds(restored.labelIds ?? initialContext?.labelIds ?? [])
      setTemplateId(restored.templateId ?? '')
      setRecurrence(restored.recurrence ?? '')
      setServerDraft(remoteDraft)
    } else {
      setTitle(initialContext?.title ?? ''); setDescription(initialContext?.description ? {markdown:initialContext.description,document:{type:'doc',content:[{type:'paragraph',content:[{type:'text',text:initialContext.description}]}]},documentJSON:JSON.stringify({type:'doc',content:[{type:'paragraph',content:[{type:'text',text:initialContext.description}]}]}),contentState:''} : null); setFiles([]); setError(undefined); setServerDraft(undefined); setTeamId(requestedTeamId || fallbackTeamId)
      statusRequestRef.current = statusRequest(requestedStateId)
      setStateId(teamStateIdFor(workflow, requestedTeamId || fallbackTeamId, requestedStateId)); setPriority(initialContext?.priority ?? 0); setEstimate(initialContext?.estimate ?? NO_ESTIMATE); setAssigneeId(initialContext?.assigneeId ?? (autoAssignRef.current ? data.viewer.id : '')); setProjectId(initialContext?.projectId ?? ''); setProjectMilestoneId(initialContext?.projectMilestoneId ?? ''); setCycleId(initialContext?.cycleId ?? ''); setDueDate(initialContext?.dueDate ?? ''); setLabelIds(initialContext?.labelIds ?? []); setTemplateId(initialContext?.templateId ?? ''); setTemplateId(''); setRecurrence(''); setCreateMore(false); setExpanded(initialExpanded)
      const textDocument = (text: string) => ({type:'doc',content:[{type:'paragraph',...(text ? {content:[{type:'text',text}]} : {})}]})
      titleEditorRef.current?.commands.setContent(textDocument(initialContext?.title ?? '')); descriptionEditorRef.current?.commands.setContent(textDocument(initialContext?.description ?? ''))
    }
    if (requestedProject) {
      setProjectId(requestedProject.id)
      setProjectMilestoneId(requestedMilestone?.id ?? '')
    }
  }, [data.drafts, data.projects, data.states, data.teamSettings, data.teams, data.viewer.id, draftId, draftKey, localDraft, fallbackTeamId, initialContext, initialExpanded, initialProjectId, initialProjectMilestoneId, initializationKey, open, requestedStateId, requestedTeamId, teamId])

  const appliedInitialTemplate = useRef('')
  useEffect(() => {
    if (!open || draftId || !initialTemplateId || appliedInitialTemplate.current === initialTemplateId) return
    const template = data.issueTemplates.find(item => item.id === initialTemplateId)
    if (!template) return
    const linkedTeamId = issueTemplateOwnerTeamId(template) || template.teamId
    if (linkedTeamId && linkedTeamId !== teamId && issueTeams(data).some(team => team.id === linkedTeamId)) {
      setTeamId(linkedTeamId)
      setCycleId('')
    }
    appliedInitialTemplate.current = initialTemplateId
    setFormValues({})
    setTemplateId(template.id)
    setTitle(current => current || template.title || template.name)
    statusRequestRef.current = statusRequest(template.stateId)
    setStateId(template.stateId || defaultState?.id || '')
    setPriority(template.priority)
    setAssigneeId(template.assigneeId ?? (autoAssignRef.current ? data.viewer.id : ''))
    setProjectId(template.projectId ?? '')
    setLabelIds(template.labelIds)
    if (template.body && !description) applyTemplateBody(template.body)
  }, [applyTemplateBody, data, defaultState?.id, description, draftId, initialTemplateId, open, teamId])

  // Every status change (team switch, template, draft, data refresh) settles on a status of
  // the team's workflow: a status it still has is kept, any other becomes the team default.
  // Until the user picks one, a requested status the team could not take yet (its own
  // statuses loaded after the workspace ones) is restored as soon as the workflow has it.
  useEffect(() => {
    if (!open || !availableStates.length) return
    const request = statusRequestRef.current
    const requested = request.picked ? undefined : request.candidates.find(id => id && availableStates.some(state => state.id === id))
    const next = availableStates.find(state => state.id === (requested || stateId)) ?? defaultState
    if (next?.type === 'backlog' && selectedCycleId) {
      if (!request.picked && !requested && firstUnstarted) {
        setStateId(firstUnstarted.id)
        return
      }
      setCycleId('')
    }
    if ((next?.id ?? '') !== stateId) setStateId(next?.id ?? '')
  }, [availableStates, defaultState, firstUnstarted, open, selectedCycleId, stateId])

  useEffect(() => {
    const query = title.trim()
    if (!open || suspended || !(data.workspaceSettings.featureFlags?.['triage-intelligence'] ?? false) || query.length < 3 || !teamId) {
      setQuickSuggestions(current => current.length ? [] : current)
      setQuickSuggestionsLoading(false)
      return
    }
    const controller = new AbortController()
    const signal = currentWriteSession(controller.signal)
    const timer = window.setTimeout(() => {
      setQuickSuggestionsLoading(true)
      const preview = () => fetchIssueSuggestionPreview(`${query}\n${description?.markdown ?? ''}`, teamId, signal)
      void sessionWrite(() => singleReadAttempt(signal, preview), signal)()
        .then(result => {
          if (!controller.signal.aborted) setQuickSuggestions(result.suggestions)
        })
        .catch(() => {
          if (!controller.signal.aborted) setQuickSuggestions(current => current.length ? [] : current)
        })
        .finally(() => {
          if (!controller.signal.aborted) setQuickSuggestionsLoading(false)
        })
    }, 360)
    return () => {
      controller.abort()
      window.clearTimeout(timer)
    }
  }, [data.workspaceSettings.featureFlags, description?.markdown, open, suspended, teamId, title])

  // A backlog status of a triage team files the issue into Triage, which the reference app shows as the Triage status.
  const inTriage = Boolean(data.teamSettings?.[teamId]?.triageEnabled && state?.type === 'backlog')
  const team = data.teams.find(item => item.id === teamId) ?? data.teams[0]
  const assignee = data.users.find(user => user.id === assigneeId)
  const project = data.projects.find(item => item.id === projectId)
  const projectOptions = useMemo(() => [
    { id: '', label: 'No project', icon: <NoProjectIcon/> },
    ...data.projects.map(item => ({ id: item.id, label: item.name, color: item.color, icon: <ProjectGlyph project={item}/>, i18nIgnore: true })),
  ], [data.projects])
  const projectMilestone = project?.milestones.find(item => item.id === projectMilestoneId)
  const cycle = data.cycles.find(item => item.id === cycleId)
  const cycles = data.cycles.filter(item => item.teamId === teamId && item.status !== 'completed')
  const nextUpcomingCycleId = [...cycles].filter(item => item.status === 'upcoming').sort((left,right)=>left.startsAt.localeCompare(right.startsAt))[0]?.id
  const estimateSettings = resolvedTeamSettings(data.teamSettings, teamId)
  const cyclesEnabled = Boolean(data.cycleSettings[teamId]?.enabled)
  const cycleIssueProgress = useCycleIssueProgress(data, teamId, data.issues, open && Boolean(cycles.length || cycle))
  const estimateType = estimateSettings?.estimateType ?? 'notUsed'
  const issueLabels = useMemo(() => labelsForResource(data.labels, 'issue', data.labelGroups), [data.labelGroups, data.labels])
  const availableLabels = useMemo(() => {
    const scopes = new Set(labelTeamScopeIds(teamId, data.teams, data.teamSettings))
    return issueLabels.filter(label => !label.scope || label.scope === 'Workspace' || scopes.has(label.scope))
  }, [data.teamSettings, data.teams, issueLabels, teamId])
  const availableLabelIds = useMemo(() => new Set(availableLabels.map(label => label.id)), [availableLabels])
  const applyTemplate = (id: string) => {
    const previous = appliedTemplateRef.current
    setTemplateId(id)
    setFormValues({})
    setInvalidFields(new Set())
    const template = data.issueTemplates.find(item => item.id === id)
    if (!template) {
      // "No template": take back only what the previous template filled in.
      setTitle(current => current === previous.title ? '' : current)
      if (previous.body && description?.markdown.trim() === previous.body.trim()) applyTemplateBody('')
      appliedTemplateRef.current = { title: '', body: '' }
      return
    }
    // A workspace template's team property moves the issue to that team.
    const nextTeamId = isWorkspaceIssueTemplate(template) && template.teamId && data.teams.some(team => team.id === template.teamId) ? template.teamId : teamId
    if (nextTeamId !== teamId) { setTeamId(nextTeamId); setCycleId('') }
    const nextTitle = template.title ?? ''
    setTitle(current => !current.trim() || current === previous.title ? nextTitle : current)
    statusRequestRef.current = statusRequest(template.stateId)
    const nextStateId = teamStateIdFor(data, nextTeamId, template.stateId)
    setStateId(nextStateId)
    if (teamWorkflowStates(data, nextTeamId).find(item => item.id === nextStateId)?.type === 'backlog') setCycleId('')
    setPriority(template.priority)
    setAssigneeId(template.assigneeId ?? (autoAssignRef.current ? data.viewer.id : ''))
    setProjectId(template.projectId ?? '')
    setLabelIds(template.labelIds)
    const body = template.body ?? ''
    const currentBody = description?.markdown.trim() ?? ''
    if (!currentBody || currentBody === previous.body.trim()) applyTemplateBody(body)
    appliedTemplateRef.current = { title: nextTitle, body }
  }
  // A team's default template is preselected for new, untouched issues; team
  // members and people outside the team can have different defaults.
  const teamDefaults = resolvedTeamSettings(data.teamSettings, teamId)
  const isTeamMember = data.teamMembers.some(member => member.teamId === teamId && member.userId === data.viewer.id)
  const defaultTemplateId = (isTeamMember ? teamDefaults?.defaultIssueTemplateForMembersId : teamDefaults?.defaultIssueTemplateForNonMembersId) ?? ''
  useEffect(() => {
    if (!open || draftId || initialTemplateId || initialContext?.templateId || templateId || title.trim() || description?.markdown?.trim()) return
    if (defaultTemplateId && templateOptions.some(item => item.id === defaultTemplateId)) applyTemplate(defaultTemplateId)
    // Only re-evaluate when the dialog opens or the team changes.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, teamId, defaultTemplateId])
  const selectedLabels = availableLabels.filter(label => labelIds.includes(label.id))
  const labelGroupNames = useMemo(() => new Map(data.labelGroups.map(group => [group.id, group.name])), [data.labelGroups])
  const labelGroupColors = useMemo(() => new Map(data.labelGroups.map(group => [group.id, group.color])), [data.labelGroups])
  const toggleLabel = (id: string) => setLabelIds(current => toggleGroupedLabelIds(current, id, availableLabels))
  const applyQuickSuggestion = (suggestion: IssueSuggestionPreview) => {
    if (suggestion.type === 'assignee' && data.users.some(user => user.id === suggestion.id)) {
      setAssigneeId(suggestion.id)
    } else if (suggestion.type === 'project' && data.projects.some(item => item.id === suggestion.id)) {
      setProjectId(suggestion.id)
      setProjectMilestoneId('')
    } else if (suggestion.type === 'label' && availableLabelIds.has(suggestion.id)) {
      setLabelIds(current => current.includes(suggestion.id) ? current : [...current, suggestion.id])
    } else if (suggestion.type === 'team' && data.teams.some(team => team.id === suggestion.id)) {
      setTeamId(suggestion.id)
      setCycleId('')
    } else {
      return
    }
    setQuickSuggestions(current => current.filter(item => item.id !== suggestion.id || item.type !== suggestion.type))
  }

  const resetBody = (focus = true) => {
    setFormValues({})
    setTitle('')
    setDescription(null)
    titleEditorRef.current?.commands.clearContent()
    descriptionEditorRef.current?.commands.clearContent()
    setFiles([])
    setError(undefined)
    if (focus) requestAnimationFrame(() => titleEditorRef.current?.commands.focus('end'))
  }

  const resetDraft = () => {
    resetBody(false)
    setServerDraft(undefined)
    statusRequestRef.current = statusRequest()
    setStateId(defaultState?.id ?? '')
    setPriority(0)
    setEstimate(NO_ESTIMATE)
    setAssigneeId(autoAssignRef.current ? data.viewer.id : '')
    setProjectId('')
    setProjectMilestoneId('')
    setCycleId('')
    setDueDate('')
    setLabelIds([])
    setTemplateId('')
    setRecurrence('')
    setCreateMore(false)
    setExpanded(false)
  }

  const draftSession = useRef<AbortSignal>(undefined)
  useLayoutEffect(() => {
    if (open) draftSession.current = currentWriteSession()
    return () => { draftSession.current = undefined }
  }, [open])
  const metadata = { title, description, stateId, priority, estimate, assigneeId, projectId, projectMilestoneId, cycleId, dueDate, labelIds, templateId, recurrence, teamId, formValues: savedAnswers ?? (serverDraft?.metadata?.formValues ? null : undefined) }
  const fields = { ...metadata, formValues, files }
  const latest = useLatestRef(fields)
  const saveDraft = async () => {
    if (!hasDraftContent) return
    setSaving(true)
    setError(undefined)
    try {
      const input = { type: 'issue', title: title || 'Untitled issue', body: description?.markdown ?? '', contentData: description?.document as Record<string,unknown>|undefined, metadata }
      const saved = serverDraftId ? await updateDraft(serverDraftId, input) : await createDraft(input)
      if (!draftSession.current || draftSession.current.aborted) return
      setServerDraft(saved)
      await onDraftSaved?.(saved)
      if (!draftSession.current || draftSession.current.aborted) return
      setConfirmOpen(false)
      if (Object.entries(fields).some(([key, value]) => latest.current[key as keyof typeof fields] !== value)) return
      clearLocalDraft()
      onOpenChange(false)
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : t('Could not save draft'))
    } finally {
      setSaving(false)
    }
  }

  const discardDraft = async () => {
    scheduleDraft()
    if (serverDraft) {
      try {
        await deleteDraft(serverDraft.id, undefined, serverDraft.updatedAt ?? '')
        if (!draftSession.current || draftSession.current.aborted) return
        await onDraftDeleted?.(serverDraft.id)
        if (!draftSession.current || draftSession.current.aborted) return
      } catch (failure) {
        if (failure instanceof ApiError && failure.status === 409) setServerDraft(undefined)
        setDiscardConfirmOpen(false)
        return setError(failure instanceof Error ? failure.message : t('Could not discard draft'))
      }
    }
    clearLocalDraft()
    setConfirmOpen(false)
    resetDraft()
    onOpenChange(false)
  }

  const submit = useCallback(async () => {
    const edited = () => latest.current.title !== title || latest.current.description !== description || latest.current.formValues !== formValues
    const cleanTitle = title.trim()
    if (formTemplate) {
      const missing = missingRequiredFields(formTemplate.formFields ?? [], answers, { title, priority, dueDate })
      setInvalidFields(new Set(missing))
      if (missing.length) { setError(t('Fill in the required fields')); return }
    }
    if (!cleanTitle || saving || submitting.current) return
    // Never send a team/status pair the API would reject.
    if (!teamHasWorkflowState(data, teamId, stateId)) {
      const teamName = data.teams.find(item => item.id === teamId)?.name
      setError(!data.states.length
        ? t('Statuses are still loading. Try again in a moment.')
        : !teamName ? t(availableStates.length ? 'Choose a status from the team workflow' : 'This team has no status for new issues')
        : t(availableStates.length ? 'Choose a status from the {team} workflow' : '{team} has no status for new issues').replace('{team}', () => teamName))
      return
    }
    submitting.current = true
    setSaving(true)
    setError(undefined)
    // Dismiss the modal for a held write so the workspace wait notice can take over.
    setSubmissionHidden(heldSnapshotWorkspace() === currentWorkspaceKey())
    const session = currentWriteSession()
    let dismissed = false
    try {
      const issue = await onCreate({
        title: cleanTitle,
        teamId,
        description: formTemplate ? templateFormDescription(formTemplate.formFields ?? [], answers) : description?.markdown.trim() ?? '',
        descriptionState: formTemplate ? undefined : description?.documentJSON,
        descriptionData: formTemplate ? undefined : description?.document as Record<string, unknown> | undefined,
        contentState: formTemplate ? undefined : description?.contentState,
        stateId,
        priority,
        estimate,
        assigneeId,
        projectId,
        projectMilestoneId,
        cycleId,
        dueDate,
        labelIds: labelIds.filter(id => availableLabelIds.has(id)),
        templateId,
        recurrence,
        parentId: initialContext?.parentId,
        createMore,
      })
      if (session.aborted) return
      editedSinceCreate.current = edited
      if (!edited()) clearLocalDraft()
      if (initialContext?.related) {
        try { await relateCreatedIssue(issue, initialContext.related, data.workspace.urlKey) }
        catch { if (!session.aborted) toast.error(t('Could not add link')) }
        if (session.aborted) return
      }
      let uploadError: string | undefined
      if (onUpload) await uploadCreatedIssueFiles(files, file => onUpload(issue.id, file), session, t, (message, errors) => {
        uploadError = message
        if (onUploadError) errors.forEach(onUploadError)
        else toast.error(message)
      })
      if (session.aborted) return
      if (serverDraft?.id) {
        try {
          await deleteDraft(serverDraft.id, data.workspace.urlKey, serverDraft.updatedAt ?? '')
          if (session.aborted) return
          await onDraftDeleted?.(serverDraft.id)
        } catch { if (!session.aborted) toast.error(t('Could not discard draft')) }
        if (session.aborted) return
      }
      if (!draftSession.current) return
      setServerDraft(undefined)
      const added = latest.current.files.filter(file => !files.includes(file))
      if (!edited()) resetBody(createMore)
      if (uploadError) setError(uploadError)
      if (edited() || added.length) return setFiles(added)
      if (!createMore) {
        // The receipt ends the composer: remove it now, without the exit animation, and commit that on its own.
        // Closing re-renders the whole app, and the created toast flushes pending default updates synchronously,
        // so the app's close runs as a transition after the composer is gone.
        dismissed = true
        flushSync(() => setSubmissionHidden(true))
        startTransition(() => onOpenChange(false))
      }
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : t('Could not create issue'))
    } finally {
      editedSinceCreate.current = undefined
      submitting.current = false
      if (!dismissed) setSubmissionHidden(false)
      setSaving(false)
    }
  }, [latest, clearLocalDraft, answers, assigneeId, availableLabelIds, availableStates.length, createMore, data, t, initialContext?.parentId, initialContext?.related, cycleId, description, dueDate, estimate, files, formTemplate, formValues, labelIds, onCreate, onDraftDeleted, onOpenChange, onUpload, onUploadError, priority, projectId, projectMilestoneId, recurrence, saving, serverDraft, stateId, teamId, templateId, title])

  const changeOpen = (next: boolean) => {
    if (!next && submitting.current) return
    if (!next && serverDraftId && hasDraftContent) {
      void saveDraft()
      return
    }
    if (!next && hasDraftContent) {
      setConfirmOpen(true)
      return
    }
    onOpenChange(next)
  }

  const addFiles = (event: ChangeEvent<HTMLInputElement>) => {
    const next = Array.from(event.target.files ?? [])
    setFiles(current => [...current, ...next])
    event.target.value = ''
  }

  const returnControl = useRef<string | null>(null)
  const opener = useRef<HTMLElement | null>(null)
  // The portal's close handler outlives its render when another surface covers this draft.
  const suspendedRef = useLatestRef(suspended)
  const focusTitleOnOpen = (event: Event) => {
    const dialog = event.currentTarget
    if (!(dialog instanceof HTMLElement)) return
    event.preventDefault()
    if (!opener.current && document.activeElement instanceof HTMLElement) opener.current = document.activeElement
    const control = returnControl.current
    if (control) {
      const previous = Array.from(dialog.querySelectorAll('button')).find(button => button.getAttribute('aria-label') === control)
      if (previous && !previous.disabled) return previous.focus({ preventScroll: true })
    }
    dialog.focus()
    // Let the draft load, then place the caret only if focus is still on the dialog.
    requestAnimationFrame(() => {
      const editor = titleEditorRef.current
      if (!editor || editor.isDestroyed || document.activeElement !== dialog || dialog.dataset.state === 'closed') return
      editor.view.dispatch(editor.state.tr.setSelection(Selection.atEnd(editor.state.doc)).scrollIntoView())
      editor.view.focus()
    })
  }
  const dialogOpen = open && !finished && !submissionHidden && !suspended
  const createMotionRef = useCreateMotion(dialogOpen);
  const descriptionPreview = <div className={styles.descriptionField} aria-hidden="true"><div className="tiptap description-editor"><p className={description?.markdown ? undefined : 'is-editor-empty'} data-placeholder={t('Add description...')}>{description?.markdown}</p></div></div>
  return <Dialog.Root open={dialogOpen} onOpenChange={changeOpen}>
    {!finished && !submissionHidden && !suspended && <Dialog.Portal>
      <Dialog.Overlay data-flow-motion="backdrop" className={styles.overlay} onPointerDown={() => changeOpen(false)}/>
      <Dialog.Content data-flow-motion="create" ref={createMotionRef} className={styles.dialog} data-expanded={expanded} data-create-issue-dialog="" aria-label="Create issue" onFocusCapture={event => {
          if (event.currentTarget.contains(event.target)) returnControl.current = event.target.getAttribute('aria-label')
        }} onOpenAutoFocus={focusTitleOnOpen} onCloseAutoFocus={event => {
          event.preventDefault()
          if (suspendedRef.current || document.activeElement !== document.body || !opener.current?.isConnected) return
          const buttons = opener.current.matches('[data-header-new-issue]') ? opener.current.closest('header')?.querySelectorAll<HTMLElement>('[data-header-new-issue]') : null
          ;(Array.from(buttons ?? []).find(button => getComputedStyle(button).display !== 'none') ?? opener.current).focus({ preventScroll: true })
        }} onPointerDownOutside={event => event.preventDefault()} onInteractOutside={event => event.preventDefault()} onEscapeKeyDown={event => { if (saving) event.preventDefault() }}>
        <form onSubmit={event => { event.preventDefault(); void submit() }}>
          <header className={styles.header}>
            <PropertyMenu compact label="Team" value={team?.key ?? 'Team'} selectedId={teamId} options={phone?issueTeams(data).map(item=>({id:item.id,label:item.name,keywords:item.key,icon:<TeamIcon team={item}/>,i18nIgnore:true})):teamTreeOptions(data,issueTeams(data))} tree={phone ? false : 'check'} hideSearch={!phone} groupHeading={phone?undefined:'Showing all items'} searchPlaceholder={phone?undefined:t('Move to team…')} trigger={<><TeamIcon team={team}/><span data-i18n-ignore>{team?.key ?? 'Team'}</span></>} triggerClassName={styles.team} ariaLabel="Set team" onChange={id=>{setTeamId(id);setCycleId('');setLabelIds([]);setTemplateId('');setFormValues({})}}/>
            {templateOptions.length > 0 && <PropertyMenu compact label="Template" ariaLabel="Choose a template" searchPlaceholder="Choose a template…" value={selectedTemplate?.name ?? 'Template'} valueIsEntityName={Boolean(selectedTemplate)} selectedId={templateId} triggerClassName={styles.team} trigger={<><TemplateGlyph name="page" size={13}/><span data-i18n-ignore={selectedTemplate ? true : undefined}>{selectedTemplate?.name ?? 'Template'}</span></>} options={[{ id: '', label: 'No template', icon: <TemplateGlyph name="page"/> }, ...templateOptions.map(item => ({ id: item.id, label: item.name, description: item.description, groupLabel: isWorkspaceIssueTemplate(item) ? 'Workspace' : data.teams.find(team => team.id === (item.visibilityTeamId || item.teamId))?.name, icon: <TemplateGlyph name="page"/>, i18nIgnore: true }))]} onChange={id => applyTemplate(id)}/>}
            <span className={styles.breadcrumb}>›</span><Dialog.Title>New issue</Dialog.Title>
            {serverDraftId ? <button type="button" className={styles.saveDraft} data-discard-draft="" aria-label="Discard draft" disabled={saving} onClick={() => setDiscardConfirmOpen(true)}><Trash2/></button> : hasDraftContent && <button type="button" className={styles.saveDraft} aria-label="Save draft" disabled={saving} onClick={() => void saveDraft()}>{saving ? 'Saving...' : 'Save as draft'}</button>}
            <button type="button" className={`${styles.iconButton} ${styles.expandButton}`} aria-label={t(expanded ? 'Collapse' : 'Expand')} aria-expanded={expanded} onClick={() => setExpanded(value => !value)}>{expanded ? <Minimize2/> : <><Maximize2 className={styles.compactGlyph}/><FlowGlyph name="openFullPage" className={styles.desktopGlyph}/></>}</button>
            <Dialog.Close asChild><button type="button" className={styles.iconButton} aria-label={t('Close')}><X className={styles.compactGlyph}/><FlowGlyph name="closeChat" className={styles.desktopGlyph}/></button></Dialog.Close>
          </header>

          <div className={styles.document}>
            <IssueTitleEditor value={title} onChange={setTitle} onEnter={() => editDescription(editor => { if (titleEditorRef.current?.isFocused) focusEditorStart(editor) })} onSubmit={() => void submit()} immediatelyRender className={styles.titleField} editorRef={editor => { titleEditorRef.current = editor }}/>
            {formTemplate
              ? <TemplateFormFill fields={formTemplate.formFields ?? []} values={answers} onChange={(id, value) => setFormValues(current => ({ ...current, [id]: value }))} title={title} onTitle={setTitle} priority={priority} onPriority={setPriority} dueDate={dueDate} onDueDate={setDueDate} invalid={invalidFields}/>
              : descriptionReady
                ? <IssueDescriptionEditor users={data.users} value={description?.markdown ?? ''} state={description?.documentJSON} onChange={setDescription} onSubmit={() => void submit()} className={styles.descriptionField} editorRef={setDescriptionEditor} loadingFallback={descriptionPreview}/>
                : descriptionPreview}
          </div>

          <div className={styles.properties}>
            <div className={styles.propertyGroup}>
            <MiniProperty label="Status" ariaLabel={t('Change status')} phoneSurfaceClassName={styles.statusMenu} valueIsEntityName={!inTriage && state && !isBuiltInWorkflowState(state)} value={inTriage ? TRIAGE_STATUS.name : state?.name ?? 'Status'} selectedId={stateId} icon={inTriage || state ? <StatusIcon state={inTriage || !state ? TRIAGE_STATUS : state}/> : <CircleDashed aria-hidden="true"/>} options={[...availableStates].sort((a,b) => (a.position??0)-(b.position??0)).map((item,index) => ({ id:item.id,label:item.name,i18nIgnore:!isBuiltInWorkflowState(item),color:item.color,icon:phone ? <ComposerStatusGlyph state={item}/> : <StatusIcon state={item}/>,shortcut:index < 5 ? String(index+1) : undefined }))} onChange={pickStatus}/>
            <MiniProperty label="Priority" ariaLabel={t(priority ? 'Change priority' : 'Change priority. No priority is selected')} phoneSurfaceClassName={styles.priorityMenu} value={priority ? priorityNames[priority] : 'Priority'} selectedId={String(priority)} icon={<PriorityIcon priority={priority}/>} options={[0,1,2,3,4].map(item => ({ id:String(item),label:priorityNames[item],icon:<PriorityIcon priority={item}/>,shortcut:String(item) }))} onChange={value => setPriority(Number(value))}/>
            <MiniProperty label="Assignee" ariaLabel={t(assignee ? 'Change assignee' : 'Change assignee. Currently no one is assigned.')} menuContext={phone ? 'Assigned users' : 'New issue'} phoneSurfaceClassName={styles.assigneeMenu} value={assignee?.displayName ?? 'Assignee'} selectedId={assigneeId} icon={assignee ? <Avatar id={assignee.id} name={assignee.displayName}/> : <NoAssigneeIcon/>} options={assigneeMenuOptions(data.users.filter(user => user.active), { teamId, allowAgents: agentsAvailable(data), phoneLayout: phone ? { viewerId: data.viewer.id, assigneeId, locale } : undefined })} searchPlaceholder="Assign to…" onChange={setAssigneeId}/>
            <MiniProperty label="Project" ariaLabel={t('Change project')} value={project?.name ?? 'Project'} valueIsEntityName={Boolean(project)} selectedId={projectId} icon={project ? <ProjectGlyph project={project}/> : <ProjectIcon/>} options={projectOptions} onChange={value => { setProjectId(value); setProjectMilestoneId('') }}/>
            {project && project.milestones.length > 0 && <MiniProperty label="Milestone" value={projectMilestone?.name ?? 'Milestone'} valueIsEntityName={Boolean(projectMilestone)} selectedId={projectMilestoneId} icon={<Diamond size={14}/>} options={[{id:'',label:'No milestone',icon:<Diamond size={14}/>},...project.milestones.map(item => ({id:item.id,label:item.name,icon:<Diamond size={14}/>,i18nIgnore:true}))]} onChange={setProjectMilestoneId}/>}
            {estimateType!=='notUsed'&&<MiniProperty {...estimateMenuProps(estimate, estimateSettings)} value={estimate >= 0 ? estimateShortLabel(estimate, estimateType) : 'Estimate'} ariaLabel={estimate >= 0 ? `Change estimate. Current estimate is ${estimateLabel(estimate, estimateType)}` : 'Change estimate. No estimate is selected'} icon={<EstimateIcon/>} onChange={value=>setEstimate(Number(value))}/>}
            <MiniProperty multiple label="Labels" ariaLabel={t('Change labels')} value={selectedLabels.length ? selectedLabels.map(label => label.name).join(', ') : 'Labels'} selectedIds={labelIds} icon={<LabelIcon/>} groupHeading={phone ? 'Workspace labels' : undefined} searchPlaceholder={phone ? 'Add labels…' : undefined} phoneSurfaceClassName={styles.labelsMenu} options={availableLabels.map(item => ({ id: item.id, label: item.name, color: item.color, description: item.description, issueCount: item.issueCount, scope: item.scope, resourceType: item.resourceType, groupId: item.groupId, groupLabel: item.groupId ? labelGroupNames.get(item.groupId) : undefined, groupColor: item.groupId ? labelGroupColors.get(item.groupId) : undefined }))} onChange={toggleLabel} emptyLabel="Start typing to create a new label" onCreate={onCreateLabel ? async (name, groupId) => { const label = await onCreateLabel(name, groupId); setLabelIds(current => toggleGroupedLabelIds(current, label.id, [...availableLabels, label])) } : undefined}/>
            {(cyclesEnabled || cycle) && <MiniProperty label="Cycle" value={cycle?.name ?? 'Cycle'} valueIsEntityName={Boolean(cycle)} selectedId={cycleId} trigger={cycle ? <><CycleIcon cycle={cycle} nextUpcomingId={nextUpcomingCycleId} progress={cycleIssueProgress(cycle.id)}/><span data-i18n-ignore>{cycle.name}</span></> : <CycleIcon cycle={cycle} nextUpcomingId={nextUpcomingCycleId} progress={0}/>} triggerClassName={cycle ? undefined : `mini-property-trigger ${styles.cycleChip}`} options={[{id:'',label:'No cycle',icon:<CycleIcon noCycle/>},...cycles.map(item=>({id:item.id,label:item.name,icon:<CycleIcon cycle={item} nextUpcomingId={nextUpcomingCycleId} progress={cycleIssueProgress(item.id)}/>,i18nIgnore:true}))]} onChange={pickCycle} ariaLabel="Add to cycle"/>}
            <MoreActions active={open && !linkOpen} dueDate={dueDate} recurrence={recurrence} onDueDateChange={setDueDate} onRecurrenceChange={(value, firstDue) => { setRecurrence(value); if (value && firstDue) setDueDate(firstDue) }} onInsertLink={() => setLinkOpen(true)}/>
            </div>
          </div>

          {(quickSuggestionsLoading || quickSuggestions.length > 0) && <div className={styles.quickSuggestions}>
            <span className={styles.quickSuggestionsLabel}><AiBurstGlyph size={14}/>{t(quickSuggestionsLoading && !quickSuggestions.length ? 'Analyzing…' : 'Quick suggestions')}</span>
            <div>
              {quickSuggestions.length > 1 && <button className={styles.applyAllSuggestions} type="button" onClick={() => quickSuggestions.forEach(applyQuickSuggestion)}>{t('Apply all')}</button>}
              {quickSuggestions.map(suggestion => {
                if (suggestion.type === 'assignee') {
                  const user = data.users.find(item => item.id === suggestion.id)
                  return user ? <button key={`${suggestion.type}-${suggestion.id}`} type="button" onClick={() => applyQuickSuggestion(suggestion)}><Avatar id={user.id} name={user.displayName}/><span data-i18n-ignore>{t('Assign {name}').replace('{name}', () => user.displayName)}</span></button> : null
                }
                if (suggestion.type === 'project') {
                  const item = data.projects.find(project => project.id === suggestion.id)
                  return item ? <button key={`${suggestion.type}-${suggestion.id}`} type="button" onClick={() => applyQuickSuggestion(suggestion)}><ProjectGlyph project={item}/><span data-i18n-ignore>{t('Add to {name}').replace('{name}', () => item.name)}</span></button> : null
                }
                if (suggestion.type === 'label') {
                  const item = availableLabels.find(label => label.id === suggestion.id)
                  return item ? <button key={`${suggestion.type}-${suggestion.id}`} type="button" onClick={() => applyQuickSuggestion(suggestion)}><LabelIcon/><span data-i18n-ignore>{t('Add {name}').replace('{name}', () => item.name)}</span></button> : null
                }
                if (suggestion.type === 'team') {
                  const item = data.teams.find(team => team.id === suggestion.id)
                  return item ? <button key={`${suggestion.type}-${suggestion.id}`} type="button" onClick={() => applyQuickSuggestion(suggestion)}><TeamIcon team={item}/><span data-i18n-ignore>{t('Move to {name}').replace('{name}', () => item.name)}</span></button> : null
                }
                return null
              })}
            </div>
          </div>}

          {files.length > 0 && <div className={styles.attachments}>{files.map((file, index) => <span key={`${file.name}-${index}`}><Paperclip/><span>{file.name}</span><AttachmentRemoveButton label={`Remove ${file.name}`} onClick={() => setFiles(current => current.filter((_, item) => item !== index))}/></span>)}</div>}
          {error && <div className={styles.error} role="alert">{error}</div>}

          <footer className={styles.footer}>
            <button type="button" className={styles.attachButton} aria-label={t('Attach images, files, or videos')} onClick={() => fileRef.current?.click()}><Paperclip className={styles.compactGlyph}/><FlowGlyph name="attach" className={styles.desktopGlyph}/></button>
            <input ref={fileRef} type="file" hidden multiple onChange={addFiles}/>
            <div className={styles.footerActions}>
              <label className={styles.createMore}><Toggle checked={createMore} label="Create more" onChange={setCreateMore}/><span>Create more</span></label>
              <button className={styles.submit} type="submit" disabled={saving}>{saving ? 'Creating…' : 'Create issue'}</button>
            </div>
          </footer>
        </form>
      </Dialog.Content>
      <AddLinkDialog open={linkOpen} issueLabel="new issue" onOpenChange={setLinkOpen} onAdd={(url, label) => {
        editDescription(editor => editor.chain().focus().insertContent(label ? `<a href="${escapeAttribute(url)}">${escapeHtml(label)}</a>` : url).run())
      }}/>
      <DraftConfirmDialog open={confirmOpen} saving={saving} onCancel={() => setConfirmOpen(false)} onDiscard={() => void discardDraft()} onSave={() => void saveDraft()}/>
      <ExistingDraftDiscardDialog open={discardConfirmOpen} saving={saving} onCancel={() => setDiscardConfirmOpen(false)} onDiscard={() => void discardDraft()}/>
    </Dialog.Portal>}
  </Dialog.Root>
}

/** "Discard this draft?" confirmation shared by the issue composers. */
export function ExistingDraftDiscardDialog({ description = 'Your draft will be deleted.', onCancel, onDiscard, open, primary = false, saving = false }: { description?: string; onCancel: () => void; onDiscard: () => void; open: boolean; primary?: boolean; saving?: boolean }) {
  const discardRef = useRef<HTMLButtonElement>(null)
  return <DraftDialogFrame description={description} descriptionId="existing-draft-discard-description" focusRef={discardRef} onCancel={onCancel} open={open} title="Discard this draft?"><div className={styles.confirmActions}><span/><span/><button type="button" disabled={saving} onClick={onCancel}>Cancel</button><button ref={discardRef} type="button" className={primary ? styles.confirmSave : styles.confirmDiscard} disabled={saving} onClick={onDiscard}>Discard</button></div></DraftDialogFrame>
}

function MiniProperty(props: React.ComponentProps<typeof PropertyMenu>) { return <PropertyMenu compact menuContext="New issue" {...props}/> }

/** The due date doubles as a recurring issue's first due date (the reference app's model). */
function MoreActions({ active, dueDate, recurrence, onDueDateChange, onRecurrenceChange, onInsertLink }: { active: boolean; dueDate: string; recurrence: string; onDueDateChange: (date: string) => void; onRecurrenceChange: (value: string, firstDue?: string) => void; onInsertLink: () => void }) {
  const { t, locale } = useI18n()
  const [open, setOpen] = useState(false)
  const [customOpen, setCustomOpen] = useState(false)
  // Without a due date a preset is first due on the date the API would pick
  // (one period from today, or the first matching day from tomorrow), and the
  // chip shows the due date that is actually sent (or that default).
  const firstDueFor = (value: string) => {
    if (dueDate) return dueDate
    const date = defaultRecurrenceFirstDue(value)
    return date ? toDateInput(date) : undefined
  }
  const presetAnchor = dueDate || toDateInput(recurrenceDate())
  const presets = useMemo(() => recurrencePresetOptions(recurrenceDate(presetAnchor), t, locale), [presetAnchor, locale, t])
  const summary = useRecurrenceSummary({ recurrence, dueDate: firstDueFor(recurrence) }, undefined, { firstDue: true })
  const [dateOpen, setDateOpen] = useState(false)
  useEffect(() => {
    if (!active) return
    const shortcut = (event: KeyboardEvent) => {
      // Shift+D inside the title or description is just a capital D.
      const typing = event.target instanceof HTMLElement && (event.target.isContentEditable || event.target.matches('input, textarea, select'))
      if (event.shiftKey && !event.metaKey && !event.ctrlKey && !event.altKey && !typing && event.key.toLowerCase() === 'd') {
        event.preventDefault()
        setOpen(true)
        setDateOpen(true)
      }
      if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 'l') {
        event.preventDefault()
        setOpen(false)
        onInsertLink()
      }
    }
    addEventListener('keydown', shortcut)
    return () => removeEventListener('keydown', shortcut)
  }, [active, onInsertLink])
  return <DropdownMenu.Root open={open} onOpenChange={setOpen}>
    <DropdownMenu.Trigger asChild><button type="button" className={styles.moreButton} aria-label="More actions"><MoreHorizontal/></button></DropdownMenu.Trigger>
    <DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" className={styles.moreMenu} align="start" sideOffset={4} collisionPadding={10}>
      <DropdownMenu.Sub open={dateOpen} onOpenChange={setDateOpen}>
        <DropdownMenu.SubTrigger className={styles.menuItem}><CalendarIcon/><span>Set due date</span><kbd>⇧ D</kbd><ChevronRight/></DropdownMenu.SubTrigger>
        <DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className={styles.dateMenu} sideOffset={3} alignOffset={-5}><DueDateCommand value={dueDate} onCustomOpen={() => { setDateOpen(false); setOpen(false) }} onSelect={async value => onDueDateChange(value)}/></DropdownMenu.SubContent></DropdownMenu.Portal>
      </DropdownMenu.Sub>
      <DropdownMenu.Sub><DropdownMenu.SubTrigger className={styles.menuItem}><Repeat2/><span>{recurrence ? t('Recurring') : t('Make recurring…')}</span><ChevronRight/></DropdownMenu.SubTrigger><DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className={styles.moreMenu} sideOffset={3}>{presets.map(option=><DropdownMenu.CheckboxItem className={styles.menuItem} checked={recurrence===option.value} key={option.value} onCheckedChange={()=>onRecurrenceChange(recurrence===option.value?'':option.value, recurrence===option.value?undefined:firstDueFor(option.value))}><Repeat2/><span>{option.label}</span>{recurrence===option.value&&<span>✓</span>}</DropdownMenu.CheckboxItem>)}<DropdownMenu.Item className={styles.menuItem} onSelect={()=>setCustomOpen(true)}><Repeat2/><span>{t('Custom…')}</span></DropdownMenu.Item>{recurrence&&<DropdownMenu.Item className={styles.menuItem} onSelect={()=>onRecurrenceChange('')}><X/><span>{t('Stop recurring')}</span></DropdownMenu.Item>}</DropdownMenu.SubContent></DropdownMenu.Portal></DropdownMenu.Sub>
      <DropdownMenu.Item className={styles.menuItem} onSelect={onInsertLink}><Link2/><span>Add link…</span><kbd>Ctrl L</kbd></DropdownMenu.Item>
    </DropdownMenu.Content></DropdownMenu.Portal>
    {recurrence && <button type="button" className={styles.recurrenceChip} aria-label={t('Edit recurring schedule')} onClick={() => setCustomOpen(true)}><Repeat2/><span>{summary}</span></button>}
    <RecurrenceDialog open={customOpen} onOpenChange={setCustomOpen} value={recurrence || undefined} dueDate={dueDate || undefined} onSave={(value, nextFirstDue) => { onRecurrenceChange(value, nextFirstDue); setCustomOpen(false) }} onStop={() => { onRecurrenceChange(''); setCustomOpen(false) }}/>
  </DropdownMenu.Root>
}

function AddLinkDialog({ issueLabel, onAdd, onOpenChange, open }: { issueLabel: string; onAdd: (url: string, label: string) => void; onOpenChange: (open: boolean) => void; open: boolean }) {
  const { t } = useI18n()
  const title = t('Add link to {name}').replace('{name}', () => t(issueLabel))
  const [url, setUrl] = useState('')
  const [label, setLabel] = useState('')
  const submitLink = () => {
    const value = url.trim()
    if (!value) return
    onAdd(/^https?:\/\//i.test(value) ? value : `https://${value}`, label.trim())
    setUrl('')
    setLabel('')
    onOpenChange(false)
  }
  return <Dialog.Root open={open} onOpenChange={onOpenChange}>
    <Dialog.Portal>
      <Dialog.Overlay data-flow-motion="backdrop" className={styles.linkOverlay}/>
      <Dialog.Content data-flow-motion="dialog" className={styles.linkDialog} aria-label={title}>
        <Dialog.Title><ExternalLink/><span data-i18n-ignore>{title}</span></Dialog.Title>
        <label><span>URL</span><input autoFocus aria-label="URL" placeholder="https://…" value={url} onChange={event => setUrl(event.target.value)} onKeyDown={event => { if (event.key === 'Enter') { event.preventDefault(); submitLink() } }}/></label>
        <label><span>Title <small>(optional)</small></span><input aria-label="Title (optional)" value={label} onChange={event => setLabel(event.target.value)} onKeyDown={event => { if (event.key === 'Enter') { event.preventDefault(); submitLink() } }}/></label>
        <div><Dialog.Close asChild><button type="button">Cancel</button></Dialog.Close><button type="button" className={styles.addLink} disabled={!url.trim()} onClick={submitLink}>Add link</button></div>
      </Dialog.Content>
    </Dialog.Portal>
  </Dialog.Root>
}

function DraftConfirmDialog({ onCancel, onDiscard, onSave, open, saving }: { onCancel: () => void; onDiscard: () => void; onSave: () => void; open: boolean; saving: boolean }) {
  const saveRef = useRef<HTMLButtonElement>(null)
  return <DraftDialogFrame description="You can finish this issue later from your drafts." descriptionId="draft-confirm-description" savePrompt focusRef={saveRef} onCancel={onCancel} open={open} title="Save to drafts?"><div className={styles.confirmActions}><button type="button" disabled={saving} onClick={onDiscard}>Discard</button><span/><button type="button" disabled={saving} onClick={onCancel}>Cancel</button><button ref={saveRef} type="button" className={styles.confirmSave} disabled={saving} onClick={onSave}>{saving ? 'Saving...' : 'Save'}</button></div></DraftDialogFrame>
}

function DraftDialogFrame({ children, description, descriptionId, savePrompt = false, focusRef, onCancel, open, title }: { children: ReactNode; description: string; descriptionId: string; savePrompt?: boolean; focusRef: RefObject<HTMLButtonElement | null>; onCancel: () => void; open: boolean; title: string }) {
  const previousFocus = useRef<HTMLElement | null>(null)
  return <Dialog.Root open={open} onOpenChange={next => { if (!next) onCancel() }}>
    <Dialog.Portal>
      <Dialog.Overlay data-flow-motion="backdrop" className={styles.confirmOverlay}/>
      <Dialog.Content data-flow-motion="dialog" className={styles.confirmDialog} aria-describedby={descriptionId}
        onOpenAutoFocus={event => {
          event.preventDefault()
          previousFocus.current = document.activeElement instanceof HTMLElement ? document.activeElement : null
          focusRef.current?.focus()
        }}
        onCloseAutoFocus={() => {
          const previous = previousFocus.current
          const composer = previous?.closest('[role="dialog"]')
          // The outer focus trap can select the composer itself while this prompt closes.
          const unclaimed = document.activeElement === document.body || document.activeElement === composer
          if (unclaimed && previous?.isConnected && composer?.getAttribute('data-state') !== 'closed') {
            previous.focus({ preventScroll: true })
          }
        }}
        onEscapeKeyDown={savePrompt ? event => { event.preventDefault(); onCancel() } : undefined}
        onPointerDownOutside={savePrompt ? undefined : event => event.preventDefault()}>
        <Dialog.Title>{title}</Dialog.Title>
        <Dialog.Description id={descriptionId}>{description}</Dialog.Description>
        {children}
      </Dialog.Content>
    </Dialog.Portal>
  </Dialog.Root>
}

function writeStoredDraft(key: string, draft: StoredIssueDraft, retire?: () => void) {
  const value = { ...draft, updatedAt: new Date().toISOString() }
  try {
    const raw = JSON.stringify(value)
    globalThis.localStorage.setItem(key, raw)
    retire?.()
    return { key, clear: draftCleanup(key, undefined, raw) }
  } catch { /* Draft persistence is best-effort in private browsing. */ }
}

function escapeHtml(value: string) { return value.replace(/[&<>"']/g, character => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[character]!) }
function escapeAttribute(value: string) { return escapeHtml(value) }
import { useCreateMotion } from '@/components/ui/motion';
import { TRIAGE_STATUS } from '@/components/triage/triage-model'
import { issueTemplateOwnerTeamId, issueTemplatesForTeam, isWorkspaceIssueTemplate } from '@/lib/issue-templates'
import { TemplateGlyph } from '@/components/settings/template-glyphs'
import { TemplateFormFill } from './template-form-fields'
import { currentFormAnswers, hasFormAnswers, missingRequiredFields, templateFormDescription, type TemplateFormValues } from '@/lib/template-form'

/** Links a newly created issue to the issue it was created from ("Create related"). */
async function relateCreatedIssue(created: Issue, related: NonNullable<MyIssuesCreateContext['related']>, workspace: string) {
  if (related.kind === 'parent') await updateIssue(related.issueId, { parentId: created.id }, workspace)
  else if (related.kind === 'blocked') await createRelation(related.issueId, 'blocks', created.id, workspace)
  else if (related.kind === 'blocking') await createRelation(related.issueId, 'blocked_by', created.id, workspace)
  else await createRelation(related.issueId, 'related', created.id, workspace)
}
