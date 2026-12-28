import { useLocalDraftSave } from '@/hooks/use-local-draft-save'
import { Fragment, useEffect, useImperativeHandle, useMemo, useRef, type MutableRefObject, type ReactNode } from 'react'
import { ArrowUp, X } from 'lucide-react'
import { AgentElicitation } from './agent-elicitation'
import { AgentElicitationResponseQueue } from './agent-elicitation-response-queue'
import { summarizeElicitationQueue } from './agent-elicitation-queue-model'
import { AgentRichText } from './agent-rich-text'
import { looksLikeMarkdown } from '@/components/editor/markdown-paste'
import { AgentAnswerText, AgentReferencedResources, AgentSuggestionChips } from './agent-answer'
import { AgentChangeCards } from './agent-change-cards'
import { agentChangeEntityKeys } from './agent-change-model'
import { AgentReplyActions, AgentUserMessageActions } from './agent-message-actions'
import { parseAgentAnswer } from './agent-answer-content'
import { useAgentEntityData } from './agent-entity-data'
import { AgentQuestionPrompt } from './agent-approval-question'
import { AgentWorkGroup } from './agent-work-group'
import { isBlankStoppedReply, settleStoppedAgentReply } from './agent-stopped-reply'
import { agentSessionStale } from './agent-reply-status'
import { AgentStaleReplyStatus } from './agent-stale-reply'
import { formatAgentTime, shouldShowAgentTime } from './agent-time'
import { StatusIcon } from '@/components/issue/issue-icons'
import { ScopedFlowTooltip } from '@/components/ui/tooltip'
import { useI18n } from '@/i18n/i18n'
import { pastedAgentFiles } from './agent-attachments'
import { AgentMessageAttachments } from './agent-message-attachments'
import { AgentContentWithBlocks } from './agent-content-blocks'
import { hasAgentBlocks } from './agent-content-model'
import type { AgentMessage, AgentMessagePart, AgentSession, BootstrapData, PersonalAgentSkill } from '@/types/flow'
import { AgentMentionInput, type AgentMention, type AgentSkillMention, type AgentUpload } from './agent-mention-input'
import { mentionIcon } from './agent-mention-icon'
import { useIssuesById } from '@/components/issue/use-issues-by-id'
import type { MyIssuesRowData } from '@/components/my-issues/my-issues-list'
import {
  agentDraftStorageKey,
  clearAgentDraft,
  readAgentDraft,
  writeAgentDraft,
} from './agent-drafts'
import styles from './entity-agent-thread.module.css'
import { AgentErrorDetail } from './agent-error-detail'
import { splitAgentQuote } from './agent-floating-request'
import { AgentSelectedTextIcon } from './agent-icons'

