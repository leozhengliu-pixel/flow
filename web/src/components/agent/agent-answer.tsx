import { useEffect, useMemo, useRef } from 'react'
import { CalendarIcon, NoAssigneeIcon, PriorityIcon, ProjectIcon, StatusIcon } from '@/components/issue/issue-icons'
import { DocumentGlyph } from '@/components/documents/document-icon'
import { AppLink } from '@/components/ui/app-link'
import { FlowGlyph } from '@/components/ui/menu-glyphs'
import { UserAvatar } from '@/components/ui/user-avatar'
import { ViewGlyph } from '@/components/views/view-icon-picker'
import { useI18n } from '@/i18n/i18n'
import type { BootstrapData } from '@/types/flow'
import { linkAgentEntities } from './agent-answer-content'
import { AgentEntityDataContext, agentEntityHref } from './agent-entity-data'
import { useAgentEntity } from './agent-entity-fetch'
import { AgentEntityHover } from './agent-entity-hover'
import { resolveAgentEntity, type AgentEntity, type AgentEntityTarget } from './agent-entity-refs'
import { AgentRichText } from './agent-rich-text'
import styles from './agent-answer.module.css'

/**
 * Assistant markdown with every resource reference (issues, projects, initiatives, documents, people, teams, cycles,
 * labels, milestones, customers, releases, views, reviews, updates and comments) rendered as inline entity chips.
 * Pass alreadyLinked for markdown returned by `parseAgentAnswer`.
 */
export function AgentAnswerText({ ariaLabel, className, data, markdown: text, alreadyLinked }: { alreadyLinked?: boolean; ariaLabel?: string; className: string; data?: BootstrapData; markdown: string | undefined }) {
  const markdown = text ?? ''
  const linked = useMemo(() => data && !alreadyLinked ? linkAgentEntities(markdown, data, { all: true }).markdown : markdown, [alreadyLinked, data, markdown])
  return (
    <AgentEntityDataContext.Provider value={data}>
      <AgentRichText ariaLabel={ariaLabel} className={className} content={linked} />
    </AgentEntityDataContext.Provider>
  )
}

/** The resources an answer references, as the reference app lists them under the text: issues as rows, documents and views as cards. */
export function AgentReferencedResources({ data, references, exclude = [] }: { data?: BootstrapData; references: AgentEntityTarget[]; exclude?: string[] }) {
  if (!data) return null
  // Issues, documents and views the reply created or edited already have their result card (the reference app shows only the card).
  const issues = references.filter(reference => {
    if (reference.kind !== 'issue') return false
    const resolved = resolveAgentEntity(data, reference)
    const id = resolved?.kind === 'issue' ? resolved.issue.id : reference.id
    return !exclude.includes(`issue:${id}`) && !exclude.includes(`issue:${reference.id}`)
  })
  const cards = references.filter(reference => (reference.kind === 'document' || reference.kind === 'view') && !exclude.includes(`${reference.kind}:${reference.id}`))
  if (issues.length < 2 && !cards.length) return null
  return (
    <>
      {issues.length >= 2 && <AgentReferencedIssues data={data} references={issues}/>}
      {cards.map(reference => <AgentReferencedCard data={data} key={`${reference.kind}:${reference.id}`} reference={reference}/>)}
    </>
  )
}

/** The reference app's list of the issues an answer references (shown when it names two or more). */
function AgentReferencedIssues({ data, references }: { data: BootstrapData; references: AgentEntityTarget[] }) {
  const { t } = useI18n()
  return (
    <ul aria-label={t('Referenced issues')} className={styles.references}>
      {references.map(reference => <AgentReferencedIssueRow data={data} key={reference.id} reference={reference}/>)}
    </ul>
  )
}

function AgentReferencedIssueRow({ data, reference }: { data: BootstrapData; reference: AgentEntityTarget }) {
  const state = useAgentEntity(data, reference)
  if (state.status !== 'ready' || state.entity.kind !== 'issue') return null
  const { issue } = state.entity
  const assignee = issue.assignee?.displayName || issue.assignee?.name
  return (
    <li>
      <AgentEntityHover data={data} entity={state.entity}>
        <AppLink className={styles.referenceRow} data-agent-entity="issue" data-i18n-ignore href={agentEntityHref(data, state.entity)}>
          <span aria-hidden="true"/>
          <PriorityIcon priority={issue.priority} size={14}/>
          <span className={styles.entityIdentifier}>{issue.identifier}</span>
          <span className={styles.referenceTitleCell}>
            <StatusIcon size={14} state={issue.state}/>
            <span className={styles.referenceTitle}>{issue.title}</span>
          </span>
          {assignee ? <UserAvatar avatarUrl={issue.assignee?.avatarUrl} className={styles.referenceAvatar} name={assignee} userId={issue.assignee?.id}/> : <NoAssigneeIcon className={styles.dim} size={16}/>}
          <span aria-hidden="true"/>
        </AppLink>
      </AgentEntityHover>
    </li>
  )
}

