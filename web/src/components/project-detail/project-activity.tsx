import { currentWriteSession } from '@/lib/api-client'
import { Fragment, Suspense, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import * as Dialog from '@radix-ui/react-dialog'
import * as DropdownMenu from '@radix-ui/react-dropdown-menu'
import { Flag, MessageCircle, MoreHorizontal, Paperclip, SmilePlus, Trash2, X } from 'lucide-react'
import { format, formatDistanceToNowStrict } from 'date-fns'
import { toast } from '@/lib/toast'
import type { Editor } from '@tiptap/react'
import { listProjectHistory, uploadProjectCommentAttachment } from '@/lib/api'
import { composerDraftAutosave, linkedDraft, serverDraftId, wasDiscardedDraft } from '@/lib/draft-autosave'
import { useLatestRef } from '@/hooks/use-latest-ref'
import { HealthGlyph } from './health-glyph'
import { healthColor } from './health-color'
import { AgentChatPanel } from '@/lib/route-pages'
import { AgentWriteIcon } from '@/components/agent/agent-icons'
import { useI18n } from '@/i18n/i18n'
import { readComposerDraft, type ComposerDraftType } from '@/lib/composer-drafts'
import { Avatar } from '@/components/issue/issue-row'
import { AttributedAction, ViaApp } from '@/components/ui/via-app'
import { activityActor, attributedActorAvatar, attributedActorName, type ActivityActor } from '@/lib/actor-attribution'
import { coalesceHistoryEntries, describeHistoryEntry } from '@/components/activity/entity-history-model'
import { CalendarIcon, PriorityIcon, ProjectIcon } from '@/components/issue/issue-icons'
import { EmojiPicker, ReactionPills } from '@/components/reactions/emoji-picker'
import { DeleteCommentDialog } from '@/components/activity/activity-timeline'
import { ResolvedComment } from '@/components/activity/resolved-comment'
import { ProjectCommentMenu } from './project-comment-menu'
import { Composer } from '@/components/editor/composer'
import type { ActorBot, AuditLogEntry, Comment, Project, ProjectUpdate, ThreadSubscription, ThreadSubscriptionState, User } from '@/types/flow'
import type { ProjectDetailProps } from './project-detail-types'
import { projectUpdateChanges, type ProjectPropertyChange } from './project-update-changes'
import { PRIORITY_LABELS, PROJECT_HEALTHS } from './project-detail-types'
import { IssueDescriptionEditor } from '@/components/issue/issue-description-editor'
import { MentionTextField } from '@/components/editor/mention-text-field'
import { ActivityComment } from '@/components/activity/rich-comment'
import type { ActivityRef } from '@/components/activity/issue-activity-model'
import { MentionReference } from '@/components/editor/mentions/mention-reference'
import { insertImageFiles } from '@/components/issue/editor/image-extension'
import { insertEmbedFiles } from '@/components/issue/editor/file-extension'
import { ActivityPage } from '@/components/activity/activity-page'
import { partitionAnchoredComments } from '@/components/documents/inline-comments/inline-comments-model'
import { useComposerSelectionActions } from '@/components/editor/selection-issue'
import { IssueAgentTasks } from '@/components/agent/issue-agent-tasks'
import { hasAgentThread, useAgentCommentThreadIds, useAgentThreadMessageCount, type AgentThreadControls } from '@/components/agent/issue-agent-task-context'
import { formatProjectPropertyDate } from './project-detail-helpers'
import { ProjectStartArrowIcon } from './project-overview-icons'
import { getMostRecent, reconcileSelection, selectionFromRoute } from '@/components/activity/entity-activity-update-helper'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { FlowGlyph } from '@/components/ui/menu-glyphs'

export function ProjectActivity({ targetedUpdateId: linkedUpdate, activities, drafts = [], issueData, project, projectUpdates, viewer, viewerRole, users, threadSubscriptions, onCommentProject, onUpdateProjectComment, onDeleteProjectComment, onReactProjectComment, onResolveProjectComment, onProjectCommentThreadSubscription, onCreateIssue, onCommentProjectUpdate, onCreateUpdate, onDeleteUpdate, onReactProjectUpdate, onUpdateProjectUpdate, onUploadProjectUpdateAttachment, onDeleteProjectUpdateAttachment }: ProjectDetailProps) {
  const workspaceId = issueData?.workspace.id
  const [linked] = useState(() => linkedDraft(drafts, project.id, workspaceId, 'comment', 'project_update'))
  const parentDrafts = useMemo(() => ({
    comment: drafts.find(item => item.type === 'comment' && item.resourceId === project.id && (item.metadata?.resourceType ?? 'issue') === 'project' && !wasDiscardedDraft(serverDraftId(item))) ?? readComposerDraft('comment', project.id, workspaceId),
    project_update: drafts.find(item => item.type === 'project_update' && item.resourceId === project.id && !wasDiscardedDraft(serverDraftId(item))) ?? readComposerDraft('project_update', project.id, workspaceId),
    ...(linked && !wasDiscardedDraft(serverDraftId(linked)) && { [linked.type]: linked }),
  }), [drafts, linked, project.id, workspaceId])
  const selectedDraft = linked ?? parentDrafts.comment ?? parentDrafts.project_update
  const [composerMode, setComposerMode] = useState<'comment'|'update'>(() => selectedDraft?.type === 'comment' ? 'comment' : 'update')
  const draftType: ComposerDraftType = composerMode === 'comment' ? 'comment' : 'project_update'
  // One autosave per draft (the comment and the update), shared with any other mount of this project's composer.
  const [draftAutosaves, setDraftAutosaves] = useState(() => ({
    comment: composerDraftAutosave('comment', 'project', project.id, workspaceId, parentDrafts.comment),
    project_update: composerDraftAutosave('project_update', 'project', project.id, workspaceId, parentDrafts.project_update),
  }))
  const initialDraft = draftAutosaves[draftType].latest ?? (draftAutosaves[draftType].hasPendingPost || serverDraftId(selectedDraft) ? undefined : selectedDraft)
  const [body, setBody] = useState(initialDraft?.body ?? '')
  const latestBody = useLatestRef(body)
  const latestDraftType = useLatestRef(draftType)
  const [commentData,setCommentData]=useState<Record<string,unknown>|undefined>(initialDraft?.metadata?.bodyData as Record<string,unknown>|undefined)
  const [health, setHealth] = useState<Project['health']>(typeof initialDraft?.metadata?.health === 'string' ? initialDraft.metadata.health as Project['health'] : project.health === 'noUpdate' ? 'onTrack' : project.health)
  const [saving, setSaving] = useState(false)
  useLayoutEffect(() => {
    const autosave = draftAutosaves[draftType]
    if (saving || body || !autosave.hasPendingPost) return
    const show = (draft: NonNullable<typeof autosave.latest>) => {
      setBody(draft.body)
      setCommentData(draft.metadata?.bodyData as typeof commentData)
      if (draft.metadata?.health) setHealth(draft.metadata.health as Project['health'])
    }
    autosave.restored.add(show)
    return () => { autosave.restored.delete(show) }
  }, [body, draftAutosaves, draftType, saving])
  const [files, setFiles] = useState<File[]>([])
  const fileRef = useRef<HTMLInputElement>(null)
  const [deleteTarget, setDeleteTarget] = useState<ProjectUpdate>()
  const [editing, setEditing] = useState<ProjectUpdate>()
  // Replies live in the same project comment list (parentId) and render
  // inside their root comment's card thread, never as feed entries. Inline
  // threads on the description stay beside it (the reference app leaves them out of Activity).
  const commentThreads = useMemo(() => {
    const comments = partitionAnchoredComments(project.comments ?? []).pageLevel
    const ids = new Set(comments.map(comment => comment.id))
    const replies = new Map<string, Comment[]>()
    for (const comment of comments) {
      if (!comment.parentId || !ids.has(comment.parentId)) continue
      replies.set(comment.parentId, [...(replies.get(comment.parentId) ?? []), comment])
    }
    for (const items of replies.values()) items.sort((a, b) => +new Date(a.createdAt) - +new Date(b.createdAt))
    return { roots: comments.filter(comment => !comment.parentId || !ids.has(comment.parentId)), replies }
  }, [project.comments])
  const feed = useMemo(() => [
    ...projectUpdates.map(update => ({ type: 'update' as const, createdAt: update.createdAt, update })),
    ...commentThreads.roots.map(comment => ({ type: 'comment' as const, createdAt: comment.createdAt, comment })),
  ].sort((a, b) => +new Date(b.createdAt) - +new Date(a.createdAt)), [commentThreads, projectUpdates])
  // Projects created before the creator was recorded keep the lead/viewer fallback.
  const creator = project.creator ?? project.lead ?? viewer
  const { t, locale, formatDate } = useI18n()
  const phone = usePhoneLayout()
  const [editorKey, setEditorKey] = useState(0)
  const [agentOpen, setAgentOpen] = useState(false)
  const [history, setHistory] = useState<AuditLogEntry[]>([])
  const historyVersion = `${project.updatedAt}:${projectUpdates.length}`
  useEffect(() => {
    let active = true
    listProjectHistory(project.id).then(page => { if (active) setHistory(page?.nodes ?? []) }).catch(() => undefined)
    return () => { active = false }
  }, [historyVersion, project.id])
  const updateChanges = useMemo(() => projectUpdateChanges(projectUpdates, history, project.createdAt), [history, project.createdAt, projectUpdates])
  // The phone update composer previews the property changes the next update would carry: everything the
  // project history recorded after its latest update (or after creation when it has none yet).
  const pendingChanges = useMemo(() => {
    const since = projectUpdates.reduce((latest, update) => Math.max(latest, Date.parse(update.createdAt) || 0), Date.parse(project.createdAt) || 0)
    const merged = new Map<string, ProjectPropertyChange>()
    for (const entry of history.filter(item => item.action === 'updated').sort((left, right) => +new Date(left.createdAt) - +new Date(right.createdAt))) {
      if ((Date.parse(entry.createdAt) || 0) <= since) continue
      const changes = entry.metadata?.changes
      if (!Array.isArray(changes)) continue
      for (const change of changes) {
        if (!change || typeof change !== 'object' || typeof (change as ProjectPropertyChange).field !== 'string') continue
        const item = change as ProjectPropertyChange
        const previous = merged.get(item.field)
        merged.set(item.field, { field: item.field, from: previous ? previous.from : String(item.from ?? ''), to: String(item.to ?? '') })
      }
    }
    return [...merged.values()].filter(change => change.from !== change.to)
  }, [history, project.createdAt, projectUpdates])
  const diffValue = (field: string, value: string) => {
    if (field === 'priority') {
      const index = PRIORITY_LABELS.findIndex(label => label.toLowerCase() === value.toLowerCase())
      return <><PriorityIcon priority={index < 0 ? 0 : index} size={16}/><span>{t(value || 'No priority')}</span></>
    }
    if (field === 'startDate' || field === 'targetDate') return formatProjectPropertyDate(value, undefined, '', locale, formatDate)
    return value
  }
  const hasContent = Boolean(body.trim()) || files.length > 0
  const composerEditorRef = useRef<Editor | null>(null)
  const setComposerEditor = useCallback((editor: Editor | null) => { composerEditorRef.current = editor }, [])
  // Selecting text in the composer offers "Create issue from selection" (in this project) and "Ask agent".
  const composerSelectionActions = useComposerSelectionActions()
  const [pendingUploads, setPendingUploads] = useState(0)
  // Inline media (paperclip, paste, and drop) uploads through the project so the
  // returned URL can be embedded directly in the comment or update body.
  const uploadInlineMedia = useCallback(async (file: File) => {
    setPendingUploads(count => count + 1)
    try {
      const attachment = await uploadProjectCommentAttachment(project.id, file)
      if (!attachment?.url) throw new Error('Upload failed')
      return attachment.url
    } catch (error) {
      toast.error(t('Could not upload file'), { description: error instanceof Error ? error.message : undefined })
      throw error
    } finally { setPendingUploads(count => Math.max(0, count - 1)) }
  }, [project.id, t])
  const insertComposerFiles = (picked: File[]) => {
    const view = composerEditorRef.current?.view
    if (!view || !picked.length) return
    const images = picked.filter(file => file.type.startsWith('image/'))
    const rest = picked.filter(file => !file.type.startsWith('image/'))
    if (images.length) insertImageFiles(view, images, uploadInlineMedia)
    if (rest.length) insertEmbedFiles(view, rest, uploadInlineMedia)
    composerEditorRef.current?.commands.focus()
  }
  // Like the reference app, an agent mentioned in a project comment or an update's comment answers inside that thread.
  const renderAgentThread = issueData ? (threadIds: string[], controls?: AgentThreadControls) => <IssueAgentTasks commentId={threadIds} data={issueData} issue={{ id: project.id }} onUpload={uploadInlineMedia} resourceType="project" teamId={project.teamIds?.[0]} threadControls={controls}/> : undefined
  const propertyEvents = useMemo(() => buildProjectEvents(activities, { actor: creator, botActor: project.botActor, createdAt: project.createdAt, color: project.color }, history, users, t, locale), [activities, creator, project.botActor, project.createdAt, project.color, history, users, t, locale])
  const activityFeed = useMemo(() => [
    ...feed,
    ...(phone ? propertyEvents.map(event => ({ type: 'property' as const, createdAt: event.time, event })) : []),
  ].sort((a, b) => +new Date(b.createdAt) - +new Date(a.createdAt)), [feed, phone, propertyEvents])

  const input = useMemo(() => ({ type: draftType, resourceId: project.id, title: project.name, body, metadata: { resourceType: 'project', health, bodyData: composerMode === 'comment' ? commentData : undefined } }), [body, commentData, composerMode, draftType, health, project.id, project.name])
  const posting = useRef<{ edit: typeof input; submitted: string; owner: AbortSignal } | null>(null)
  useEffect(() => {
    if (posting.current?.edit.type === draftType) { posting.current.edit = input; return }
    const autosave = draftAutosaves[draftType]
    if (body.trim()) autosave.schedule({ ...input, body: body.trim() })
    else if (autosave.latest?.body.trim()) autosave.schedule(null)
  }, [body, draftAutosaves, draftType, input, saving])
  // Leaving the project saves what is still waiting for the autosave delay.
  const draftAutosavesRef = useLatestRef(draftAutosaves)
  const savePostEdit = useCallback(() => {
    const pending = posting.current
    posting.current = null
    if (!pending || pending.owner.aborted) return
    const { edit, submitted } = pending
    if (edit.body !== submitted && edit.body.trim()) draftAutosavesRef.current[edit.type].schedule({ ...edit, body: edit.body.trim() })
  }, [draftAutosavesRef])
  useEffect(() => () => { savePostEdit(); draftAutosavesRef.current.comment.flush(); draftAutosavesRef.current.project_update.flush() }, [draftAutosavesRef, project.id, savePostEdit])

  const switchComposerMode = (next: 'comment' | 'update') => {
    if (next === composerMode) return
    const nextType: ComposerDraftType = next === 'comment' ? 'comment' : 'project_update'
    const selected = parentDrafts[nextType]
    const revision = linked && selected === linked && drafts.find(item =>
      item.id === linked.linkedId && item.type === nextType && item.resourceId === project.id)
    const saved = revision ? { ...revision, linkedId: linked.linkedId } : selected
    const pending = posting.current?.edit.type === nextType ? posting.current.edit : undefined
    const autosave = pending ? draftAutosaves[nextType] : composerDraftAutosave(nextType, 'project', project.id, workspaceId, saved)
    if (autosave !== draftAutosaves[nextType]) setDraftAutosaves(current => ({ ...current, [nextType]: autosave }))
    const nextDraft = pending ?? autosave.latest ?? (autosave.hasPendingPost || serverDraftId(saved) ? undefined : readComposerDraft(nextType, project.id, workspaceId))
    setComposerMode(next)
    setEditorKey(key => key + 1)
    setBody(nextDraft?.body ?? '')
    setCommentData(nextDraft?.metadata?.bodyData as Record<string,unknown>|undefined)
    if (typeof nextDraft?.metadata?.health === 'string') setHealth(nextDraft.metadata.health as Project['health'])
  }

  const submit = async () => {
    if (!body.trim() || saving || pendingUploads > 0) return
    const owner = currentWriteSession()
    setSaving(true)
    posting.current = { edit: input, submitted: body, owner }
    const savedType = draftType
    // The draft leaves with the post: deleted after any save it has in flight, or handed back if the post fails.
    const sentDraft = draftAutosaves[savedType].detach()
    try {
      if (composerMode === 'comment') await sentDraft.trackPost(body.trim(), onCommentProject(project.id, body.trim(), commentData))
      else {
        const update = await sentDraft.trackPost(body.trim(), onCreateUpdate(project.id, { body: body.trim(), health }))
        for (let i = 0; i < files.length && !owner.aborted; i++) await onUploadProjectUpdateAttachment(project.id, update.id, files[i]).catch(() => undefined)
      }
      if (owner.aborted) return
      if (savedType === 'project_update') setFiles(current => current.filter(file => !files.includes(file)))
      if (latestDraftType.current !== savedType || latestBody.current !== body) return
      setBody('')
      setCommentData(undefined)
      setEditorKey(key => key + 1)
    } catch (error) {
      sentDraft.restore()
      toast.error('Could not post to project', { description: error instanceof Error ? error.message : undefined })
    }
    finally {
      savePostEdit()
      setSaving(false)
    }
  }

  const cancel = () => {
    const local = readComposerDraft(draftType, project.id, workspaceId)
    if (local && !serverDraftId(local) && !draftAutosaves[draftType].draftId) draftAutosaves[draftType].hooks.cleared?.()
    void draftAutosaves[draftType].discard()
    setBody('')
    setCommentData(undefined)
    setFiles([])
    setEditorKey(key => key + 1)
  }

  const targetedUpdateId = linkedUpdate ?? (typeof window !== 'undefined' ? new URLSearchParams(window.location.search).get('updateId') ?? undefined : undefined)
  const updateRefs = projectUpdates.map(update => ({ id: update.id, createdAt: update.createdAt }))
  const selectionState = reconcileSelection(
    selectionFromRoute(targetedUpdateId, `project:${project.id}`),
    { boundaryKey: `project:${project.id}`, targetedUpdateId, requestsDifferentActivityTarget: Boolean(targetedUpdateId) },
    updateRefs,
  )
  const initialUpdateId = selectionState.selection?.id ?? getMostRecent(updateRefs)?.id

  return <ActivityPage entityId={project.id} entityType="project" hideHeader initialUpdateId={initialUpdateId}>
    <div className="project-activity">
    <section className="project-activity__composer" data-mode={composerMode}>
      <header><div aria-label="Post type" role="tablist"><button aria-selected={composerMode === 'comment'} onClick={() => switchComposerMode('comment')} role="tab" type="button">Comment</button><button aria-selected={composerMode === 'update'} onClick={() => switchComposerMode('update')} role="tab" type="button">Update</button></div>{composerMode === 'update' && <DropdownMenu.Root><DropdownMenu.Trigger asChild><button className={`project-activity__health is-${health}`} type="button"><HealthGlyph health={health}/><span>{healthLabel(health)}</span></button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" align="start" className="project-detail-page__menu project-activity__health-menu" sideOffset={4}>{PROJECT_HEALTHS.slice(0, 3).map(option => <DropdownMenu.Item aria-checked={health === option.id} key={option.id} onSelect={() => setHealth(option.id)}><span className={`project-activity__health-glyph is-${option.id}`}><HealthGlyph health={option.id}/></span><span>{option.label}</span></DropdownMenu.Item>)}</DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root>}</header>
      <IssueDescriptionEditor className="project-activity__editor" key={`${composerMode}:${editorKey}`} users={users} ariaLabel={composerMode === 'comment' ? 'Project comment' : 'Project update'} value={body} state={composerMode === 'comment' && commentData ? JSON.stringify(commentData) : undefined} placeholder={composerMode === 'comment' ? '' : 'Write a project update…'} editorRef={setComposerEditor} selectionActions={composerSelectionActions} onInsertImage={uploadInlineMedia} onSubmit={() => void submit()} onChange={snapshot=>{setBody(snapshot.markdown);if(composerMode==='comment')setCommentData(snapshot.document as Record<string,unknown>)}}/>
      {phone && composerMode === 'update' && pendingChanges.length > 0 && <div aria-label={t('Changes since last update')} className="project-activity__diff">
        {pendingChanges.map(change => <div className="project-activity__diff-row" data-field={change.field} key={change.field}>
          <span className="project-activity__diff-label">{t(PROPERTY_LABELS[change.field] ?? change.field)}</span>
          <span className="project-activity__diff-value">
            {change.from || change.field === 'priority'
              ? <><span className="project-activity__diff-from">{diffValue(change.field, change.from)}</span><ProjectStartArrowIcon className="project-activity__diff-arrow"/><span className="project-activity__diff-to">{diffValue(change.field, change.to)}</span></>
              : <span className="project-activity__diff-to"><span className="project-activity__diff-prefix">{t('set to')}</span>{diffValue(change.field, change.to)}</span>}
          </span>
        </div>)}
      </div>}
      {files.length>0&&<div className="project-activity__files">{files.map((file,index)=><span key={`${file.name}-${index}`}><Paperclip size={12}/>{file.name}<button aria-label={`Remove ${file.name}`} onClick={()=>setFiles(current=>current.filter((_,item)=>item!==index))}><X size={11}/></button></span>)}</div>}
      <footer>{composerMode === 'update' && !phone ? <button className="project-activity__agent" onClick={() => setAgentOpen(true)} type="button"><AgentWriteIcon size={14}/>Write with Agent</button> : <span/>}<div><button aria-label="Attach images, files, or videos" className="project-activity__attach" onClick={()=>fileRef.current?.click()} type="button">{phone ? <FlowGlyph name="attach" size={14}/> : <Paperclip size={14}/>}</button><input ref={fileRef} hidden multiple type="file" onChange={event=>{const picked=Array.from(event.target.files??[]);if(composerMode==='comment')insertComposerFiles(picked);else setFiles(current=>[...current,...picked]);event.target.value=''}}/>{hasContent && <button className="project-activity__cancel" disabled={saving} onClick={cancel} type="button">Cancel</button>}<button className={hasContent ? 'is-submit is-primary' : 'is-submit'} disabled={!body.trim() || saving || pendingUploads > 0} onClick={() => void submit()} type="button">{saving ? 'Posting…' : composerMode === 'update' ? 'Post update' : 'Comment'}</button></div></footer>
    </section>
    {agentOpen && <Suspense fallback={null}><AgentChatPanel autoSubmit draftFence="update" draftCard={{ context: project.name, icon: <span className="project-activity__draft-health" style={{ color: healthColor(health) }}><HealthGlyph health={health}/></span>, title: 'Update draft', current: body }} initialPrompt={`${t('Help me write an update for this project:')} ${project.name}`} issues={[]} open onClose={() => setAgentOpen(false)} onDraft={draft => { setComposerMode('update'); setBody(draft); setCommentData(undefined); setEditorKey(key => key + 1) }} pageContext={{ type: 'project', id: project.id, label: project.name }}/></Suspense>}

    <div className="project-activity__feed">
      {activityFeed.map((item, index) => {
        const month = monthKey(item.createdAt)
        const previousMonth = index > 0 ? monthKey(activityFeed[index - 1].createdAt) : ''
        return <Fragment key={item.type === 'update' ? item.update.id : item.type === 'comment' ? item.comment.id : item.event.id}>
          {month && month !== previousMonth && <div className="project-activity__month"><span>{monthLabel(item.createdAt, locale)}</span></div>}
          {item.type === 'property' ? <PropertyEvent actor={item.event.actor} created={item.event.id === 'project-created'} icon={item.event.icon} reference={item.event.reference} text={item.event.text} time={item.event.time}/> : item.type === 'update' ? <UpdateEntry renderAgentThread={renderAgentThread} onComment={(body, bodyData) => onCommentProjectUpdate(project.id, item.update.id, body, bodyData)} onDelete={() => setDeleteTarget(item.update)} onDeleteAttachment={attachmentId=>onDeleteProjectUpdateAttachment(project.id,item.update.id,attachmentId)} onEdit={() => setEditing(item.update)} onReact={emoji => onReactProjectUpdate(project.id, item.update.id, emoji)} update={item.update} changes={updateChanges.get(item.update.id) ?? []} viewerId={viewer.id}/> : <ProjectCommentCard canModerate={viewerRole === 'admin' || viewerRole === 'owner'} comment={item.comment} renderAgentThread={renderAgentThread} replies={commentThreads.replies.get(item.comment.id) ?? []} threadState={threadSubscriptions?.find(entry => entry.projectId === project.id && entry.commentId === item.comment.id && entry.userId === viewer.id)?.state ?? null} users={users} viewerId={viewer.id} onNewIssue={comment => onCreateIssue(project.id, undefined, { description: comment.body })} onResolve={(commentId, resolved) => onResolveProjectComment(project.id, commentId, resolved)} onThreadSubscription={(commentId, state) => onProjectCommentThreadSubscription(project.id, commentId, state)} onDelete={commentId => onDeleteProjectComment(project.id, commentId)} onEdit={(commentId, body, bodyData) => onUpdateProjectComment(project.id, commentId, body, bodyData)} onReact={(commentId, emoji) => onReactProjectComment(project.id, commentId, emoji)} onReply={(body, bodyData) => onCommentProject(project.id, body, bodyData, item.comment.id)} onUpload={uploadInlineMedia}/>}
        </Fragment>
      })}
      {!phone && propertyEvents.map(event => <PropertyEvent actor={event.actor} created={event.id === 'project-created'} icon={event.icon} key={event.id} reference={event.reference} text={event.text} time={event.time}/>)}
    </div>
    {phone && composerMode === 'update' && <div className="project-activity__tools"><button className="project-activity__agent" onClick={() => setAgentOpen(true)} type="button"><AgentWriteIcon size={14}/>{t('Write with Agent')}</button></div>}

    <Dialog.Root onOpenChange={open => { if (!open) setDeleteTarget(undefined) }} open={Boolean(deleteTarget)}><Dialog.Portal><Dialog.Overlay data-flow-motion="backdrop" className="project-detail-page__dialog-overlay"/><Dialog.Content data-flow-motion="dialog" aria-describedby={undefined} className="project-detail-page__delete-dialog project-activity__delete-dialog"><Dialog.Title>Delete this project update?</Dialog.Title><footer><Dialog.Close asChild><button type="button">Cancel</button></Dialog.Close><button autoFocus className="is-danger" onClick={() => deleteTarget && void onDeleteUpdate(project.id, deleteTarget.id).then(() => setDeleteTarget(undefined))} type="button">Delete</button></footer></Dialog.Content></Dialog.Portal></Dialog.Root>
    <EditUpdateDialog key={editing?.id ?? 'edit-closed'} onOpenChange={open => { if (!open) setEditing(undefined) }} open={Boolean(editing)} update={editing} onSave={async (updateId, input) => { await onUpdateProjectUpdate(project.id, updateId, input) }}/>
  </div>
  </ActivityPage>
}

function UpdateEntry({ changes, onComment, onDelete, onDeleteAttachment, onEdit, onReact, renderAgentThread, update, viewerId }: { changes: ProjectPropertyChange[]; onComment: (body: string, bodyData?: Record<string, unknown>) => Promise<ProjectUpdate>; onDelete: () => void; onDeleteAttachment: (attachmentId:string)=>Promise<ProjectUpdate>; onEdit: () => void; onReact: (emoji: string) => Promise<ProjectUpdate>; renderAgentThread?: (threadIds: string[]) => ReactNode; update: ProjectUpdate; viewerId: string }) {
  const [commentsOpen, setCommentsOpen] = useState(false)
  const [draft, setDraft] = useState<{ comment: string; data?: Record<string, unknown> }>({ comment: '' })
  const { comment } = draft
  const postComment = () => {
    if (comment.trim()) void onComment(comment.trim(), draft.data).then(() => {
      setDraft(current => current.comment === comment ? { comment: '' } : current)
    })
  }
  const composerSelectionActions = useComposerSelectionActions()
  // An agent mentioned in the update's comments answers in this thread; its replies count as the thread's comments.
  const agentThreads = useAgentCommentThreadIds()
  const threadIds = (update.comments ?? []).map(item => item.id)
  const agentThread = Boolean(renderAgentThread) && hasAgentThread(agentThreads, threadIds)
  const commentCount = (update.comments?.length ?? 0) + useAgentThreadMessageCount(agentThread ? threadIds : NO_IDS)
  return <article className="project-activity__update" data-update-id={update.id}><header><span className={`project-activity__update-health is-${update.health}`}><HealthGlyph health={update.health}/>{healthLabel(update.health)}</span><Avatar id={update.user.id} name={update.user.displayName}/><strong>{update.user.displayName}</strong><time>{formatDistanceToNowStrict(new Date(update.createdAt), { addSuffix: true })}</time><DropdownMenu.Root><DropdownMenu.Trigger asChild><button aria-label="Open update menu" type="button"><MoreHorizontal size={14}/></button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" align="end" className="project-detail-page__menu" sideOffset={4}><DropdownMenu.Item onSelect={onEdit}><span>Edit</span></DropdownMenu.Item><DropdownMenu.Item className="is-danger" onSelect={onDelete}><Trash2 size={14}/><span>Delete</span></DropdownMenu.Item></DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root></header><div className="project-activity__rich"><ActivityComment body={update.body} data={update.bodyData}/></div>{changes.length > 0 && <ul aria-label="Changes since last update" className="project-activity__changes">{changes.map(change => <li key={change.field}><span>{PROPERTY_LABELS[change.field] ?? change.field}</span><span>{formatPropertyValue(change.field, change.from)}</span><span aria-hidden="true">→</span><span>{formatPropertyValue(change.field, change.to)}</span></li>)}</ul>}{update.attachments?.length>0&&<div className="project-activity__attachments">{update.attachments.map(attachment=><span key={attachment.id}><a href={attachment.url} target="_blank" rel="noreferrer"><Paperclip size={12}/>{attachment.title||'Attachment'}</a><button aria-label={`Remove ${attachment.title||'attachment'}`} onClick={()=>void onDeleteAttachment(attachment.id)}><X size={11}/></button></span>)}</div>}
    <div className="project-activity__reactions">{Object.entries(update.reactions ?? {}).map(([emoji, users]) => <button aria-pressed={users.includes(viewerId)} key={emoji} onClick={() => void onReact(emoji)} type="button">{emoji} {users.length}</button>)}</div>
    <footer><button aria-label={`${commentCount} comments`} onClick={() => setCommentsOpen(value => !value)} type="button"><MessageCircle size={13}/>{commentCount || null}</button><EmojiPicker onSelect={async emoji => { await onReact(emoji) }}><button aria-label="Add reaction" type="button"><SmilePlus size={13}/></button></EmojiPicker></footer>
    {commentsOpen && <div className="project-activity__comments">{(update.comments ?? []).map(item => <CommentEntry comment={item} key={item.id}/>)}{agentThread && renderAgentThread ? renderAgentThread(threadIds) : <div className="project-activity__comment-box"><Avatar id={viewerId} name="You"/><MentionTextField ariaLabel="Add comment" selectionActions={composerSelectionActions} onChange={(comment, snapshot) => setDraft({ comment, data: snapshot.document as Record<string, unknown> | undefined })} onSubmit={postComment} placeholder="Leave a comment…" value={comment}/><button disabled={!comment.trim()} onClick={postComment} type="button">Comment</button></div>}</div>}
  </article>
}

/** Month bucket for the phone activity feed's group headings. */
function monthKey(value: string) {
  const at = new Date(value)
  return Number.isNaN(+at) ? '' : `${at.getFullYear()}-${at.getMonth()}`
}

function monthLabel(value: string, locale: string) {
  const at = new Date(value)
  return Number.isNaN(+at) ? '' : new Intl.DateTimeFormat(locale, { month: 'long' }).format(at)
}

/** The reference app's compact comment timestamp: "just now", "8min ago", "2h ago", "3d ago", then a date. */
function commentTimeLabel(value: string, locale: string, now = Date.now()) {
  const at = new Date(value)
  if (Number.isNaN(+at)) return ''
  const zh = locale === 'zh-CN'
  const seconds = Math.max(0, (now - +at) / 1000)
  if (seconds < 60) return zh ? '刚刚' : 'just now'
  if (seconds < 604800) {
    const [size, unit, short] = seconds < 3600 ? [60, 'minute', 'min'] as const : seconds < 86400 ? [3600, 'hour', 'h'] as const : [86400, 'day', 'd'] as const
    const count = Math.floor(seconds / size)
    return zh ? new Intl.RelativeTimeFormat('zh-CN', { numeric: 'always', style: 'short' }).format(-count, unit) : `${count}${short} ago`
  }
  const sameYear = at.getFullYear() === new Date(now).getFullYear()
  return format(at, zh ? (sameYear ? 'M月d日' : 'yyyy年M月d日') : (sameYear ? 'MMM d' : 'MMM d, yyyy'))
}

function commentHashTarget() {
  const match = /^#comment-(.+)$/.exec(window.location.hash)
  if (!match) return undefined
  try { return decodeURIComponent(match[1]) } catch { return undefined }
}

type ProjectCommentCardProps = {
  comment: Comment
  replies: Comment[]
  users: ProjectDetailProps['users']
  viewerId: string
  /** Workspace admins may delete any comment (matches the API). */
  canModerate: boolean
  /** The viewer's explicit choice for this thread; participants follow implicitly. */
  threadState: ThreadSubscription['state'] | null
  onThreadSubscription: (commentId: string, state: ThreadSubscriptionState | null) => Promise<unknown>
  onResolve: (commentId: string, resolved: boolean) => Promise<unknown>
  onNewIssue: (comment: Comment) => void
  onReply: (body: string, bodyData?: Record<string, unknown>) => Promise<unknown>
  onEdit: (commentId: string, body: string, bodyData?: Record<string, unknown>) => Promise<unknown>
  onDelete: (commentId: string) => Promise<void>
  onReact: (commentId: string, emoji: string) => Promise<unknown>
  onUpload: (file: File) => Promise<string>
  /** The agent session started in this thread (the reference app answers inside the thread); it takes the thread's reply box. */
  renderAgentThread?: (threadIds: string[], controls: AgentThreadControls) => ReactNode
}

const NO_IDS: string[] = []

/** A posted project comment rendered as the reference app's framed comment card with its reply thread. */
function ProjectCommentCard({ comment, replies, users, viewerId, canModerate, threadState, onThreadSubscription, onResolve, onNewIssue, onReply, onEdit, onDelete, onReact, onUpload, renderAgentThread }: ProjectCommentCardProps) {
  // Deep links (#comment-<id>, e.g. an agent reply in the Inbox) open and reveal their thread.
  const linkedId = commentHashTarget()
  const linked = Boolean(linkedId) && (linkedId === comment.id || replies.some(reply => reply.id === linkedId))
  const [threadOpen, setThreadOpen] = useState(() => linked)
  useEffect(() => {
    if (!linked) return
    const timer = window.setTimeout(() => window.document.getElementById(`comment-${linkedId}`)?.scrollIntoView({ block: 'center' }), 60)
    return () => window.clearTimeout(timer)
  }, [linked, linkedId])
  const [editing, setEditing] = useState<string>()
  const [deleting, setDeleting] = useState<Comment>()
  const [busy, setBusy] = useState(false)
  const [resolving, setResolving] = useState(false)
  const { locale, t } = useI18n()
  const phone = usePhoneLayout()
  // The reference app: the author and repliers follow a thread implicitly; "muted" opts
  // a participant out and "subscribed" opts anyone else in.
  const participating = comment.user.id === viewerId || replies.some(reply => reply.user.id === viewerId)
  const following = threadState === 'subscribed' || (participating && threadState !== 'muted')
  const toggleThread = () => {
    const next: ThreadSubscriptionState | null = following ? (participating ? 'muted' : null) : (participating ? null : 'subscribed')
    void onThreadSubscription(comment.id, next).then(() => toast.success(t(following ? 'Unsubscribed from thread' : 'Subscribed to thread')), () => undefined)
  }
  const resolve = async (resolved: boolean) => {
    setResolving(true)
    try { await onResolve(comment.id, resolved) } catch { /* the caller reports the failure */ } finally { setResolving(false) }
  }
  const menu = (item: Comment, iconSize?: number) => <ProjectCommentMenu body={item.body} canDelete={item.user.id === viewerId || canModerate} canEdit={item.user.id === viewerId} commentId={item.id} iconSize={iconSize} resolved={Boolean(comment.resolved)} phone={phone} thread={item.id === comment.id ? { following, onToggle: toggleThread } : undefined} triggerClassName="project-activity__comment-action" onDelete={() => setDeleting(item)} onEdit={() => setEditing(item.id)} onNewIssue={() => onNewIssue(item)} onResolve={item.id === comment.id ? () => void resolve(!comment.resolved) : undefined}/>
  const react = (commentId: string, emoji: string) => onReact(commentId, emoji).then(() => undefined, () => undefined)
  const agentThreads = useAgentCommentThreadIds()
  const threadIds = [comment.id, ...replies.map(reply => reply.id)]
  const agentThread = Boolean(renderAgentThread) && hasAgentThread(agentThreads, threadIds)
  // The reference app counts the agent's replies (and the replies to it) among the thread's comments.
  const replyCount = replies.length + useAgentThreadMessageCount(agentThread ? threadIds : NO_IDS)
  const threadLabel = replyCount ? `Open ${replyCount} ${replyCount === 1 ? 'comment' : 'comments'}` : 'Open comments'
  const confirmDelete = async () => {
    if (!deleting) return
    setBusy(true)
    try { await onDelete(deleting.id); setDeleting(undefined) } catch { /* the caller reports the failure */ } finally { setBusy(false) }
  }
  const body = (item: Comment, className: string) => editing === item.id
    ? <Composer compact initialData={item.bodyData} initialValue={item.body} placeholder="Edit comment…" users={users} onCancel={() => setEditing(undefined)} onSubmit={async (next, data) => { await onEdit(item.id, next, data); setEditing(undefined) }} onUpload={onUpload}/>
    : <div className={className}><ActivityComment body={item.body} data={item.bodyData} version={item.version}/></div>
  const card = <article className="project-activity__comment-card" data-activity-anchor={`comment-${comment.id}`} data-resolved={comment.resolved || undefined} id={`comment-${comment.id}`}>
    <header>
      <Avatar id={comment.user.id} name={attributedActorName(comment.user, comment.botActor)} avatarUrl={attributedActorAvatar(comment.user, comment.botActor)}/>
      <strong data-i18n-ignore>{attributedActorName(comment.user, comment.botActor)}</strong><ViaApp user={comment.user} botActor={comment.botActor}/>
      <time data-i18n-ignore dateTime={comment.createdAt} title={format(new Date(comment.createdAt), 'PPpp')}>{commentTimeLabel(comment.createdAt, locale)}</time>
      {comment.editedAt && <span className="project-activity__comment-edited">edited</span>}
      <div className="project-activity__comment-actions">
        <EmojiPicker align="end" onSelect={emoji => react(comment.id, emoji)}><button aria-label="Add reaction" className="project-activity__comment-action" type="button">{phone ? <FlowGlyph name="reactionAdd" size={14}/> : <SmilePlus size={16}/>}</button></EmojiPicker>
        {menu(comment, 16)}
      </div>
    </header>
    {body(comment, 'project-activity__comment-body')}
    <ReactionPills reactions={comment.reactions} viewerId={viewerId} onToggle={emoji => react(comment.id, emoji)}/>
    <footer>
      <button aria-expanded={threadOpen} aria-label={threadLabel} className="project-activity__thread-toggle" onClick={() => setThreadOpen(open => !open)} type="button"><MessageCircle size={16}/>{replyCount > 0 && <span>{replyCount}</span>}</button>
    </footer>
    {threadOpen && <div className="project-activity__thread">
      {replies.map(reply => <div className="project-activity__reply" data-activity-anchor={`comment-${reply.id}`} id={`comment-${reply.id}`} key={reply.id}>
        <header><Avatar id={reply.user.id} name={attributedActorName(reply.user, reply.botActor)} avatarUrl={attributedActorAvatar(reply.user, reply.botActor)}/><strong data-i18n-ignore>{attributedActorName(reply.user, reply.botActor)}</strong><ViaApp user={reply.user} botActor={reply.botActor}/><time data-i18n-ignore dateTime={reply.createdAt} title={format(new Date(reply.createdAt), 'PPpp')}>{commentTimeLabel(reply.createdAt, locale)}</time>{reply.editedAt && <span className="project-activity__comment-edited">edited</span>}<div className="project-activity__comment-actions"><EmojiPicker align="end" onSelect={emoji => react(reply.id, emoji)}><button aria-label="Add reaction" className="project-activity__comment-action" type="button">{phone ? <FlowGlyph name="reactionAdd" size={14}/> : <SmilePlus size={14}/>}</button></EmojiPicker>{menu(reply, 14)}</div></header>
        {body(reply, 'project-activity__reply-body')}
        <ReactionPills reactions={reply.reactions} viewerId={viewerId} onToggle={emoji => react(reply.id, emoji)}/>
      </div>)}
      {agentThread && renderAgentThread
        ? renderAgentThread(threadIds, { following, onToggleSubscription: toggleThread, resolved: Boolean(comment.resolved), onResolve: () => void resolve(!comment.resolved) })
        : <Composer compact placeholder="Leave a reply…" users={users} onSubmit={async (next, data) => { await onReply(next, data) }} onUpload={onUpload}/>}
    </div>}
  </article>
  const dialog = <DeleteCommentDialog busy={busy} open={Boolean(deleting)} onConfirm={() => void confirmDelete()} onOpenChange={open => { if (!open) setDeleting(undefined) }}/>
  // Resolved threads collapse behind the shared resolved-thread bar, like issue comments.
  return comment.resolved
    ? <ResolvedComment busy={resolving} comment={comment} onResolve={resolved => resolve(resolved)}>{card}{dialog}</ResolvedComment>
    : <>{card}{dialog}</>
}

function CommentEntry({ comment }: { comment: Comment }) { return <article className="project-activity__comment"><Avatar id={comment.user.id} name={attributedActorName(comment.user, comment.botActor)} avatarUrl={attributedActorAvatar(comment.user, comment.botActor)}/><div><header><strong>{attributedActorName(comment.user, comment.botActor)}</strong><ViaApp user={comment.user} botActor={comment.botActor}/><time>{formatDistanceToNowStrict(new Date(comment.createdAt), { addSuffix: true })}</time></header><div className="project-activity__rich"><ActivityComment body={comment.body} data={comment.bodyData} version={comment.version}/></div></div></article> }
function PropertyEvent({ actor, created, icon, reference, text, time }: { actor?: ActivityActor; created?: boolean; icon?: ReactNode; reference?: ActivityRef; text: string; time: string }) {
  const { t } = useI18n()
  const chip = reference && <> <MentionReference id={reference.id} label={reference.label || t(REFERENCE_TYPE_LABEL[reference.type])} type={reference.type}/></>
  // Flow's agent rows show the agent's avatar where a property icon would be.
  const marker = icon ?? (actor?.onBehalfOf ? <span className="project-activity__event-avatar"><Avatar name={actor.name} avatarUrl={actor.avatarUrl}/></span> : <span className="project-activity__event-dot"/>)
  // The reference app bolds the actor and runs the date straight after the sentence.
  return <div className={created ? 'project-activity__event is-project-created' : 'project-activity__event'}>{marker}<span>{actor ? <AttributedAction actor={actor}>{text}{chip}</AttributedAction> : <>{text}{chip}</>}<time> · {format(new Date(time), 'MMM d')}</time></span></div>
}

type ProjectPropertyEvent = { id: string; icon?: ReactNode; actor?: ActivityActor; reference?: ActivityRef; text: string; time: string }

const PROPERTY_LABELS: Record<string, string> = { name: 'Name', status: 'Status', priority: 'Priority', lead: 'Lead', startDate: 'Start date', targetDate: 'Target date' }

function formatPropertyValue(field: string, value: string) {
  if (!value) return field === 'priority' ? 'No priority' : 'None'
  if ((field === 'startDate' || field === 'targetDate') && /^\d{4}-\d{2}-\d{2}$/.test(value)) return format(new Date(`${value}T00:00:00`), 'MMM d')
  return value
}

function buildProjectEvents(activities: ProjectDetailProps['activities'], creation: { actor: User; botActor?: ActorBot; createdAt: string; color?: string } | undefined, history: AuditLogEntry[] = [], users: User[] = [], t: (text: string) => string = text => text, locale = 'en'): ProjectPropertyEvent[] {
  const events: ProjectPropertyEvent[] = activities.map(event => ({ id: event.id, actor: activityActor(event.actor, event.botActor, users), icon: event.type === 'project.created' ? <ProjectIcon size={16}/> : event.type.includes('initiative') ? <Flag size={16}/> : event.type.includes('date') ? <CalendarIcon size={16}/> : event.type.includes('priority') ? <PriorityIcon priority={Number(event.metadata.priority ?? 0)} size={16}/> : undefined, reference: projectEventReference(event), text: activityLabel(event, t), time: event.createdAt }))
  // Property changes and milestones from the project history ("Flow set priority to High on behalf of Dev User").
  for (const entry of coalesceHistoryEntries(history)) {
    const text = entry.action === 'created' ? null : describeHistoryEntry(entry, 'project', t, locale)
    if (text) events.push({ id: entry.id, actor: activityActor(entry.actor, entry.botActor, users), text, time: entry.createdAt })
  }
  // The API does not persist a project.created event, so synthesize the creation entry the reference app always shows at the bottom of the feed.
  if (creation && !Number.isNaN(Date.parse(creation.createdAt)) && !activities.some(event => event.type === 'project.created')) events.push({ id: 'project-created', actor: activityActor(creation.actor, creation.botActor, users), icon: <ProjectIcon size={16} style={creation.color ? { color: creation.color } : undefined}/>, text: t('created the project'), time: creation.createdAt })
  return events.sort((left, right) => +new Date(right.time) - +new Date(left.time))
}

const REFERENCE_TYPE_LABEL: Record<ActivityRef['type'], string> = { issue: 'Issue', project: 'Project', milestone: 'Milestone', cycle: 'Cycle', label: 'Label', release: 'Release', review: 'Review', initiative: 'Initiative', document: 'Document', customer: 'Customer' }
const PROJECT_EVENT_REFERENCE_KEYS: Array<[string, ActivityRef['type'], string[]]> = [
  ['initiativeId', 'initiative', ['initiativeName', 'name']],
  ['milestoneId', 'milestone', ['milestoneName', 'name']],
  ['issueId', 'issue', ['issueIdentifier', 'identifier']],
  ['relatedIssueId', 'issue', ['relatedIssueIdentifier', 'identifier']],
  ['documentId', 'document', ['documentTitle', 'title']],
  ['labelId', 'label', ['labelName', 'name']],
  ['customerId', 'customer', ['customerName', 'name']],
  ['releaseId', 'release', ['releaseName', 'name']],
  ['cycleId', 'cycle', ['cycleName', 'name']],
]

/** The resource a history event names (an initiative the project joined, a milestone, an issue, a document...), shown as the same chip as a mention. */
function projectEventReference(event: ProjectDetailProps['activities'][number]): ActivityRef | undefined {
  const metadata = event.metadata ?? {}
  for (const [key, type, labelKeys] of PROJECT_EVENT_REFERENCE_KEYS) {
    const id = metadata[key]
    if (!id) continue
    const label = labelKeys.map(name => metadata[name]).find(Boolean) ?? ''
    return { type, id, label }
  }
  return undefined
}

/** The action of an activity event, without its actor. */
function activityLabel(event: ProjectDetailProps['activities'][number], t: (text: string) => string) {
  const reference = projectEventReference(event)
  const value = reference ? '' : event.metadata.name ?? event.metadata.label ?? event.metadata.status ?? event.metadata.projectName ?? ''
  const labels: Record<string, string> = { 'project.created': 'created the project', 'project.updated': 'updated the project', 'project.commented': 'commented on the project', 'project.update_created': 'posted a project update', 'project.reminder_created': 'created a project reminder', 'project.milestone_created': 'added a milestone', 'project.milestone_updated': 'updated a milestone', 'project.milestone_deleted': 'deleted a milestone' }
  return `${labels[event.type] ? t(labels[event.type]) : event.type.replaceAll('.', ' ')}${value ? ` ${value}` : ''}`
}

function EditUpdateDialog({ onOpenChange, onSave, open, update }: { onOpenChange: (open: boolean) => void; onSave: (id: string, input: { body?: string; health?: Project['health'] }) => Promise<void>; open: boolean; update?: ProjectUpdate }) {
  const [body, setBody] = useState(update?.body ?? '')
  const [health, setHealth] = useState<Project['health']>(update?.health ?? 'onTrack')
  const pending = useRef<symbol | undefined>(undefined)
  useLayoutEffect(() => () => { pending.current = undefined }, [body, health])
  const save = () => {
    if (!update || !body.trim()) return
    const attempt = Symbol()
    pending.current = attempt
    void onSave(update.id, { body: body.trim(), health }).then(() => {
      if (pending.current === attempt) onOpenChange(false)
    })
  }
  return <Dialog.Root onOpenChange={onOpenChange} open={open}><Dialog.Portal><Dialog.Overlay data-flow-motion="backdrop" className="project-detail-page__dialog-overlay"/><Dialog.Content data-flow-motion="dialog" aria-describedby={undefined} className="project-detail-page__form-dialog project-activity__edit-dialog" onOpenAutoFocus={event => { event.preventDefault(); (event.currentTarget as HTMLElement).focus() }}><Dialog.Title>Edit update</Dialog.Title><div className="project-activity__edit-health">{PROJECT_HEALTHS.slice(0,3).map(option => <button className={health === option.id ? 'is-active' : ''} key={option.id} onClick={() => setHealth(option.id)} type="button">{option.label}</button>)}</div><MentionTextField autoFocus ariaLabel="Edit project update" className="project-activity__edit-body" onChange={setBody} onSubmit={save} value={body}/><footer><Dialog.Close asChild><button type="button">Cancel</button></Dialog.Close><button className="is-primary" disabled={!body.trim()} onClick={save} type="button">Save update</button></footer></Dialog.Content></Dialog.Portal></Dialog.Root>
}



function healthLabel(value: Project['health']) { return ({ onTrack: 'On track', atRisk: 'At risk', offTrack: 'Off track', noUpdate: 'No update' })[value] }