export type EntityAgentThreadProps = {
  messages: AgentMessage[]
  streamParts?: AgentMessagePart[]
  loading?: boolean
  error?: string
  input: string
  onInputChange: (value: string) => void
  onSubmit: () => void
  onRetry?: (message?: AgentMessage) => void
  /** Retry on the error banner instead of sending again; null shows the error without a Retry. */
  onRetryError?: (() => void) | null
  /** Incremented for an explicit send so a manually scrolled-up reader follows the new turn. */
  scrollRequest?: number
  /** Sends a follow-up suggestion chip as the next user message; without it the chip fills the composer. */
  onSendSuggestion?: (message: string) => void
  onStop?: () => void
  enabled?: boolean
  emptyLabel?: string
  /** Composer placeholder for an empty conversation; once messages exist the composer reads "Reply…". */
  placeholder?: string
  contextIssues?: MyIssuesRowData[]
  /** Page entities attached to the next new conversation (e.g. the project being viewed). */
  contextEntities?: AgentContextEntity[]
  /** Entities that were attached when the conversation started; shown as "added to context" under the first message. */
  addedContext?: AgentContextEntity[]
  cancelDraftRef?: MutableRefObject<(() => void) | null>
  conversationDraftKey: string
  approvalBusy?: string
  onToolApproval?: (call: AgentMessagePart['toolCall'] | undefined, decision: 'approve' | 'reject') => void
  highlightedMessageId?: string
  composerDisabled?: boolean
  /** Empty-state greeting with suggestion pills that fill the composer. */
  welcome?: { title: string; subtitle: string; suggestions?: { label: string; icon?: ReactNode; prompt: string }[] }
  /** Workspace data for @-mentions; when set the composer becomes a mention editor. */
  mentionData?: BootstrapData
  focusComposer?: boolean
  onMentionsChange?: (mentions: AgentMention[]) => void
  /** The skill chips in the message change (they run with the message). */
  onSkillsChange?: (skills: AgentSkillMention[]) => void
  /** Set to a function that puts a skill chip in the message (the "+" menu's Skill submenu). */
  insertSkillRef?: MutableRefObject<((skill: PersonalAgentSkill) => void) | null>
  onRemoveContext?: (issueId: string) => void
  /** Extra controls rendered under a message (e.g. "Insert into update"). */
  renderMessageActions?: (message: AgentMessage, index: number) => ReactNode
  /** Content rendered between a reply and its actions (e.g. The reference app's "Created draft" card). */
  renderMessageAttachment?: (message: AgentMessage, index: number) => ReactNode
  /**
   * Replaces an assistant message's body (work group, questions, text, attachment) — the loop builder lays its
   * questions, answers and tool cards out in order. Feedback buttons still follow.
   */
  renderAssistantBody?: (message: AgentMessage, state: { index: number; streaming: boolean }) => ReactNode
  /** Answers the latest reply's pending question (ask_user) with one of its options. */
  onAnswer?: (part: AgentMessagePart, choice: { label: string; value: string }) => void
  /** The saved chat, so reply ratings are kept on the server. */
  sessionId?: string
  onSessionChange?: (session: AgentSession) => void
  /** Selected text shown as a chip at the start of the composer (the reference app's "Ask agent" on a selection). */
  quote?: string
  onQuoteRemove?: () => void
  /** Mention chips the composer starts with (the reference app's "Ask the reference app" on an "Issue created" toast). */
  initialMentions?: AgentMention[]
  /** Extra composer buttons before Send (e.g. the page-context toggle and attach). */
  composerTools?: ReactNode
  /** Tab in the composer; return true when handled. */
  onComposerTab?: () => boolean
  /** Whether Send is enabled; defaults to "the composer has text". */
  canSend?: boolean
  /** The reference app's floating chat shows nothing in an empty conversation (no greeting, no hint). */
  blankEmpty?: boolean
  /** Rows shown right above the composer (e.g. attached files). */
  composerHeader?: ReactNode
  /** Files pasted into the composer; hosts that take attachments add them to their list. */
  onPasteFiles?: (files: File[]) => void
  /** Uploads a pasted or attached file so it goes into the message itself (see AgentMentionInput). */
  onUploadFile?: (file: File) => Promise<AgentUpload>
  insertFilesRef?: MutableRefObject<((files: File[]) => void) | null>
  onFilesBusyChange?: (busy: boolean) => void
}

export type AgentContextEntity = { key: string; icon?: ReactNode; label: string; onRemove?: () => void }