function cardParts(entity: AgentEntity, data: BootstrapData, t: (source: string) => string, formatDate: (value: Date | string | number, options?: Intl.DateTimeFormatOptions) => string) {
  const date = (value: string) => formatDate(value, { month: 'short', day: 'numeric' })
  if (entity.kind === 'document') {
    const { document } = entity
    const project = (data.projects ?? []).find(item => (document.projectIds ?? []).includes(item.id))
    const creator = document.creator?.displayName || document.creator?.name
    return {
      icon: <DocumentGlyph document={document}/>,
      title: document.title,
      project,
      detail: (creator ? t('Last edited {date} by {name}').replace('{name}', () => creator) : t('Last edited {date}')).replace('{date}', () => date(document.updatedAt)),
    }
  }
  if (entity.kind === 'view') {
    const { view } = entity
    const owner = (data.users ?? []).find(user => user.id === view.ownerId)
    return {
      icon: <ViewGlyph color={view.color} icon={view.icon}/>,
      title: view.name,
      owner,
      detail: t('Last updated {date}').replace('{date}', () => date(view.updatedAt)),
    }
  }
  return undefined
}

/** The reference app's embedded document / view card: icon and title, then where it lives and when it last changed. */
function AgentReferencedCard({ data, reference }: { data: BootstrapData; reference: AgentEntityTarget }) {
  const { formatDate, t } = useI18n()
  const state = useAgentEntity(data, reference)
  if (state.status !== 'ready') return null
  const parts = cardParts(state.entity, data, t, formatDate)
  if (!parts) return null
  const owner = 'owner' in parts ? parts.owner : undefined
  const project = 'project' in parts ? parts.project : undefined
  return (
    <AgentEntityHover data={data} entity={state.entity}>
      <AppLink className={styles.referenceCard} data-agent-entity={state.entity.kind} data-i18n-ignore href={agentEntityHref(data, state.entity)}>
        <span className={styles.referenceCardTitle}>{parts.icon}<span>{parts.title}</span></span>
        <span className={styles.referenceCardMeta}>
          {project && <span className={styles.referenceCardRow} data-i18n-ignore><ProjectIcon size={16} style={{ color: project.color }}/>{project.name}</span>}
          {owner && <span className={styles.referenceCardRow}><UserAvatar avatarUrl={owner.avatarUrl} className={styles.referenceAvatar} name={owner.displayName || owner.name} userId={owner.id}/>{owner.displayName || owner.name}</span>}
          <span className={styles.referenceCardRow}><CalendarIcon className={styles.dim} size={16} variant="start"/>{parts.detail}</span>
        </span>
      </AppLink>
    </AgentEntityHover>
  )
}

/**
 * The reference app's option pills under an agent reply ("Choose an option"): follow-up suggestions and the options of a question
 * the agent stopped on (ask_user). Picking one sends it; once a question is answered the pills collapse into the chosen
 * one with a check. A `recommended` option (e.g. the coding session's leading repository) is preselected while the
 * question is open: it carries a "Recommended" tag and takes focus (unless the viewer is typing elsewhere), so Enter
 * confirms it.
 */
export function AgentChoicePills({ choices, selected, recommended, disabled = false, onSelect }: { choices: { label: string; value: string }[]; selected?: string; /** The value preselected while unanswered. */ recommended?: string; disabled?: boolean; onSelect?: (choice: { label: string; value: string }) => void }) {
  const { t } = useI18n()
  const shown = selected === undefined ? choices : choices.filter(choice => choice.value === selected)
  const open = selected === undefined && !disabled && Boolean(onSelect)
  const preselected = selected === undefined && recommended !== undefined && choices.some(choice => choice.value === recommended) ? recommended : undefined
  const preselectedRef = useRef<HTMLButtonElement>(null)
  useEffect(() => {
    const button = preselectedRef.current
    if (!open || !button) return
    // Never steal focus from a field (the reply composer) or another control the viewer is using.
    const active = document.activeElement
    if (active && active !== document.body && active !== button) return
    button.focus({ preventScroll: true })
  }, [open, preselected])
  if (!shown.length) return null
  return (
    <div className={styles.choices} data-agent-choices="">
      <div aria-label={t('Choose an option')} className={styles.choiceGroup} role="group">
        {shown.map(choice => {
          const isPreselected = choice.value === preselected
          return (
            <button
              aria-pressed={selected === undefined ? undefined : true}
              className={styles.choice}
              data-i18n-ignore
              data-recommended={isPreselected ? '' : undefined}
              data-selected={selected === undefined ? undefined : ''}
              disabled={disabled || selected !== undefined || !onSelect}
              key={choice.value}
              onClick={() => onSelect?.(choice)}
              ref={isPreselected ? preselectedRef : undefined}
              type="button"
            >
              <span className={styles.choiceLabel}>
                <span>{choice.label}</span>
                {isPreselected && <span className={styles.choiceTag}>{t('Recommended')}</span>}
                <span aria-hidden="true" className={styles.choiceCheck}><FlowGlyph name="resolveThread" size={14}/></span>
              </span>
            </button>
          )
        })}
      </div>
    </div>
  )
}

/** Follow-up suggestion pills under the latest answer; clicking one sends it as the next message. */
export function AgentSuggestionChips({ disabled = false, onSelect, suggestions }: { disabled?: boolean; onSelect: (suggestion: string) => void; suggestions: string[] }) {
  if (!suggestions.length) return null
  return <AgentChoicePills choices={suggestions.map(suggestion => ({ label: suggestion, value: suggestion }))} disabled={disabled} onSelect={choice => onSelect(choice.value)}/>
}
