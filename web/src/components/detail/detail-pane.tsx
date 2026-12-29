import { useLabelPreview, useSubscriberPreview } from '@/lib/issue-label-choices'
import { Check, ChevronDown, ExternalLink, GitPullRequest, Link2, Plus, Repeat2, RotateCw, X } from 'lucide-react'
import { CustomerRevenueRowChip, CustomersRowChip } from '@/components/customer/customer-row-properties'
import { currentIssueDisplay } from '@/components/issue-explorer/issue-explorer-model'
import { issueCustomerRowData } from '@/components/issue-explorer/customer-filter'
import * as ContextMenu from '@radix-ui/react-context-menu'
import { IssueAgentTasks, IssueAgentTasksProvider } from '@/components/agent/issue-agent-tasks'
import { useDescriptionSelectionActions } from './description-selection-actions'
import { fetchIssueRecord, setThreadSubscription, updateIssueLinkAttachment, type AttachmentUploadOptions } from '@/lib/api'
import { issueNavigationPage, stepIssueNavigation, type IssueNavigationCursor } from '@/lib/paged-issue-navigation'
import { reloadIssueAfterRevocation } from '@/lib/issue-access-reload'
import { toast } from '@/lib/toast'
import { FlowTooltip } from '@/components/ui/tooltip'
import * as Popover from '@radix-ui/react-popover'
import * as Select from '@radix-ui/react-select'
import type { ActivityEvent, Attachment, BootstrapData, CodeReview, Comment, Cycle, DeployPreview, Issue, IssueLabel, IssueRelationType, IssueUpdateInput, Presence, Project, ProjectMilestone } from '@/types/flow'
import { Button } from '@/components/ui/button'
import { IssueDescriptionEditor } from '@/components/issue/issue-description-editor'
import { PagedActivityTimeline } from '@/components/activity/paged-activity-timeline'
import { ClientEditorProvider } from '@/components/editor/client-editor-provider'
import { resolvedTeamSettings } from '@/lib/team-hierarchy'
import { teamWorkflowStates } from '@/lib/team-workflow'
import type { ActivityHighlightTarget } from '@/components/activity/activity-highlight'
import { Composer } from '@/components/editor/composer'
import { SelectionIssueProvider } from '@/components/editor/selection-issue-provider'
import { Avatar } from '@/components/issue/issue-row'
import { AddReactionIcon, AttachmentIcon, NoAssigneeIcon, StatusIcon } from '@/components/issue/issue-icons'
import { LinkExistingSubIssue } from './link-existing-sub-issue'
import { SimilarIssues } from './similar-issues'
import { TriageHeaderActions } from '@/components/triage/triage-actions'
import { isIssueInTriage } from '@/components/triage/triage-model'
import { SubIssueEditor } from '@/components/issue/sub-issue-editor'
import { RelationPicker } from '@/components/issue/relation-picker'
import { IssueHeader } from '@/components/issue/issue-header'
import { IssueTitleEditor } from '@/components/issue/issue-title-editor'
import { agentsAvailable } from '@/lib/agent-members'
import { AssigneePicker, PriorityPicker, StatusPicker } from '@/components/issue/core-property-pickers'
import { IssueAssigneeProperty } from '@/components/issue/issue-assignee-property'
import { IssueTeamPicker } from '@/components/issue/issue-team-picker'
// coding sessions (track G)
import { useDelegateCodingSession } from '@/components/coding-sessions/coding-session-start'
import { IssueCodingDiffs } from '@/components/coding-sessions/issue-coding-diffs'
import { CyclePicker, EstimatePicker, LabelPicker } from '@/components/issue/label-project-pickers'
import { DetailLabelControl } from '@/components/property/detail-label-control'
import { IssueCustomerRequests } from '@/components/customer/issue-customer-requests'
import './issue-customer-needs.css'
import { IssueProjectPicker } from '@/components/issue/issue-project-picker'
import type { NewProjectDraft } from '@/components/projects-page/new-project-dialog'
import { IssueAttachments, type AttachmentUploadState } from '@/components/issue/issue-attachments'
import { attachmentInBody, descriptionImageSrcs } from '@/components/issue/editor/image-extension'
import { encodeLegacyAttachmentDirectives } from '@/components/issue/editor/legacy-attachment-directives'
import { DueDatePicker } from '@/components/issue/due-date-picker'
import { cycleDueDateOptions } from '@/components/issue/due-date-utils'
import { useCurrentTimeMs } from '@/hooks/use-current-time'
import { PhoneSheetRecordProvider } from '@/components/property/phone-sheet-context'
import { RecurrenceDialog } from '@/components/issue/recurrence-picker'
import { useRecurrenceSummary } from '@/components/issue/use-recurrence-summary'
import { IssueReleasePicker } from '@/components/issue/issue-release-picker'
import { IssueSubscriberPicker } from '@/components/issue/issue-subscriber-picker'
import { useStableCallback } from '@/hooks/use-latest-ref'
import { useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react'
import { keepTitleRecovery, readTitleRecovery, titleRecoveryKey, titleRecoveryOnSave, watchTitleRecovery } from '@/lib/issue-title-recovery'
import type { Editor } from '@tiptap/core'
import { insertImageFiles } from '@/components/issue/editor/image-extension'
import { insertEmbedFiles } from '@/components/issue/editor/file-extension'
import { useIssueAutosave } from '@/components/issue/editor/use-issue-autosave'
import { EmojiPicker, ReactionPills } from '@/components/reactions/emoji-picker'
import type { SubIssueInput } from '@/components/issue/sub-issue-editor'
import { IssueSLAIndicator } from '@/components/issue/issue-sla-indicator'
import type { IssueOptionsActions } from '@/components/issue/issue-options-menu'
import { IssueResources } from './issue-resources'
import { viewerCanEditIssue } from '@/lib/issue-edit-access'
import { labelTeamScopeIds, labelsForResource, labelChoice, subscriberChoice } from '@/lib/labels'
import { useI18n } from '@/i18n/i18n'
import { Toggle } from '@/components/ui/toggle'
import { DisplayIcon, PlusIcon } from '@/components/ui/view-action-icons'
import { SubIssueProgressRing } from '@/components/issue/sub-issue-progress-ring'
import { CheckboxMark } from '@/components/ui/checkbox-mark'
import { TriageIntelligenceSuggestions } from '@/components/issue/triage-intelligence-suggestions'
import './issue-code-reviews.css'
import './issue-history-state.css'
import './issue-properties-rail.css'
import './issue-mobile.css'
import './issue-desktop.css'
import { IssueMobileRelations } from './issue-mobile-properties'
import { IssueActivityContent } from './issue-activity-content'
import { useIssuesById } from '@/components/issue/use-issues-by-id'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { useDesktopLayout } from '@/hooks/use-desktop-layout'
import { IssueRelationSections } from '@/components/issue/issue-relation-sections'
import { useRegisterCommandContext } from '@/components/command/command-context'
import { useFlowHotkeys } from '@/components/ui/menu-shortcuts'
import { issuePath } from '@/lib/app-routes'
import { configuredIssueBranch, copyIssueForWork } from '@/lib/issue-work-actions'
import { issueEverythingMarkdown } from '@/components/issue/issue-options-model'

// An open issue can fall back to the read-only preview while offline.
export { IssueLoadingPreview } from '@/components/issue/issue-loading-preview'

const commentDraftMetadata = { resourceType: 'issue' }

export function DetailPane({issue,data,descriptionFallback,titlePending,comments,activities,historyLoading=false,historyError,onRetryHistory,highlightTarget,presence=[],workspacePresence,full=false,embedded=false,triageView=false,issueOptionsActions,onClose,onNavigateIssue,onNavigateRoot,breadcrumbsCleared,returnPath,navigationTrail,navigationIssueIds,navigationCursor,onUpdate,onIssueUpdated,onDelete,onCreateSubIssue,onCreateProject,onCreateProjectMilestone,onCreateLabel,onReactIssue,onComment,onEditComment,onDeleteComment,onReactComment,onResolveComment,onRelation,onDeleteRelation,onUpload,onDeleteAttachment,onIssueAccessLost}:{issue:Issue;data:BootstrapData;descriptionFallback?:React.ReactNode;titlePending?:boolean;comments:Comment[];activities:ActivityEvent[];historyLoading?:boolean;historyError?:string;onRetryHistory?:()=>void;highlightTarget?:ActivityHighlightTarget;presence?:Presence[];workspacePresence?:Presence[];full?:boolean;embedded?:boolean;/** The reference app's triage issue view beside the triage list: compact header, single column. */triageView?:boolean;issueOptionsActions?:IssueOptionsActions;onClose:()=>void;onExpand?:()=>void;/** `sibling`: J / K stepped through the list (the list stays the origin); otherwise a link drilled into the issue. */onNavigateIssue?:(issue:Issue,options?:{ancestor?:boolean;sibling?:boolean;cursor?:IssueNavigationCursor;ids?:string[]})=>void;onNavigateRoot?:()=>void;returnPath?:string;/** The pages this issue was opened from, oldest first: the header's breadcrumb. */navigationTrail?:string[];/** The issue was reached through its parent link: no breadcrumbs. */breadcrumbsCleared?:boolean;navigationIssueIds?:string[];navigationCursor?:IssueNavigationCursor;onUpdate:(input:IssueUpdateInput)=>Promise<void>;onIssueUpdated?:(issue:Issue)=>void;onDelete:()=>Promise<void>;onCreateSubIssue:(input:SubIssueInput)=>Promise<void>;onCreateProject?:(draft:NewProjectDraft)=>Promise<Project>;onCreateProjectMilestone?:(projectId:string,input:{name:string})=>Promise<ProjectMilestone>;onCreateLabel?:(name:string,groupId?:string)=>Promise<IssueLabel>;onReactIssue:(emoji:string)=>Promise<void>;onComment:(body:string,bodyData?:Record<string,unknown>,parentId?:string,creationKey?:string)=>Promise<void>;onEditComment:(id:string,body:string,bodyData?:Record<string,unknown>)=>Promise<void>;onDeleteComment:(id:string)=>Promise<void>;onReactComment:(id:string,emoji:string)=>Promise<void>;onResolveComment?:(id:string,resolved:boolean)=>Promise<void>;onRelation:(type:IssueRelationType,relatedIssueId:string)=>Promise<void>;onDeleteRelation:(relationId:string)=>Promise<void>;onUpload:(file:File, options?:AttachmentUploadOptions)=>Promise<Attachment|void>;onDeleteAttachment:(attachmentId:string)=>Promise<void>;/** The viewer can no longer open the issue (found when its description editor lost access). */onIssueAccessLost?:(issueId:string)=>void}){
  const display = currentIssueDisplay(issue, data)
  const{t}=useI18n(),phoneLayout=usePhoneLayout(),[subOpen,setSubOpen]=useState(false),[subEditorKey,setSubEditorKey]=useState(0),[linkOpen,setLinkOpen]=useState(false),[subCollapsed,setSubCollapsed]=useState(false),[subSelected,setSubSelected]=useState(new Set<string>()),[subDisplay,setSubDisplay]=useState<SubIssueDisplay>({ordering:'priority',direction:'asc',completed:'all',nested:true,properties:new Set(['status','labels','assignee'])}),[relationType,setRelationType]=useState<IssueRelationType|null>(null),[uploadState,setUploadState]=useState<AttachmentUploadState>()
  const peoplePresence=workspacePresence??presence
  const desktopLayout=useDesktopLayout()
  const deferEditors = phoneLayout && full && !embedded && !triageView
  const [secondaryEditorsReady, setSecondaryEditorsReady] = useState(false)
  useEffect(() => {
    if (!deferEditors || secondaryEditorsReady) return
    // Give the title and properties a frame before initializing the other editors.
    let nextFrame = 0
    const frame = requestAnimationFrame(() => { nextFrame = requestAnimationFrame(() => setSecondaryEditorsReady(true)) })
    return () => { cancelAnimationFrame(frame); cancelAnimationFrame(nextFrame) }
  }, [deferEditors, secondaryEditorsReady])
  const showSecondaryEditors = !deferEditors || secondaryEditorsReady
  const inTriage=isIssueInTriage(issue,data.teamSettings)
  const viewRef=useRef<HTMLElement>(null)
  const canEditIssue=viewerCanEditIssue(issue,data)
  const openProperty=(property:string)=>{const trigger=[...viewRef.current?.querySelectorAll<HTMLButtonElement>(`button[data-property="${property}"]`)??[]].find(button=>button.getClientRects().length>0);trigger?.click()}
  const copyShortcut=(value:string,branch=false)=>{
    const onCopied=()=>toast.success(t('Copied to clipboard'))
    const copied=branch?copyIssueForWork(value,'branch',issue,data,onUpdate,{onCopied}):navigator.clipboard.writeText(value).then(onCopied)
    void copied.catch(()=>toast.error(t('Could not write to clipboard')))}
  useFlowHotkeys({
    A:()=>openProperty('assignee'), S:()=>openProperty('status'), P:()=>openProperty('priority'), L:()=>openProperty('labels'),
    I:()=>{if(!issue.archivedAt)void onUpdate({assigneeId:issue.assignee?.id===data.viewer.id?'':data.viewer.id}).catch(error=>toast.error(error instanceof Error?error.message:t('Could not update issue')))},
    '⇧ E':()=>openProperty('estimate'), '⇧ C':()=>openProperty('cycle'), '⌘ ⇧ M':()=>openProperty('team'),
    '⇧ R':()=>viewRef.current?.querySelector<HTMLElement>('.title-editor[contenteditable="true"]')?.focus(),
    'Ctrl ⇧ I':()=>viewRef.current?.querySelector<HTMLElement>('.description-editor[contenteditable="true"]')?.focus(),
    '⌘ ⇧ O':()=>setSubOpen(true),
    'M then B':()=>setRelationType('blocked_by'), 'M then X':()=>setRelationType('blocks'), 'M then R':()=>setRelationType('related'),
    ...(!inTriage?{'M then M':()=>setRelationType('duplicate')}:{}),
    '⌘ .':()=>copyShortcut(issue.identifier), '⌘ ⇧ ,':()=>copyShortcut(new URL(issuePath(data.workspace.urlKey,issue),location.origin).href),
    '⌘ ⇧ .':()=>copyShortcut(configuredIssueBranch(issue,data),true), '⌘ ⇧ \x27':()=>copyShortcut(issue.title), '⌘ ⌥ C':()=>copyShortcut(issueEverythingMarkdown(issue,new URL(issuePath(data.workspace.urlKey,issue),location.origin).href,data)),
  },desktopLayout&&!embedded,undefined,true)
  useRegisterCommandContext({kind:'issues',source:'detail',issues:[issue],onUpdate,onDelete,onRelation})
  const fileRef=useRef<HTMLInputElement>(null)
  const uploadCommentFile=async(file:File)=>{const attachment=await onUpload(file,{embed:false});if(!attachment?.url)throw new Error('Upload failed');return attachment.url}
  const threadSummariesEnabled=Boolean(resolvedTeamSettings(data.teamSettings,issue.team.id)?.resolvedThreadSummaries)
  const descriptionSelection = useDescriptionSelectionActions(issue, data, onComment, uploadCommentFile)
  const [titleEditor, setTitleEditor] = useState<Editor | null>(null)
  const recoveryKey = titleRecoveryKey(data.viewer.id, data.workspace.id, issue.id)
  const autosave = useIssueAutosave(async input => {
    const clearRecovery = !full && input.title !== undefined ? titleRecoveryOnSave(recoveryKey, input.title) : undefined
    await onUpdate(input)
    clearRecovery?.()
  }, undefined, recoveryKey, () => titleEditor?.getText())
  const { state: saveState, flush, retry } = autosave
  const subIssues=useMemo(()=>flattenSubIssues(issue,data.issues,subDisplay.nested).filter(({issue:child})=>subDisplay.completed==='all'||(child.state.type!=='completed'&&child.state.type!=='canceled')).sort((a,b)=>(subDisplay.ordering==='created'?b.issue.createdAt.localeCompare(a.issue.createdAt):subDisplay.ordering==='updated'?b.issue.updatedAt.localeCompare(a.issue.updatedAt):a.issue.priority-b.issue.priority||a.issue.sortOrder-b.issue.sortOrder)*(subDisplay.direction==='asc'?1:-1)), [issue,data.issues,subDisplay])
  const subCompleted=subIssues.filter(({issue:child})=>child.state.type==='completed'||child.state.type==='canceled').length
  const sequence=navigationIssueIds?.includes(issue.id)?navigationIssueIds:[issue.id]
  const sequenceIndex=Math.max(0,sequence.indexOf(issue.id))
  const navigationPage=issueNavigationPage(navigationCursor,data.workspace.urlKey,issue.id)
  const cursorIndex=navigationCursor?.index??0
  const position=navigationPage?navigationPage.start+cursorIndex+1:sequenceIndex+1
  const navigationRequest=useRef<AbortController | null>(null)
  useEffect(()=>()=>navigationRequest.current?.abort(),[issue.id])
  const navigateIssue=async(direction:'next'|'previous')=>{
    navigationRequest.current?.abort()
    const controller=new AbortController();navigationRequest.current=controller
    try {
      const neighbor=navigationPage&&navigationCursor?await stepIssueNavigation(navigationPage,navigationCursor,direction,controller.signal):undefined
      const id=neighbor?.id??sequence[sequenceIndex+(direction==='next'?1:-1)]
      if(!id||controller.signal.aborted)return
      const next=data.issues.find(item=>item.id===id)??await fetchIssueRecord(id,controller.signal,data.workspace.urlKey)
      if(!controller.signal.aborted)onNavigateIssue?.(next,{sibling:true,cursor:neighbor?.cursor,ids:neighbor?.ids})
    }
    catch(error){if(!controller.signal.aborted)toast.error(error instanceof Error?error.message:'Could not open issue')}
  }
  const openIssue=(target:Issue,options?:{ancestor?:boolean})=>{void flush().then(saved=>{if(saved)onNavigateIssue?.(target,options)})}
  const openChild = useStableCallback(openIssue)
  const subRows = useMemo(() => subIssues.map(({issue:child,depth})=><DetailSubIssueRow child={child} data={data} depth={depth} key={child.id} selected={subSelected.has(child.id)} properties={subDisplay.properties} onOpen={()=>openChild(child)} onSelect={()=>setSubSelected(current=>{const next=new Set(current);if(next.has(child.id))next.delete(child.id);else next.add(child.id);return next})}/>), [subIssues, data, subSelected, subDisplay.properties, openChild])
  const relatedIssues=useIssuesById([issue.parentId,...issue.relations.map(relation=>relation.relatedIssueId)],data)
  const related=(id:string)=>relatedIssues.get(id)
  const parentIssue=issue.parentId?related(issue.parentId):undefined
  const availableStates=teamWorkflowStates(data,issue.team.id)
  const labelScopes=new Set(labelTeamScopeIds(issue.team.id,data.teams,data.teamSettings))
  const availableLabels=labelsForResource(data.labels,'issue',data.labelGroups).filter(label=>!label.scope||label.scope==='Workspace'||labelScopes.has(label.scope))
  const linkedDocuments=data.documents.filter(document=>document.issueId===issue.id&&!document.archivedAt)
  const linkedResources=issue.attachments.filter(attachment=>attachment.contentType==='text/uri-list')
  // A Markdown-only body written before directive URLs were encoded: its raw attachment URLs become file cards again.
  const descriptionMarkdown=encodeLegacyAttachmentDirectives(issue.description ?? '',issue.attachments)
  const inlineImageSrcs=descriptionImageSrcs(descriptionMarkdown,issue.descriptionState,issue.documentContent?.contentData)
  const commentMediaSrcs=comments.reduce((srcs,comment)=>{for(const src of descriptionImageSrcs(comment.body,undefined,comment.bodyData))srcs.add(src);return srcs},new Set<string>())
  const fileAttachments=issue.attachments.filter(attachment=>attachment.contentType!=='text/uri-list'&&!attachmentInBody(inlineImageSrcs,attachment.url)&&!attachmentInBody(commentMediaSrcs,attachment.url))
  const [localCustomerRequests,setLocalCustomerRequests]=useState<import('@/types/flow').CustomerRequest[]>([])
  const customerRequests=data.customerRequests.filter(request=>request.issueId===issue.id)
  const linkedReviews=data.reviews.filter(review=>review.issueIds.includes(issue.id))
  const releasesEnabled=data.workspaceSettings.featureFlags.releases??true
  const estimateType=resolvedTeamSettings(data.teamSettings,issue.team.id)?.estimateType??'notUsed'
  const shownLabels=useLabelPreview(issue.id)(display)
  const toggleLabel=async(id:string)=>{await onUpdate(labelChoice(id,!shownLabels.some(label=>label.id===id))).catch(()=>{})}
  const createLabel=onCreateLabel?async(name:string,groupId?:string)=>{const label=await onCreateLabel(name,groupId);await onUpdate(labelChoice(label.id,true))}:undefined
  const subscriberIds=useSubscriberPreview(issue.id)(issue)
  const toggleSubscriber=async(id:string)=>onUpdate(subscriberChoice(id,!subscriberIds.includes(id))).catch(()=>{})
  // Inbox owns 1/2/3/H there, so the embedded pane shows the buttons without registering shortcuts.
  const triageActions=inTriage?<TriageHeaderActions key={issue.id} issue={issue} data={data} shortcuts={!embedded} onDone={updated=>onIssueUpdated?.(updated)}/>:undefined
  const descriptionEditor=useRef<Editor|null>(null)
  const upload=async(file:File, options?:AttachmentUploadOptions)=>{setUploadState({name:file.name,progress:20,file});try{setUploadState({name:file.name,progress:70,file});const attachment=await onUpload(file, options);setUploadState(undefined);return attachment}catch(error){setUploadState({name:file.name,progress:100,file,error:error instanceof Error?error.message:'Upload failed'});throw error}}
  return <section ref={viewRef} className={`issue-view ${full?'full':''} ${embedded?'issue-view--embedded':''} ${triageView?'issue-view--triage':''}`}>
    {!embedded&&<IssueHeader
      issue={issue} returnPath={returnPath} navigationTrail={navigationTrail} breadcrumbsCleared={breadcrumbsCleared} states={availableStates} presence={presence} saveState={titlePending ? 'saving' : saveState} data={data} activities={activities} issueOptionsActions={issueOptionsActions}
      onRetrySave={()=>void retry()} position={position} total={navigationPage?Math.max(position,navigationPage.total):navigationIssueIds?.includes(issue.id)?sequence.length:0} closable={!full}
      adjacent={navigationPage?{previous:cursorIndex>0||Boolean(navigationPage.previous),next:cursorIndex<navigationPage.ids.length-1||Boolean(navigationPage.next)}:undefined}
      onClose={()=>{void flush().then(saved=>{if(saved)onClose()})}}
      onNavigate={direction=>{void flush().then(saved=>{if(saved)navigateIssue(direction)})}}
      onNavigateIssue={openIssue} onNavigateRoot={onNavigateRoot?()=>{void flush().then(saved=>{if(saved)onNavigateRoot()})}:undefined}
      onUpdate={onUpdate} onDelete={onDelete} onRelation={setRelationType} onDeleteRelation={phoneLayout?undefined:onDeleteRelation}
      triageActions={triageActions}
      variant={triageView?'triage':'page'}
    />}
    <div className="issue-scroll"><div className="issue-layout">
      <IssueAgentTasksProvider key={`${data.workspace.id}:${issue.id}`} issue={issue} data={data} onUpload={uploadCommentFile}><article className="issue-document">
        <IssueTitleSection issue={issue} titlePending={titlePending} deferEditors={deferEditors}
          titleEditor={titleEditor} setTitleEditor={setTitleEditor} recoveryKey={recoveryKey} autosave={autosave}
          beforeProperties={<>
            {parentIssue&&<IssueParentContext parent={parentIssue} issues={data.issues} workspaceKey={data.workspace.urlKey} onOpen={()=>openIssue(parentIssue,{ancestor:true})}/>}
            {embedded&&triageActions&&<div className="issue-triage-embedded-actions"><span>{t('Triage')}</span>{triageActions}</div>}
            {!triageView&&<TriageIntelligenceSuggestions issue={issue} data={data} inTriage={inTriage} onIssueUpdated={onIssueUpdated}/>}
          </>}>
        {(!desktopLayout || embedded || triageView) && <fieldset disabled={Boolean(issue.archivedAt)} className="issue-property-fields"><div className="issue-mobile-properties" aria-label={t('Issue properties')}>
          <StatusPicker value={display.state} states={availableStates} triage={inTriage} onChange={stateId=>onUpdate({stateId})}/>
          <div className="issue-mobile-priority" data-empty={issue.priority===0}><PriorityPicker value={issue.priority} emptyTriggerLabel={t('Priority')} onChange={priority=>onUpdate({priority})}/></div>
          <div className="issue-mobile-assignee" data-empty={!issue.assignee&&!issue.delegate}><AssigneePicker value={display.assignee} delegate={display.delegate} emptyTriggerLabel="Assignee" allowAgents={agentsAvailable(data)} users={data.users} teamId={issue.team.id} hoverContext={{ member: issue.assignee ? data.members.find(item=>item.user.id===issue.assignee?.id) : undefined, online: Boolean(issue.assignee && (issue.assignee.id===data.viewer.id || peoplePresence.some(item=>item.user.id===issue.assignee?.id))), workspaceName: issue.team.name }} onChange={assigneeId=>onUpdate({assigneeId})} onDelegate={delegateId=>onUpdate({delegateId})}/></div>
          <IssueProjectPicker data={data} issue={issue} emptyTriggerLabel="Project" presence={peoplePresence} onCreateMilestone={onCreateProjectMilestone} onCreateProject={onCreateProject} onUpdate={onUpdate}/>
          {estimateType!=='notUsed'&&<EstimatePicker value={issue.estimate} settings={resolvedTeamSettings(data.teamSettings,issue.team.id)} onChange={estimate=>onUpdate({estimate})}/>}
          <DetailLabelControl changeLabelAction="changeLabelAction" host="issue" isArchived={Boolean(issue.archivedAt)} isReadOnly={Boolean(issue.archivedAt)}><LabelPicker summary emptyLabel="Start typing to create a new label" value={shownLabels} labels={availableLabels} labelGroups={data.labelGroups} onToggle={toggleLabel} onCreate={createLabel}/></DetailLabelControl>
          {data.cycleSettings[issue.team.id]?.enabled === true && <CyclePicker valueId={issue.cycleId} cycles={data.cycles} issues={data.issues} data={data} teamId={issue.team.id} onChange={cycleId=>onUpdate({cycleId})}/>}
          <IssueDueDate issue={issue} cycles={data.cycles} onUpdate={onUpdate}/>
          <IssueRecurrenceProperty issue={issue} timeZone={data.teamSettings?.[issue.team.id]?.timezone} onUpdate={onUpdate}/>
          <IssueMobileRelations issue={issue} data={data} activities={activities} onOpenIssue={openIssue}/>
          {releasesEnabled&&data.releases.some(release=>release.issueIds.includes(issue.id))&&<IssueReleasePicker data={data} issue={issue}/>}
        </div></fieldset>}
        </IssueTitleSection>
        {triageView&&<TriageIntelligenceSuggestions issue={issue} data={data} inTriage={inTriage} onIssueUpdated={onIssueUpdated}/>}
        <IssueDescriptionEditor
          editorRef={editor=>{descriptionEditor.current=editor}}
          readOnly={Boolean(issue.archivedAt)||!canEditIssue}
          selectionActions={issue.archivedAt?undefined:descriptionSelection.actions}
          loading={issue.isSummary || !showSecondaryEditors}
          loadingFallback={descriptionFallback}
          users={data.users}
          onInsertImage={async (file, onProgress) => {
            const attachment = await upload(file, { embed: false, onProgress })
            if (!attachment?.url) throw new Error('Upload failed')
            return attachment.url
          }}
          value={descriptionMarkdown}
          state={issue.documentContent?.contentData?JSON.stringify(issue.documentContent.contentData):issue.descriptionState}
          onBlur={()=>void flush()}
          collaboration={{
            workspaceKey:data.workspace.urlKey,
            issueId:issue.id,
            documentId:issue.documentContent?.id??`document_content_${issue.id}`,
            contentState:issue.documentContent?.contentState,
            documentVersion:issue.documentContent?.version??0,
            viewer:data.viewer,
            onPersist:(snapshot,updateIds,expectedVersion)=>onUpdate({description:snapshot.markdown,descriptionState:snapshot.documentJSON,descriptionData:snapshot.document as Record<string,unknown>,contentState:snapshot.contentState,documentUpdateIds:updateIds,expectedDocumentVersion:expectedVersion}),
            onRevoked:()=>void reloadIssueAfterRevocation(issue.id,{onIssueUpdated,onIssueAccessLost}),
          }}
        />
        <div className="document-actions"><EmojiPicker onSelect={onReactIssue}><Button className="issue-document-action" variant="ghost" aria-label="Add reaction"><AddReactionIcon/></Button></EmojiPicker><Button className="issue-document-action" variant="ghost" aria-label="Attach images, files, or videos" onClick={()=>fileRef.current?.click()}><AttachmentIcon/></Button><input ref={fileRef} type="file" multiple hidden onChange={e=>{const picked=Array.from(e.target.files??[]);e.target.value='';const editor=descriptionEditor.current;if(editor&&!issue.archivedAt){const insertAt=()=>editor.state.doc.content.size;for(const file of picked){if(file.type.startsWith('image/'))insertImageFiles(editor.view,[file],editor.storage.image.upload,insertAt());else insertEmbedFiles(editor.view,[file],editor.storage.image.upload,insertAt())}return}void (async()=>{for(const file of picked)await upload(file).catch(()=>undefined)})()}}/></div>
        <ReactionPills reactions={issue.reactions} viewerId={data.viewer.id} onToggle={onReactIssue}/>
        {subIssues.length===0&&<div className="issue-empty-sub-issue-row" style={{position:'relative'}}><ContextMenu.Root><ContextMenu.Trigger asChild><Button className="issue-empty-sub-issue-action" variant="ghost" aria-label="Create new sub-issue" onClick={()=>setSubOpen(true)}><Plus size={16}/><span>Add sub-issues</span></Button></ContextMenu.Trigger><ContextMenu.Portal><ContextMenu.Content data-flow-motion="floating" className="sub-issues-add-menu"><ContextMenu.Item className="sub-issues-add-menu__item" onSelect={()=>setLinkOpen(true)}><Link2 size={16}/><span>{t('Link existing issue as sub-issue…')}</span></ContextMenu.Item><ContextMenu.Item className="sub-issues-add-menu__item" onSelect={()=>setSubOpen(true)}><Plus size={16}/><span>{t('Create new sub-issue')}</span><kbd>⌘ ⇧ O</kbd></ContextMenu.Item></ContextMenu.Content></ContextMenu.Portal></ContextMenu.Root><LinkExistingSubIssue anchorOnly open={linkOpen} onOpenChange={setLinkOpen} parent={issue} data={data} onIssueUpdated={onIssueUpdated}/></div>}
        {subIssues.length>0&&<section className="issue-detail-section flow-sub-issues"><header><button className="sub-issues-collapse" aria-label={t(subCollapsed?'Expand sub-issues section':'Collapse sub-issues section')} aria-expanded={!subCollapsed} onClick={()=>setSubCollapsed(value=>!value)}><SubIssuesCaret phone={phoneLayout}/><span>{t('Sub-issues')}</span></button><span className="sub-issues-progress"><SubIssueProgressRing completed={subCompleted} total={subIssues.length}/><span>{subCompleted}/{subIssues.length}</span></span><span/><SubIssueDisplayMenu value={subDisplay} onChange={setSubDisplay}/><ContextMenu.Root><ContextMenu.Trigger asChild><button className="sub-issues-create" aria-label={t('Create new sub-issue')} onClick={()=>setSubOpen(true)}>{phoneLayout?<PlusIcon/>:<Plus/>}</button></ContextMenu.Trigger><ContextMenu.Portal><ContextMenu.Content data-flow-motion="floating" className="sub-issues-add-menu"><ContextMenu.Item className="sub-issues-add-menu__item" onSelect={()=>setLinkOpen(true)}><Link2 size={16}/><span>{t('Link existing issue as sub-issue…')}</span></ContextMenu.Item><ContextMenu.Item className="sub-issues-add-menu__item" onSelect={()=>setSubOpen(true)}><Plus size={16}/><span>{t('Create new sub-issue')}</span><kbd>⌘ ⇧ O</kbd></ContextMenu.Item></ContextMenu.Content></ContextMenu.Portal></ContextMenu.Root><LinkExistingSubIssue anchorOnly open={linkOpen} onOpenChange={setLinkOpen} parent={issue} data={data} onIssueUpdated={onIssueUpdated}/></header>{!subCollapsed&&<div className="sub-issues-list">{subRows}</div>}</section>}
        {subOpen&&<SubIssueEditor key={subEditorKey} parent={issue} data={data} onCancel={()=>setSubOpen(false)} onCreate={async input=>{await onCreateSubIssue(input);setSubEditorKey(key=>key+1)}}/>}
        {!desktopLayout&&!(inTriage&&data.workspaceSettings.featureFlags?.['triage-intelligence'])&&<SimilarIssues issue={issue} issues={data.issues} workspaceKey={data.workspace.urlKey} onOpen={openIssue} onMarkDuplicate={target=>void onRelation('duplicate',target.id)}/>}
        {linkedReviews.length>0&&<IssueCodeReviews actions={issueOptionsActions} reviews={linkedReviews}/>}
        {(linkedDocuments.length>0||linkedResources.length>0||fileAttachments.length>0)&&<IssueResources documents={linkedDocuments} files={fileAttachments} issueId={issue.id} issueKey={issue.identifier} links={linkedResources} workspaceKey={data.workspace.urlKey} actions={issueOptionsActions} onDeleteLink={onDeleteAttachment} readOnly={!canEditIssue} onEditLink={issue.archivedAt||!canEditIssue?undefined:async(id,input)=>{const saved=await updateIssueLinkAttachment(issue.id,id,input);onIssueUpdated?.({...issue,attachments:issue.attachments.map(item=>item.id===id?saved:item)})}}/>}
        {data.workspaceSettings.featureFlags['customer-requests'] !== false && <IssueCustomerNeedsSection data={data} issueId={issue.id} requests={[...localCustomerRequests, ...customerRequests]} onLocalCreated={request=>setLocalCustomerRequests(current=>[request,...current.filter(item=>item.id!==request.id)])}/>}
        {/* Finished files are listed in Resources (the design reference has no separate grid); this strip shows only an upload in progress or failed. */}
        <IssueAttachments attachments={[]} upload={uploadState} onRetry={upload} onDelete={onDeleteAttachment}/>
        {descriptionSelection.panels}
        {embedded&&phoneLayout&&subIssues.length===0?<div className="flow-inbox-detail__divider" aria-hidden="true" />:null}
        <div className="activity-heading"><span>Activity</span><div><Button className="issue-subscribe-toggle" variant="ghost" size="sm" disabled={Boolean(issue.archivedAt)||issue.assignee?.id===data.viewer.id} title={issue.assignee?.id===data.viewer.id?t('Assignees are subscribed automatically'):undefined} onClick={()=>toggleSubscriber(data.viewer.id)}>{subscriberIds.includes(data.viewer.id)?'Unsubscribe':'Subscribe'}</Button><IssueSubscriberPicker issue={{...issue,subscriberIds}} users={data.users} onToggle={toggleSubscriber}/></div></div>
        {historyLoading&&<div className={full ? "sr-only" : "issue-history-state"} role="status">{t('Loading activity...')}</div>}
        {historyError&&!historyLoading&&<div className="issue-history-state" role="alert"><span>{t('Could not load activity')}: {historyError}</span>{onRetryHistory&&<Button variant="ghost" size="sm" onClick={onRetryHistory}><RotateCw size={14}/>{t('Retry')}</Button>}</div>}
        {/* An issue made from a comment's selection is a sub-issue of this one, in its team and project. */}
        <SelectionIssueProvider value={{ teamId: issue.team.id, projectId: issue.project?.id, parentId: issue.id }}>
        <IssueActivityContent phone={phoneLayout} composer={showSecondaryEditors && <Composer mobileIssue={phoneLayout} drafts={data.drafts} draftMetadata={commentDraftMetadata} draftResourceId={issue.id} draftTitle={issue.title} draftType="comment" onCreateComment={(body,data,key)=>onComment(body,data,undefined,key)} onUpload={uploadCommentFile}/>}><div className="detail-pane__activity"><ClientEditorProvider issueId={issue.id} onUploadFile={onUpload}><PagedActivityTimeline onNewest={onRetryHistory} onAccessLost={onIssueAccessLost} issueId={issue.id} parentId={issue.id} parentType="issue" cursors={data.issueHistoryCursors?.[issue.id]} highlightTarget={highlightTarget} events={activities} comments={comments} viewerId={data.viewer.id} canModerate={data.viewerRole === 'admin' || data.viewerRole === 'owner'} context={phoneLayout ? {...data,issues:[...data.issues,...relatedIssues.values()]} : data} threadSummariesEnabled={threadSummariesEnabled} renderAgentThread={(_comment,controls,threadIds)=><IssueAgentTasks issue={issue} data={data} commentId={threadIds} threadControls={controls} teamId={issue.team.id}/>} renderAgentSession={taskId=><IssueAgentTasks issue={issue} data={data} taskId={taskId} teamId={issue.team.id}/>} onReply={onComment} onEdit={onEditComment} onDelete={onDeleteComment} onReaction={onReactComment} onResolve={onResolveComment} onUpload={uploadCommentFile} threadSubscriptions={data.threadSubscriptions} onThreadSubscription={async (commentId, state) => { await setThreadSubscription(issue.id, commentId, state); toast.success(state === 'muted' ? t('Thread muted') : state ? t('Subscribed to thread') : t('Thread subscription removed')) }}/></ClientEditorProvider></div></IssueActivityContent>
        </SelectionIssueProvider>
      </article></IssueAgentTasksProvider>
      {/* The issue page has no docked agent: the floating chat (⌘J) is the agent, with this issue as context. */}
      {!phoneLayout && !triageView && <fieldset disabled={Boolean(issue.archivedAt)} className="issue-property-fields"><div className="issue-properties-rail">
        <IssueProperties issue={display} data={data} activities={activities} onOpenIssue={openIssue} onDeleteRelation={onDeleteRelation} presence={peoplePresence} releasesEnabled={releasesEnabled} onCreateMilestone={onCreateProjectMilestone} onCreateProject={onCreateProject} onCreateLabel={createLabel} onUpdate={onUpdate} onToggleLabel={toggleLabel}/>
      </div></fieldset>}
    </div></div>
    {relationType&&<RelationPicker open onOpenChange={open=>!open&&setRelationType(null)} type={relationType} issueId={issue.id} issues={data.issues} data={data} onSelect={id=>onRelation(relationType,id)}/>}
  </section>
}

// Keep typing local to the editor and the phone sheet heading. The pane still owns save status and navigation.
function IssueTitleSection({ issue, titlePending, deferEditors, titleEditor, setTitleEditor, recoveryKey, autosave, beforeProperties, children }: {
  issue: Issue
  titlePending?: boolean
  deferEditors: boolean
  titleEditor: Editor | null
  setTitleEditor: (editor: Editor | null) => void
  recoveryKey: string
  autosave: ReturnType<typeof useIssueAutosave>
  beforeProperties: React.ReactNode
  children: React.ReactNode
}) {
  const { t } = useI18n()
  const [title, setTitle] = useState(issue.title)
  const { state: saveState, schedule, flush } = autosave
  const recovered = useSyncExternalStore(watchTitleRecovery, () => readTitleRecovery(recoveryKey))
  useEffect(() => {
    if (recovered === issue.title && !titlePending && saveState !== 'saving') keepTitleRecovery(recoveryKey)
  }, [recovered, issue.title, titlePending, saveState, recoveryKey])
  const[titleSource,setTitleSource]=useState({id:issue.id,title:issue.title})
  const savingTitle = saveState === 'saving' || saveState === 'error'
  if (titleSource.id !== issue.id || (!savingTitle && titleSource.title !== issue.title)) {
    setTitleSource({ id: issue.id, title: issue.title })
    if (!titleEditor?.isFocused || title === titleSource.title) setTitle(issue.title)
  }
  // A conflict can arrive before blur or from the save that blur starts.
  const refusedTitle = recovered === title && title !== issue.title && !titlePending && !savingTitle
  if (refusedTitle && !titleEditor?.isFocused) setTitle(issue.title)
  const blurTitle = () => {
    if (refusedTitle) setTitle(issue.title)
    void flush()
  }
  return <>
    <IssueTitleEditor editorRef={setTitleEditor} immediatelyRender={deferEditors} readOnly={Boolean(issue.archivedAt)} value={title} onChange={value=>{setTitle(value);schedule({title:value})}} onBlur={blurTitle} onEnter={()=>void flush()}/>
    {recovered && recovered !== issue.title && recovered !== title && saveState !== 'saving' && <div role="alert" className="issue-description-save-error">
      <span>{t('Unsaved local changes are available to download.')}</span>
      <a download="issue-title.txt" href={`data:text/plain;charset=utf-8,${encodeURIComponent(recovered)}`}>{t('Download local changes')}</a>
      <button type="button" onClick={() => keepTitleRecovery(recoveryKey)}>{t('Discard changes')}</button>
    </div>}
    {beforeProperties}
    {children && <PhoneSheetRecordProvider value={{ key: issue.identifier, title }}>{children}</PhoneSheetRecordProvider>}
  </>
}

const PREVIEW_STATE_LABEL:Record<DeployPreview['state'],string>={ready:'Ready',building:'Building',pending:'Pending',failed:'Failed',inactive:'Inactive'}
/** The reference app deploy previews: one chip per environment from the linked pull requests. */
export function DeployPreviews({reviews}:{reviews:CodeReview[]}){
  const{t}=useI18n()
  const previews=reviews.flatMap(review=>(review.previews??[]).filter(preview=>preview.state!=='inactive').map(preview=>({preview,review})))
  if(!previews.length)return null
  return <div className="issue-deploy-previews" aria-label={t('Previews')}>{previews.map(({preview,review})=>{const href=preview.state==='ready'?preview.url:preview.logUrl||preview.url;const body=<><span className="issue-deploy-preview__dot" data-state={preview.state} aria-hidden/><span data-i18n-ignore>{preview.environment}</span><small>{t(PREVIEW_STATE_LABEL[preview.state])}</small>{href&&<ExternalLink/>}</>;return <FlowTooltip key={`${review.id}-${preview.id}`} label={`${review.repositoryOwner}/${review.repositoryName} #${review.number}${preview.commitSha?` · ${preview.commitSha.slice(0,7)}`:''}`}>{href?<a className="issue-deploy-preview" data-state={preview.state} href={href} target="_blank" rel="noreferrer">{body}</a>:<span className="issue-deploy-preview" data-state={preview.state} tabIndex={0}>{body}</span>}</FlowTooltip>})}</div>
}

function IssueCodeReviews({actions,reviews}:{actions?:IssueOptionsActions;reviews:CodeReview[]}){
  const { t } = useI18n()
  const[collapsed,setCollapsed]=useState(false)
  return <section className="issue-detail-section issue-code-reviews"><header><button aria-expanded={!collapsed} aria-label={t(collapsed?'Expand pull requests section':'Collapse pull requests section')} onClick={()=>setCollapsed(value=>!value)} type="button"><ChevronDown/><span>Pull requests</span></button><span>{reviews.length}</span></header>{!collapsed&&reviews.map(review=><a className="issue-code-review" href={review.url} key={review.id} rel="noreferrer" target="_blank"><GitPullRequest/><span><strong data-i18n-ignore>{review.title}</strong><small data-i18n-ignore>{review.repositoryOwner}/{review.repositoryName} · #{review.number}</small></span><em data-status={review.status}>{review.status==='inReview'?'In review':review.status[0].toUpperCase()+review.status.slice(1)}</em><ExternalLink className="issue-code-review__external"/><button aria-label={t('Unlink pull request {title}').replace('{title}', () => review.title)} disabled={!actions} onClick={event=>{event.preventDefault();event.stopPropagation();void actions?.unlinkReview(review.id)}} type="button"><X/></button></a>)}{!collapsed&&<DeployPreviews reviews={reviews}/>}</section>
}

type SubIssueProperty='priority'|'sla'|'id'|'status'|'labels'|'milestone'|'cycle'|'dueDate'|'links'|'customers'|'customerRevenue'|'assignee'
type SubIssueDisplay={ordering:'priority'|'created'|'updated';direction:'asc'|'desc';completed:'all'|'none';nested:boolean;properties:Set<SubIssueProperty>}

function flattenSubIssues(parent:Issue,issues:Issue[],nested:boolean){const byId=new Map(issues.map(item=>[item.id,item])),seen=new Set<string>();const result:{issue:Issue;depth:number}[]=[];const visit=(id:string,depth:number)=>{if(seen.has(id))return;seen.add(id);const child=byId.get(id);if(!child||child.archivedAt)return;result.push({issue:child,depth});if(nested)child.subIssueIds.forEach(childId=>visit(childId,depth+1))};parent.subIssueIds.forEach(id=>visit(id,0));return result}

function DetailSubIssueRow({child,data,depth,properties,selected,onOpen,onSelect}:{child:Issue;data:BootstrapData;depth:number;properties:Set<SubIssueProperty>;selected:boolean;onOpen:()=>void;onSelect:()=>void}){
  child = currentIssueDisplay(child, data)
  const labels=child.labels.slice(0,3),cycle=data.cycles.find(item=>item.id===child.cycleId),project=data.projects.find(item=>item.id===child.project?.id),milestone=(project?.milestones??[]).find(item=>item.id===child.projectMilestoneId),sla=data.issueSlas.find(item=>item.issueId===child.id&&item.status!=='removed'),rule=sla?data.slaRules.find(item=>item.id===sla.ruleId):undefined,customerRow=issueCustomerRowData(child.id,data),hasStatus=properties.has('status')
  return <a className="detail-sub-issue-row" data-selected={selected} data-depth={depth} data-has-status={hasStatus} style={{'--sub-depth':depth} as React.CSSProperties} href={`/${data.workspace.urlKey}/issue/${child.identifier}`} onClick={event=>{if((event.target as Element).closest('button,[role=checkbox]')){event.preventDefault();return}event.preventDefault();onOpen()}}><span className="detail-sub-inner"><span className="detail-sub-checkbox" role="checkbox" tabIndex={0} aria-label="Select issue" aria-checked={selected} onClick={event=>{event.preventDefault();event.stopPropagation();onSelect()}} onKeyDown={event=>{if(event.key===' '||event.key==='Enter'){event.preventDefault();onSelect()}}}>{selected&&<CheckboxMark/>}</span>{hasStatus&&<StatusIcon state={child.state} size={14}/>}<span className="detail-sub-title" data-i18n-ignore>{properties.has('id')&&<small>{child.identifier}</small>}{child.title}</span><span className="detail-sub-properties">{properties.has('priority')&&child.priority>0&&<span className="detail-sub-priority">{child.priorityLabel}</span>}{properties.has('sla')&&sla&&<IssueSLAIndicator compact sla={sla} ruleName={rule?.name}/>} {properties.has('labels')&&labels.map(label=><span className="detail-sub-badge" key={label.id}><i style={{background:label.color}}/><b data-i18n-ignore>{label.name}</b></span>)}{properties.has('milestone')&&milestone&&<span className="detail-sub-badge"><b data-i18n-ignore>{milestone.name}</b></span>}{properties.has('cycle')&&cycle&&<span className="detail-sub-badge"><b data-i18n-ignore>{cycle.name}</b></span>}{properties.has('dueDate')&&child.dueDate&&<span className="detail-sub-badge"><b>{child.dueDate.slice(5)}</b></span>}{properties.has('links')&&child.attachments.length>0&&<span className="detail-sub-badge"><Link2/><b>{child.attachments.length}</b></span>}{properties.has('customers')&&customerRow.customerCount>0&&<CustomersRowChip {...customerRow}/>}{properties.has('customerRevenue')&&<CustomerRevenueRowChip customers={customerRow.customers} settings={customerRow.settings}/>}{properties.has('assignee')&&(child.assignee?<Avatar id={child.assignee.id} name={child.assignee.displayName}/>:<NoAssigneeIcon className="detail-sub-unassigned" size={18}/>)}</span></span></a>
}

function SubIssueDisplayMenu({value,onChange}:{value:SubIssueDisplay;onChange:(value:SubIssueDisplay)=>void}){const{t}=useI18n();const toggle=(property:SubIssueProperty)=>{const properties=new Set(value.properties);if(properties.has(property))properties.delete(property);else properties.add(property);onChange({...value,properties})};const names:Record<SubIssueProperty,string>={priority:'Priority',sla:'SLA',id:'ID',status:'Status',labels:'Labels',milestone:'Milestone',cycle:'Cycle',dueDate:'Due date',links:'Links',customers:'Customers',customerRevenue:'Customer revenue',assignee:'Assignee'};return <Popover.Root><Popover.Trigger asChild><button className="sub-issues-display" aria-label={t('Display options')}><DisplayIcon/></button></Popover.Trigger><Popover.Portal><Popover.Content data-flow-motion="floating" className="sub-issues-display-menu" align="end" sideOffset={4}><label><span>{t('Ordering')}</span><span className="sub-issue-order"><SubIssueSelect ariaLabel={t('View ordering')} value={value.ordering} options={[{id:'priority',label:t('Priority')},{id:'created',label:t('Created')},{id:'updated',label:t('Updated')}]} onChange={ordering=>onChange({...value,ordering:ordering as SubIssueDisplay['ordering']})}/><button aria-label={t('Direction')} onClick={()=>onChange({...value,direction:value.direction==='asc'?'desc':'asc'})}>{value.direction==='asc'?'↑':'↓'}</button></span></label><label><span>{t('Completed issues')}</span><SubIssueSelect ariaLabel={t('Completed issues')} value={value.completed} options={[{id:'all',label:t('All')},{id:'none',label:t('None')}]} onChange={completed=>onChange({...value,completed:completed as SubIssueDisplay['completed']})}/></label><label><span>{t('Nested sub-issues')}</span><Toggle checked={value.nested} label={t('Nested sub-issues')} onChange={nested=>onChange({...value,nested})}/></label><h4>{t('Display properties')}</h4><div>{(Object.keys(names) as SubIssueProperty[]).map(property=><button aria-pressed={value.properties.has(property)} key={property} onClick={()=>toggle(property)}>{t(names[property])}</button>)}</div></Popover.Content></Popover.Portal></Popover.Root>}

function SubIssueSelect({ariaLabel,value,options,onChange}:{ariaLabel:string;value:string;options:{id:string;label:string}[];onChange:(value:string)=>void}){return <Select.Root value={value} onValueChange={onChange}><Select.Trigger className="sub-issue-select" aria-label={ariaLabel}><Select.Value/><Select.Icon><ChevronDown/></Select.Icon></Select.Trigger><Select.Portal><Select.Content data-flow-motion="floating" className="sub-issue-select-menu" position="popper" sideOffset={4}><Select.Viewport>{options.map(option=><Select.Item className="sub-issue-select-item" value={option.id} key={option.id}><Select.ItemText>{option.label}</Select.ItemText><Select.ItemIndicator><Check/></Select.ItemIndicator></Select.Item>)}</Select.Viewport></Select.Content></Select.Portal></Select.Root>}

function IssueProperties({issue,data,activities,presence=[],releasesEnabled,onCreateMilestone,onCreateProject,onCreateLabel,onUpdate,onToggleLabel,onOpenIssue,onDeleteRelation}:{issue:Issue;data:BootstrapData;activities:ActivityEvent[];onOpenIssue:(issue:Issue)=>void;onDeleteRelation:(relationId:string)=>Promise<void>;presence?:Presence[];releasesEnabled:boolean;onCreateMilestone?:(projectId:string,input:{name:string})=>Promise<ProjectMilestone>;onCreateProject?:(draft:NewProjectDraft)=>Promise<Project>;onCreateLabel?:(name:string,groupId?:string)=>void|Promise<void>;onUpdate:(i:IssueUpdateInput)=>Promise<void>;onToggleLabel:(id:string)=>Promise<void>}){/* coding sessions (track G): delegating to the Flow agent starts a coding session */const delegateCoding=useDelegateCodingSession(issue,data,onUpdate);const labelScopes=new Set(labelTeamScopeIds(issue.team.id,data.teams,data.teamSettings));const labels=labelsForResource(data.labels,'issue',data.labelGroups).filter(label=>!label.scope||label.scope==='Workspace'||labelScopes.has(label.scope));const sla=data.issueSlas.find(item=>item.issueId===issue.id&&item.status!=='removed');const rule=sla?data.slaRules.find(item=>item.id===sla.ruleId):undefined;const member=issue.assignee?data.members.find(item=>item.user.id===issue.assignee?.id):undefined;const online=Boolean(issue.assignee&&(issue.assignee.id===data.viewer.id||presence.some(item=>item.user.id===issue.assignee?.id)));const estimateType=resolvedTeamSettings(data.teamSettings,issue.team.id)?.estimateType??'notUsed';return <aside className="issue-properties">{/* coding sessions: Diffs › Code changes */}<IssueCodingDiffs issue={issue} data={data}/><h3>Properties</h3><StatusPicker value={issue.state} states={teamWorkflowStates(data,issue.team.id)} triage={isIssueInTriage(issue,data.teamSettings)} hoverHistory={{activities,issueCreatedAt:issue.createdAt,triagedAt:issue.triagedAt}} onChange={stateId=>onUpdate({stateId})}/><IssueTeamProperty issue={issue} data={data} onUpdate={onUpdate}/><PriorityPicker value={issue.priority} onChange={priority=>onUpdate({priority})}/><IssueAssigneeProperty issue={issue} allowAgents={agentsAvailable(data)} users={data.users} teamId={issue.team.id} workspaceKey={data.workspace.urlKey} hoverContext={{member,online,workspaceName:issue.team.name,project:issue.project}} onUpdate={delegateCoding.onUpdate}/>{estimateType!=='notUsed'&&<EstimatePicker value={issue.estimate} settings={resolvedTeamSettings(data.teamSettings,issue.team.id)} onChange={estimate=>onUpdate({estimate})}/>}{delegateCoding.element}{data.cycleSettings[issue.team.id]?.enabled === true && <CyclePicker valueId={issue.cycleId} cycles={data.cycles} issues={data.issues} data={data} teamId={issue.team.id} onChange={cycleId=>onUpdate({cycleId})}/>}{sla&&<PropertyGroup title="SLA"><IssueSLAIndicator sla={sla} ruleName={rule?.name}/></PropertyGroup>}<PropertyGroup title="Labels"><DetailLabelControl changeLabelAction="changeLabelAction" host="issue" isArchived={Boolean(issue.archivedAt)} isReadOnly={Boolean(issue.archivedAt)}><LabelPicker emptyLabel="Start typing to create a new label" inline side="left" alignOffset={-4} surfaceClassName="issue-labels-menu" value={useLabelPreview(issue.id)(issue)} labels={labels} labelGroups={data.labelGroups} onToggle={onToggleLabel} onCreate={onCreateLabel}/></DetailLabelControl></PropertyGroup><IssueProjectPicker grouped data={data} issue={issue} presence={presence} onCreateMilestone={onCreateMilestone} onCreateProject={onCreateProject} onUpdate={onUpdate}/><IssueDueDate issue={issue} cycles={data.cycles} onUpdate={onUpdate}/><IssueRecurrenceProperty issue={issue} timeZone={data.teamSettings?.[issue.team.id]?.timezone} onUpdate={onUpdate}/>{releasesEnabled&&(data.releases.some(release=>release.issueIds.includes(issue.id))||data.releasePipelines.some(pipeline=>pipeline.type==='scheduled'&&pipeline.teamIds.includes(issue.team.id)))&&<IssueReleasePicker grouped data={data} issue={issue}/>}<IssueRelationSections issue={issue} data={data} activities={activities} onOpenIssue={onOpenIssue} onDeleteRelation={onDeleteRelation}/></aside>}
/** The due date appears once the issue has one (set from the issue menu or ⇧D), and stays while this issue is open. */
function IssueDueDate({issue,cycles,onUpdate}:{issue:Issue;cycles:Cycle[];onUpdate:(input:IssueUpdateInput)=>void|Promise<unknown>}){
  const{t}=useI18n(),nowMs=useCurrentTimeMs()
  const[shownFor,setShownFor]=useState<string|undefined>(issue.dueDate?issue.id:undefined)
  if(issue.dueDate&&shownFor!==issue.id)setShownFor(issue.id)
  if(!issue.dueDate&&shownFor!==issue.id)return null
  return <div className="issue-due-date-row"><DueDatePicker value={issue.dueDate??''} allowRemove={!issue.recurrence} extraOptions={cycleDueDateOptions(cycles,issue.team.id,nowMs,t)} triggerClassName="label-project-trigger issue-due-date-trigger" onChange={async dueDate=>{await onUpdate({dueDate})}}/></div>
}
/** The reference app's "Recurring" property: shown while the issue owns a schedule. */
function IssueRecurrenceProperty({issue,timeZone,onUpdate}:{issue:Issue;timeZone?:string;onUpdate:(input:IssueUpdateInput)=>Promise<void>}){
  const [open,setOpen]=useState(false)
  const [busy,setBusy]=useState(false)
  const summary=useRecurrenceSummary(issue,timeZone)
  if(!issue.recurrence)return null
  const save=async(input:IssueUpdateInput)=>{setBusy(true);try{await onUpdate(input);setOpen(false)}finally{setBusy(false)}}
  return <div className="issue-recurrence-row"><button type="button" className="issue-recurrence-trigger" aria-label={summary} title={summary} onClick={()=>setOpen(true)}><Repeat2 size={14} aria-hidden="true"/><span>{summary}</span></button><RecurrenceDialog open={open} onOpenChange={setOpen} busy={busy} value={issue.recurrence} dueDate={issue.dueDate} nextOccurrenceAt={issue.nextOccurrenceAt} timeZone={timeZone} onSave={(recurrence,firstDue)=>save({recurrence,dueDate:firstDue})} onStop={()=>save({recurrence:''})}/></div>
}
function IssueTeamProperty({issue,data,onUpdate}:{issue:Issue;data:BootstrapData;onUpdate:(input:IssueUpdateInput)=>Promise<void>}){
  return <IssueTeamPicker issue={issue} data={data} onUpdate={onUpdate}/>
}
function PropertyGroup({title,children}:{title:string;children:React.ReactNode}){return <section className="property-group"><h4>{title}</h4>{children}</section>}
function IssueParentContext({parent,issues,workspaceKey,onOpen}:{parent:Issue;issues:Issue[];workspaceKey:string;onOpen:()=>void}){const children=parent.subIssueIds.map(id=>issues.find(issue=>issue.id===id)).filter((issue):issue is Issue=>Boolean(issue)&&!issue!.archivedAt),completed=children.filter(issue=>issue.state.type==='completed'||issue.state.type==='canceled').length;return <div className="issue-parent-context"><span>Sub-issue of</span><a href={`/${workspaceKey}/issue/${parent.identifier}`} onClick={event=>{if(event.button!==0||event.metaKey||event.ctrlKey||event.shiftKey||event.altKey)return;event.preventDefault();onOpen()}}><StatusIcon state={parent.state} size={14}/><strong data-i18n-ignore>{parent.identifier}</strong><span data-i18n-ignore>{parent.title}</span></a>{children.length>0&&<button aria-label={`Open sub-issues of ${parent.identifier}`} onClick={onOpen}><SubIssueProgressRing completed={completed} total={children.length}/><span>{completed}/{children.length}</span></button>}</div>}

function IssueCustomerNeedsSection({ data, issueId, requests, onLocalCreated }: {
  data: BootstrapData
  issueId: string
  requests: import('@/types/flow').CustomerRequest[]
  onLocalCreated: (request: import('@/types/flow').CustomerRequest) => void
}) {
  return <IssueCustomerRequests data={data} issueId={issueId} requests={requests} onLocalCreated={onLocalCreated}/>
}

/** Disclosure triangle for the sub-issue header; points right when collapsed. */
function SubIssuesCaret({ phone }: { phone: boolean }) {
  const d = phone
    ? 'M6.75194 10.6239C6.41861 10.8183 6 10.5779 6 10.192V5.80802C6 5.42212 6.41861 5.18169 6.75194 5.37613L10.5096 7.56811C10.8404 7.76105 10.8404 8.23895 10.5096 8.43189L6.75194 10.6239Z'
    : 'M7.00194 10.6239C6.66861 10.8183 6.25 10.5779 6.25 10.192V5.80802C6.25 5.42212 6.66861 5.18169 7.00194 5.37613L10.7596 7.56811C11.0904 7.76105 11.0904 8.23895 10.7596 8.43189L7.00194 10.6239Z'
  return <svg viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d={d}/></svg>
}