/** LS-0253 EntityAgentThread — shared conversation + draft renderer for page/sidebar panels. */
export function EntityAgentThread({
  messages: savedMessages,
  streamParts = [],
  loading = false,
  error,
  input,
  onInputChange,
  onSubmit,
  onRetry,
  onRetryError,
  scrollRequest,
  onSendSuggestion,
  onStop,
  enabled = true,
  emptyLabel,
  placeholder,
  contextIssues = [],
  contextEntities = [],
  addedContext = [],
  cancelDraftRef,
  conversationDraftKey,
  approvalBusy,
  onToolApproval,
  highlightedMessageId,
  composerDisabled = false,
  welcome,
  mentionData,
  focusComposer,
  onMentionsChange,
  onSkillsChange,
  insertSkillRef,
  onRemoveContext,
  renderMessageActions,
  renderMessageAttachment,
  renderAssistantBody,
  onAnswer,
  sessionId,
  onSessionChange,
  quote,
  onQuoteRemove,
  initialMentions,
  composerTools,
  onComposerTab,
  canSend,
  blankEmpty = false,
  composerHeader,
  onPasteFiles,
  onUploadFile,
  insertFilesRef,
  onFilesBusyChange,
}: EntityAgentThreadProps) {
  const { t } = useI18n()
  // A reply the user stopped keeps only its work (no partial text, "stopped" row or rating).
  const messages = useMemo(() => savedMessages.map(settleStoppedAgentReply), [savedMessages])
  const inputRef = useRef<HTMLTextAreaElement>(null)
  const mentionRef = useRef<HTMLDivElement>(null)
  const logRef = useRef<HTMLDivElement>(null)
  const followLatestRef = useRef(true)
  const draftKey = agentDraftStorageKey(conversationDraftKey)
  // The saved draft is restored once, before any edit is saved back (saving earlier would erase it).
  const hydratedDraft = useRef(false)

  useEffect(() => {
    if (hydratedDraft.current) return
    hydratedDraft.current = true
    const draft = readAgentDraft(draftKey)
    if (draft?.input && !input) onInputChange(draft.input)
  }, [draftKey, input, onInputChange])

  const scheduleDraft = useLocalDraftSave()
  useImperativeHandle(cancelDraftRef, () => () => scheduleDraft(), [scheduleDraft])
  useEffect(() => {
    if (!hydratedDraft.current) return
    scheduleDraft(() => {
      if (!input.trim()) clearAgentDraft(draftKey)
      else writeAgentDraft(draftKey, { input })
    })
  }, [draftKey, input, scheduleDraft])

  useEffect(() => {
    const node = logRef.current
    if (!node) return
    const update = () => {
      followLatestRef.current = node.scrollHeight - node.scrollTop - node.clientHeight <= 48
    }
    update()
    node.addEventListener('scroll', update, { passive: true })
    return () => node.removeEventListener('scroll', update)
  }, [])

  useEffect(() => {
    const node = logRef.current
    if (!node) return
    // A newly sent user bubble should always be visible; once the reader scrolls
    // away, token updates must not pull them back to the bottom.
    if (messages.at(-1)?.role === 'user') followLatestRef.current = true
    if (!followLatestRef.current) return
    node.scrollTop = node.scrollHeight
  }, [messages, streamParts, loading])

  useEffect(() => {
    if (!scrollRequest) return
    followLatestRef.current = true
    const node = logRef.current
    if (!node) return
    const frame = requestAnimationFrame(() => { node.scrollTop = node.scrollHeight })
    return () => cancelAnimationFrame(frame)
  }, [scrollRequest])

  useEffect(() => {
    requestAnimationFrame(() => {
      // Don't steal focus from the page (e.g. the document editor the user is clicking into) or scroll it.
      const active = document.activeElement
      const input = inputRef.current ?? mentionRef.current
      const pageHasFocus = active && active !== document.body && !input?.closest('[data-agent-thread]')?.contains(active)
      if (pageHasFocus) return
      input?.focus({ preventScroll: true })
    })
  }, [conversationDraftKey])

  const decide = useMemo(() => onToolApproval ?? (() => undefined), [onToolApproval])
  const firstUserIndex = messages.findIndex(message => message.role === 'user')
  const latestAssistantIndex = messages.findLastIndex(message => message.role === 'assistant')
  // The latest reply's run went away (agent-reply-status.ts): the reference app's stale status replaces its error row.
  const staleReply = useMemo(() => loading ? undefined : agentSessionStale({ messages: savedMessages }), [loading, savedMessages])
  const entityData = useAgentEntityData(mentionData)
  const sendSuggestion = useMemo(() => (suggestion: string) => {
    if (onSendSuggestion) onSendSuggestion(suggestion)
    else { onInputChange(suggestion); inputRef.current?.focus() }
  }, [onSendSuggestion, onInputChange])
  const streamWork = useMemo(() => streamParts.filter(part => part.type === 'reasoning' || part.type === 'step' || part.type === 'toolCall'), [streamParts])
  // Steps render in the work group above (their plan text as markdown), never again as a plain row.
  const streamOther = useMemo(() => streamParts.filter(part => part.type !== 'reasoning' && part.type !== 'step' && part.type !== 'toolCall' && part.type !== 'change'), [streamParts])
  // Once the reply has started (its text streams into the last message), its live work goes above that text, like
  // The reference app's "Worked for…" group above the answer — not after it, where text written after the tools ran read first.
  const liveWorkInReply = loading && streamWork.length > 0 && savedMessages.at(-1)?.role === 'assistant' && !renderAssistantBody
  const lastMessage = messages.at(-1)
  const sessionAttachments = useMemo(() => messages.flatMap(message => message.attachments ?? []), [messages])
  // The reference app's composer reads "Something else…" while the newest reply offers choices (question options or suggestions).
  const offersChoices = !loading && lastMessage?.role === 'assistant' && (Boolean(lastMessage.parts?.some(part => part.type === 'question' && part.status === 'pending')) || parseAgentAnswer(lastMessage.content, entityData).suggestions.length > 0)
  const composerPlaceholder = messages.length && enabled
    ? t(offersChoices ? 'Something else…' : 'Reply…')
    : placeholder ?? (enabled ? t('Ask a question…') : t('Flow Agent is not configured'))

  const history = useMemo(() => (
      <div
        aria-label={t('Agent conversation')}
        aria-live="polite"
        className={styles.conversation}
        ref={logRef}
        role="log"
      >
        {!messages.length && !loading && !blankEmpty && (
          welcome ? (
            <div className={styles.welcome} data-state="empty">
              <div className={styles.welcomePattern} aria-hidden="true"/>
              <strong>{welcome.title}</strong>
              <span>{welcome.subtitle}</span>
              {welcome.suggestions?.length ? (
                <div className={styles.suggestions}>
                  {welcome.suggestions.map(item => (
                    <button key={item.label} type="button" disabled={!enabled} onClick={() => { onInputChange(item.prompt); inputRef.current?.focus() }}>
                      {item.icon}{item.label}
                    </button>
                  ))}
                </div>
              ) : null}
            </div>
          ) : (
          <div className={styles.empty} data-state="empty">
            <span>{emptyLabel ?? t('Ask anything or propose changes')}</span>
          </div>
          )
        )}
        {messages.map((message, index) => {
          const isUser = message.role === 'user'
          // An option picked on a question shows as the chosen pill there, not as a separate message.
          if (isUser && message.answerTo) return null
          // A reply stopped before it did anything leaves only the message you sent.
          if (!isUser && isBlankStoppedReply(savedMessages[index])) return null
          const question = isUser ? undefined : message.parts?.find(part => part.type === 'question' && part.question)
          const replyText = question ? (message.parts ?? []).filter(part => part.type === 'text').map(part => part.text ?? '').join('') : message.content
          const time = shouldShowAgentTime(messages, index) ? formatAgentTime(message.createdAt, t('Today')) : ''
          const work = isUser ? [] : (message.parts ?? []).filter(part => part.type === 'reasoning' || part.type === 'step' || part.type === 'toolCall')
          const streaming = loading && index === messages.length - 1
          const extraActions = renderMessageActions?.(message, index)
          const answer = isUser ? undefined : parseAgentAnswer(replyText, entityData)
          // The reference app rates answers only: a reply that asks a question (ask_user) has no 👍👎 row, answered or not.
          const showFeedback = !isUser && Boolean(answer?.prose.trim()) && !streaming && !question
          const suggestions = answer && index === latestAssistantIndex && !loading ? answer.suggestions : []
          return (
            <Fragment key={message.id || `${message.role}-${index}`}>
              {time && <time className={styles.messageTime} dateTime={message.createdAt}>{time}</time>}
              <article
                className={isUser ? styles.userMessage : styles.agentMessage}
                data-highlighted={highlightedMessageId === message.id || undefined}
              >
                {!isUser && renderAssistantBody ? renderAssistantBody(message, { index, streaming }) : !isUser && (
                  <>
                    {streaming && liveWorkInReply ? (
                      <AgentWorkGroup
                        attachments={sessionAttachments}
                        approvalBusy={approvalBusy}
                        className={styles.work}
                        message={{}}
                        onToolApproval={decide}
                        parts={streamWork}
                        running
                      />
                    ) : work.length > 0 && (
                      <AgentWorkGroup
                        attachments={sessionAttachments}
                        approvalBusy={approvalBusy}
                        className={styles.work}
                        message={message}
                        onToolApproval={decide}
                        parts={work}
                      />
                    )}
                    {(() => {
                      const elicitations = message.parts?.filter(part => part.type === 'elicitation') ?? []
                      const queue = summarizeElicitationQueue(elicitations)
                      return (
                        <>
                          <AgentElicitationResponseQueue
                            answeredCount={queue.answeredCount}
                            elicitationCount={queue.elicitationCount}
                            isSubmitting={elicitations.some(part => part.status === 'running')}
                          />
                          {elicitations.map(part => <AgentElicitation key={part.id} part={part} />)}
                        </>
                      )
                    })()}
                  </>
                )}
                {!isUser && renderAssistantBody ? null : isUser && hasAgentBlocks(message.content) ? (
                  <div className={`${styles.messageDocument} agent-chat-document`} aria-label={t('Your message')}>
                    <AgentContentWithBlocks content={message.content} renderText={text => mentionData && message.mentions?.length && !isFormattedText(text) ? <MentionedText data={mentionData} mentions={message.mentions} text={text}/> : <SentRichText data={mentionData} mentions={message.mentions} text={text} ariaLabel={t('Your message')}/>}/>
                  </div>
                ) : isUser && splitAgentQuote(message.content).quote !== undefined ? (
                  <p className={`${styles.messageDocument} agent-chat-document`} aria-label={t('Your message')}><QuotedText data={mentionData} mentions={message.mentions} content={message.content}/></p>
                ) : message.content && isUser && mentionData && isFormattedText(message.content) ? (
                  <SentRichText ariaLabel={t('Your message')} className={`${styles.messageDocument} agent-chat-document`} data={mentionData} mentions={message.mentions} text={message.content}/>
                ) : message.content && isUser && mentionData && (message.mentions?.length || /@[A-Z][A-Z0-9]*-\d+/.test(message.content)) ? (
                  <p className={`${styles.messageDocument} agent-chat-document`} aria-label={t('Your message')}><MentionedText data={mentionData} mentions={message.mentions} text={message.content}/></p>
                ) : answer ? answer.markdown && (
                  <AgentAnswerText
                    ariaLabel={t('AI message')}
                    className={`${styles.messageDocument} agent-chat-document`}
                    data={entityData}
                    markdown={answer.markdown}
                  />
                ) : message.content && (
                  <AgentRichText
                    ariaLabel={t('Your message')}
                    className={`${styles.messageDocument} agent-chat-document`}
                    content={message.content}
                  />
                )}
                {!isUser && message.parts?.filter(part => part.type === 'error').map(part => <div className={styles.streamPart} key={part.id} role="alert"><AgentErrorDetail error={part.text ?? ''} onRetry={!loading && index === latestAssistantIndex ? () => onRetry?.(messages.slice(0, index).findLast(item => item.role === 'user')) : undefined}/></div>)}
                {isUser && <AgentMessageAttachments attachments={message.attachments?.filter(item => !item.url || !message.content.includes(`](${item.url})`))}/>}
                {answer && !streaming && !renderAssistantBody && <AgentReferencedResources data={entityData} exclude={agentChangeEntityKeys(message)} references={answer.references} />}
                {!isUser && !renderAssistantBody && <AgentChangeCards data={entityData} message={message} onSessionChange={onSessionChange} sessionId={sessionId} />}
                {!isUser && !streaming && !renderAssistantBody && renderMessageAttachment?.(message, index)}
                {question?.question && !renderAssistantBody && (
                  <div className={styles.question}>
                    <AgentQuestionPrompt
                      ariaLabel={t('AI message')}
                      className={`${styles.messageDocument} agent-chat-document`}
                      data={entityData}
                      disabled={!enabled || composerDisabled || loading || question.status !== 'pending' || index !== latestAssistantIndex}
                      onSelect={choice => onAnswer?.(question, choice)}
                      part={question}
                    />
                  </div>
                )}
                {!question && <AgentSuggestionChips disabled={!enabled || composerDisabled} onSelect={sendSuggestion} suggestions={suggestions} />}
                {isUser && index === firstUserIndex && addedContext.length > 0 && (
                  <div className={styles.addedContext}>
                    {addedContext.map(item => (
                      <span key={item.key}>
                        {item.icon}
                        <b data-i18n-ignore>{item.label}</b>
                        <span>{t('added to context')}</span>
                      </span>
                    ))}
                  </div>
                )}
                {isUser && <AgentUserMessageActions className={styles.userActions} content={message.content}/>}
                {showFeedback && <AgentReplyActions className={`${styles.replyActions}${index === latestAssistantIndex ? ` ${styles.latestReplyActions}` : ''}`} content={answer?.prose ?? message.content} message={message} onSessionChange={onSessionChange} sessionId={sessionId}/>}
                {extraActions && <div className={styles.messageActions}>{extraActions}</div>}
              </article>
            </Fragment>
          )
        })}
        {loading && streamWork.length > 0 && !liveWorkInReply && (
          <AgentWorkGroup
            attachments={sessionAttachments}
            approvalBusy={approvalBusy}
            className={styles.work}
            message={{}}
            onToolApproval={decide}
            parts={streamWork}
            running
          />
        )}
        {/* A custom body shows its own progress once the reply has started. */}
        {/* A reply followed from its saved copy shows its own work group, as a streamed one does. */}
        {loading && !streamWork.length && !(renderAssistantBody && messages.at(-1)?.role === 'assistant') && !savedReplyWorking(savedMessages.at(-1)) && (
          <div className={styles.thinking} data-state="loading">
            <span className={styles.thinkingShimmer}>{t('Thinking…')}</span>
          </div>
        )}
        {streamOther.map(part => (
          <div className={styles.streamPart} key={part.id}>
            {part.type === 'elicitation' ? <AgentElicitation part={part} /> : part.type === 'error' ? <AgentErrorDetail error={part.text ?? ''} onRetry={!loading ? () => onRetry?.() : undefined}/> : part.type === 'question' && part.question
              // ask_user's question streams while the model writes it; its options arrive with the finished call.
              ? <AgentQuestionPrompt ariaLabel={t('AI message')} className={`${styles.messageDocument} agent-chat-document`} data={entityData} disabled part={part}/>
              : part.text}
          </div>
        ))}
        {/* An interrupted latest reply: the reference app's stale status in place of an error row. */}
        {staleReply && <AgentStaleReplyStatus stale={staleReply} onRetry={onRetry ? () => onRetry(savedMessages.findLast(item => item.role === 'user')) : undefined}/>}
      </div>
  ), [messages, savedMessages, loading, blankEmpty, welcome, enabled, emptyLabel, onInputChange, t, renderMessageActions,
    entityData, latestAssistantIndex, highlightedMessageId, renderAssistantBody, sessionAttachments, approvalBusy, decide,
    liveWorkInReply, streamWork, streamOther, mentionData, onRetry, onSessionChange, sessionId, renderMessageAttachment,
    composerDisabled, onAnswer, sendSuggestion, firstUserIndex, addedContext, staleReply])
  return (
    <div className={styles.thread} data-agent-thread="">
      {history}
      <div className={styles.composerArea}>
      {/* Context chips describe what a new conversation will start with; once it has started they read as "added to context". */}
      {!messages.length && (contextIssues.length > 0 || contextEntities.length > 0) && (
          <div className={styles.context}>
            {contextEntities.map(item => (
              <span key={item.key}>
                {item.icon}
                <b data-i18n-ignore>{item.label}</b>
                {item.onRemove && <button type="button" className={styles.contextRemove} aria-label={t('Remove from context')} onClick={item.onRemove}><X size={14}/></button>}
              </span>
            ))}
            {contextIssues.map(issue => (
              <span data-i18n-ignore key={issue.id}>
                <StatusIcon state={issue.state} size={14} />
                <small>{issue.identifier}</small>
                <b>{issue.title}</b>
                {onRemoveContext && <button type="button" className={styles.contextRemove} aria-label={t('Remove from context')} onClick={() => onRemoveContext(issue.id)}><X size={14}/></button>}
              </span>
            ))}
          </div>
        )}
      {composerHeader}
      {error && !staleReply && !messages.at(-1)?.parts?.some(part => part.type === 'error') && <div className={styles.errorBanner} role="alert"><AgentErrorDetail error={error} onRetry={onRetryError === null ? undefined : onRetryError ?? (!loading ? () => onRetry ? onRetry() : onSubmit() : undefined)}/></div>}
      <div className={styles.composer} data-tooltip-elevated="">
        {mentionData ? (
          <AgentMentionInput
            editorRef={focusComposer ? mentionRef : undefined}
            ariaLabel={t('Send a message to Flow Agent')}
            data={mentionData}
            disabled={!enabled || composerDisabled || loading}
            pageIssues={contextIssues}
            placeholder={composerPlaceholder}
            value={input}
            onChange={(value, mentions, skills) => { onInputChange(value); onMentionsChange?.(mentions); onSkillsChange?.(skills) }}
            onSubmit={onSubmit}
            quote={quote}
            onQuoteRemove={onQuoteRemove}
            initialMentions={initialMentions}
            onTab={onComposerTab}
            onPasteFiles={onPasteFiles}
            onUploadFile={onUploadFile}
            insertFilesRef={insertFilesRef}
            insertSkillRef={insertSkillRef}
            onBusyChange={onFilesBusyChange}
          />
        ) : (
        <textarea
          aria-label={t('Send a message to Flow Agent')}
          disabled={!enabled || composerDisabled || loading}
          onChange={event => onInputChange(event.target.value)}
          onPaste={event => {
            const files = onPasteFiles ? pastedAgentFiles(event.clipboardData) : []
            if (files.length) { event.preventDefault(); onPasteFiles?.(files) }
          }}
          onKeyDown={event => {
            if (event.key === 'Enter' && !event.shiftKey) {
              event.preventDefault()
              onSubmit()
            }
          }}
          placeholder={composerPlaceholder}
          ref={inputRef}
          rows={2}
          value={input}
        />
        )}
        <footer>
          <span />
          {composerTools}
          {loading ? (
            <ScopedFlowTooltip label={t('Stop responding')} sideOffset={8}>
              <button aria-label={t('Stop responding')} onClick={onStop} type="button">
                <X />
              </button>
            </ScopedFlowTooltip>
          ) : (
            <ScopedFlowTooltip label={t('Send message')} shortcut="Enter" sideOffset={8}>
              <button
                aria-label={t('Send message')}
                data-state={(canSend ?? Boolean(input.trim())) && enabled ? 'ready' : 'empty'}
                disabled={!(canSend ?? input.trim()) || !enabled || composerDisabled}
                onClick={onSubmit}
                type="button"
              >
                <ArrowUp />
              </button>
            </ScopedFlowTooltip>
          )}
        </footer>
      </div>
      </div>
    </div>
  )
}

/** A reply saved while it runs (followed, not streamed here) that already shows work: reasoning, steps or tool calls. */
function savedReplyWorking(message: AgentMessage | undefined) {
  return message?.role === 'assistant' && message.status === 'streaming' && Boolean(message.parts?.some(part => part.type === 'reasoning' || part.type === 'step' || part.type === 'toolCall'))
}

/** A sent message that starts with a quoted selection: the selection as the reference app's inline chip, then the text. */
function QuotedText({ data, mentions, content }: { data?: BootstrapData; mentions?: AgentMessage['mentions']; content: string }) {
  const { quote, text } = splitAgentQuote(content)
  return <>
    <span className={styles.sentQuote} data-i18n-ignore><AgentSelectedTextIcon className={styles.sentQuoteIcon}/>{quote}</span>
    {text ? ' ' : null}
    {text && (data ? <MentionedText data={data} mentions={mentions} text={text}/> : text)}
  </>
}

/** Pasted formatting (links, bold, lists, code) in a sent message. */
const isFormattedText = (text: string) => looksLikeMarkdown(text) || /\[[^\]\n]+\]\([^)\s]+\)|`[^`\n]+`|\*\*[^*\n]+\*\*/.test(text)

/** A sent message rendered as Markdown; its issue / person mentions become the entity chips of an answer. */
function SentRichText({ ariaLabel, className, data, mentions, text }: { ariaLabel: string; className?: string; data?: BootstrapData; mentions?: AgentMessage['mentions']; text: string }) {
  if (!data) return <AgentRichText ariaLabel={ariaLabel} className={className} content={text}/>
  const plain = (mentions ?? []).reduce((result, item) => item.type === 'issue' ? result.split(`@${item.label}`).join(item.label) : result, text)
  return <AgentAnswerText ariaLabel={ariaLabel} className={className ?? 'agent-rich-text'} data={data} markdown={plain}/>
}

/** A sent message with its @-mentions shown as chips (stored mentions, or issue identifiers). */
function MentionedText({ data, mentions, text }: { data: BootstrapData; mentions?: AgentMessage['mentions']; text: string }) {
  const tokens = mentions?.length ? [] : [...new Set(text.match(/@[A-Z][A-Z0-9]*-\d+/g) ?? [])]
  const issues = useIssuesById(mentions?.length ? mentions.filter(item => item.type === 'issue').map(item => item.id) : tokens.map(token => token.slice(1)), data)
  const chips = mentions?.length
    ? mentions.map(item => ({ token: `@${item.label}`, mention: item }))
    : tokens.flatMap(token => {
        const issue = issues.get(token.slice(1))
        return issue ? [{ token, mention: { type: 'issue' as const, id: token.slice(1), label: issue.identifier } }] : []
      })
  if (!chips.length) return <>{text}</>
  const pattern = new RegExp(`(${chips.map(item => item.token.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')).sort((a, b) => b.length - a.length).join('|')})`)
  return <>{text.split(pattern).map((part, index) => {
    const chip = chips.find(item => item.token === part)
    if (!chip) return <span key={index}>{part}</span>
    const { mention } = chip
    const issue = mention.type === 'issue' ? issues.get(mention.id) : undefined
    return <span key={index} className={styles.sentMention} data-i18n-ignore>
      {mentionIcon(mention, data, issue)}
      {issue ? <><span>{issue.identifier}</span> {issue.title}</> : mention.label}
    </span>
  })}</>
}
