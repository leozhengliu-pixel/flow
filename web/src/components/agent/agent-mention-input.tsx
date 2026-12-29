import { currentWriteSession } from '@/lib/api-client'
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent, type MutableRefObject, type ReactNode, type RefObject } from 'react'
import { createPortal } from 'react-dom'
import { FileText, Link2, PanelBottom } from 'lucide-react'
import { ProjectIcon, StatusIcon } from '@/components/issue/issue-icons'
import { useIssueCandidates } from '@/components/issue/use-issue-candidates'
import { fetchIssueRecord } from '@/lib/api'
import { avatarColor } from '@/components/issue/avatar-color'
import { isMacPlatform } from '@/components/project-detail/project-detail-shortcuts'
import { matchesSearch } from '@/lib/search-match'
import { UserAvatar } from '@/components/ui/user-avatar'
import { ViewGlyph } from '@/components/views/view-icon-picker'
import { useI18n } from '@/i18n/i18n'
import { AGENT_ATTACHMENT_ACCEPT, AGENT_UPLOAD_MAX_ITEMS, agentFileKind, agentUploadLimit, pastedAgentFiles, shrinkAgentImage } from './agent-attachments'
import { agentBlockMarkdown, splitAgentBlocks } from './agent-content-model'
import { emptyLine, fillAgentComposer, inlineBlock, isBlock, isEmptyLine, type BlockKind, type InlineBlock } from './agent-composer-dom'
import { AgentInlineEmbed } from './agent-inline-embed'
import { AgentInlineFile } from './agent-inline-file'
import { AgentInlineImage } from './agent-inline-image'
import { AgentInlineVideo } from './agent-inline-video'
import { toast } from '@/lib/toast'
import { withUploadLimit } from '@/lib/upload-limit'
import embedStyles from '@/components/editor/embeds/embed.module.css'
import type { EmbedSource } from '@/components/editor/embeds/embed-providers'
import { formattingMarkdown, planPaste } from './agent-paste'
import type { BootstrapData, Issue, PersonalAgentSkill, WorkflowState } from '@/types/flow'
import { mentionTriggerBeforeCaret } from '@/lib/mention-trigger'
import { agentSkillPath } from '@/lib/app-routes'
import { FlowGlyph } from '@/components/ui/menu-glyphs'
import styles from './agent-mention-input.module.css'
import { AgentSelectedTextIcon, AgentSkillsIcon } from './agent-icons'
import { AgentSlashMenu, type SlashAnchor, type SlashEntry } from './agent-slash-menu'
import { SLASH_SKILL_LIMIT, orderedAgentSkills, skillMatches, splitSkillTokens } from './agent-skill-menu'

export type AgentMention = { type: 'issue' | 'project' | 'document' | 'initiative' | 'user'; id: string; label: string }

/** A skill chip in the composer: the message runs with that skill (the reference app's "/" menu and "+ › Skill"). */
export type AgentSkillMention = { id: string; label: string }

type MentionOption = Omit<AgentMention, 'type'> & { type: AgentMention['type'] | 'skill'; key: string; detail?: string; icon: ReactNode; group: string }

type Chip = { el: HTMLElement; option: MentionOption }

/** What the upload endpoint returns for a file. */
export type AgentUpload = { name: string; contentType: string; size: number; url: string }

type MentionIssue = { id: string; identifier: string; title: string; state: Pick<WorkflowState, 'id' | 'name' | 'color' | 'type'> }

const GROUP_LIMIT = 5

/**
 * Agent composer with @-mentions: "@" opens a grouped picker of issues, projects, initiatives and documents,
 * and a choice becomes an inline chip. The plain-text value keeps "@identifier" / "@name" so the
 * message reads naturally, and the chosen resources are reported separately.
 */
export function AgentMentionInput({
  data,
  pageIssues = [],
  value,
  onChange,
  onSubmit,
  placeholder,
  disabled = false,
  ariaLabel,
  editorRef: externalRef,
  className,
  quote,
  onQuoteRemove,
  initialMentions,
  onTab,
  onPasteFiles,
  onUploadFile,
  insertFilesRef,
  onBusyChange,
  insertSkillRef,
}: {
  data: BootstrapData
  /** Issues from the current page, offered first under "This page". */
  pageIssues?: MentionIssue[]
  value: string
  /** `skills` are the skill chips in the message (they also read "/Name" in `value`); `mentions` leaves them out. */
  onChange: (value: string, mentions: AgentMention[], skills: AgentSkillMention[]) => void
  onSubmit: () => void
  placeholder: string
  disabled?: boolean
  ariaLabel: string
  /** Lets a host keep writing into the editor directly (drafts, edits). */
  editorRef?: RefObject<HTMLDivElement | null>
  className?: string
  /** Selected text shown as the reference app's "selected text" chip at the start of the composer. */
  quote?: string
  /** The user deleted the quote chip (Backspace or a cut). */
  onQuoteRemove?: () => void
  /** Mention chips the composer starts with, caret after them (the reference app's "Ask the reference app" on an "Issue created" toast). */
  initialMentions?: AgentMention[]
  /** Tab with no mention menu open; return true when the host handled it (e.g. toggling page context). */
  onTab?: () => boolean
  /** Files pasted into the composer (e.g. a screenshot) when it cannot upload them; without it a paste inserts plain text only. */
  onPasteFiles?: (files: File[]) => void
  /**
   * Uploads a file. With it, every pasted or attached file goes into the message itself, as the reference app does:
   * an image, video or file block uploaded at once and sent as Markdown (audio is ignored).
   */
  onUploadFile?: (file: File) => Promise<AgentUpload>
  /** Set to a function that inserts files at the caret (the attach button's files). */
  insertFilesRef?: MutableRefObject<((files: File[]) => void) | null>
  /** Whether files are still uploading; the host holds the message until they are done. */
  onBusyChange?: (busy: boolean) => void
  /** Set to a function that puts a skill chip in the message at the caret (the "+" menu's Skill submenu). */
  insertSkillRef?: MutableRefObject<((skill: PersonalAgentSkill) => void) | null>
}) {
  const { t } = useI18n()
  const editorRef = useRef<HTMLDivElement | null>(null)
  // The host's ref (if any) follows the editor element too.
  const attachEditor = useCallback((node: HTMLDivElement | null) => {
    editorRef.current = node
    if (externalRef) externalRef.current = node
  }, [externalRef])
  const [query, setQuery] = useState<string | null>(null)
  const [activeIndex, setActiveIndex] = useState(0)
  const [chips, setChips] = useState<Chip[]>([])
  const [empty, setEmpty] = useState(!value && !quote)
  const [quoteEl, setQuoteEl] = useState<HTMLElement | null>(null)
  const [blocks, setBlocks] = useState<InlineBlock[]>([])
  // A pasted link's popup ("Keep as link (Esc)", plus "Embed ... (Tab)" for a video or preview) while it is the latest edit.
  const [hint, setHint] = useState<{ link: HTMLAnchorElement; embed?: EmbedSource; active: 0 | 1 } | null>(null)
  const pasteAsText = useRef(false)
  // The "/" menu: the token being typed (a text node, where it starts, what follows the slash) and where the menu opens.
  const [slash, setSlash] = useState<{ query: string; node: Text; start: number; anchor: SlashAnchor } | null>(null)
  const [slashIndex, setSlashIndex] = useState(0)
  const dismissedSlash = useRef<{ node: Text; start: number } | null>(null)
  const retries = useRef(new Map<HTMLElement, () => void>())
  // The page only holds the issues it loaded, so fetch workspace issues while the menu is open.
  const candidates = useIssueCandidates(data, query !== null, query ?? '')

  const skillList = useMemo(() => orderedAgentSkills(data.agentSkills), [data.agentSkills])
  const options = useMemo(() => {
    if (query === null) return []
    const needle = query.toLocaleLowerCase()
    const matches = (text: string) => !needle || text.toLocaleLowerCase().includes(needle)
    const pageIds = new Set(pageIssues.map(issue => issue.id))
    const issue = (item: MentionIssue, group: string): MentionOption => ({ key: `issue:${item.id}`, type: 'issue', id: item.id, label: item.identifier, detail: item.title, icon: <StatusIcon state={item.state} size={14}/>, group })
    // "DEV-2" lists DEV-2 itself first (then DEV-2…), before the slice cuts the list.
    const ranked = <T extends MentionIssue>(items: T[]) => needle ? items.map((item, index) => ({ item, index, rank: issueMentionRank(item.identifier, needle) })).sort((a, b) => a.rank - b.rank || a.index - b.index).map(entry => entry.item) : items
    const page = ranked(pageIssues.filter(item => matches(`${item.identifier} ${item.title}`))).map(item => issue(item, 'This page'))
    const users = data.users.filter(item => item.active && !item.app && matches(`${item.displayName} ${item.name} ${item.email}`)).slice(0, GROUP_LIMIT).map((item): MentionOption => ({ key: `user:${item.id}`, type: 'user', id: item.id, label: item.displayName, icon: <UserAvatar className={styles.avatar} avatarUrl={item.avatarUrl} color={avatarColor(item.id)} name={item.displayName}/>, group: 'Users' }))
    const issues = ranked(candidates.filter(item => !pageIds.has(item.id) && !item.archivedAt && matches(`${item.identifier} ${item.title}`))).slice(0, GROUP_LIMIT).map(item => issue(item, 'Issues'))
    const projects = needle ? data.projects.filter(item => !item.archivedAt && matches(item.name)).slice(0, GROUP_LIMIT).map((item): MentionOption => ({ key: `project:${item.id}`, type: 'project', id: item.id, label: item.name, icon: <ProjectIcon size={14} style={{ color: item.color }}/>, group: 'Projects' })) : []
    const initiatives = needle ? (data.initiatives ?? []).filter(item => matches(item.name)).slice(0, GROUP_LIMIT).map((item): MentionOption => ({ key: `initiative:${item.id}`, type: 'initiative', id: item.id, label: item.name, icon: <ViewGlyph color={item.color} icon={item.icon || 'Initiative'}/>, group: 'Initiatives' })) : []
    const documents = needle ? (data.documents ?? []).filter(item => matches(item.title)).slice(0, GROUP_LIMIT).map((item): MentionOption => ({ key: `document:${item.id}`, type: 'document', id: item.id, label: item.title, icon: <FileText size={14}/>, group: 'Documents' })) : []
    return [...page, ...users, ...issues, ...projects, ...initiatives, ...documents]
  }, [candidates, data.documents, data.initiatives, data.projects, data.users, pageIssues, query])

  const [activeQuery, setActiveQuery] = useState(query)
  if (activeQuery !== query) {
    setActiveQuery(query)
    setActiveIndex(0)
  }
  const slashQuery = slash?.query ?? null
  const [activeSlashQuery, setActiveSlashQuery] = useState(slashQuery)
  if (activeSlashQuery !== slashQuery) {
    setActiveSlashQuery(slashQuery)
    setSlashIndex(0)
  }

  const read = useCallback(() => {
    const editor = editorRef.current
    if (!editor) return { text: '', mentions: [] as AgentMention[], skills: [] as AgentSkillMention[] }
    const mentions: AgentMention[] = []
    const skills: AgentSkillMention[] = []
    const walk = (node: Node): string => {
      if (node.nodeType === Node.TEXT_NODE) return node.textContent ?? ''
      if (!(node instanceof HTMLElement)) return ''
      // The quote travels separately (the host puts it first, as a markdown quote).
      if (node.dataset.agentQuote !== undefined) return ''
      if (node.dataset.mentionId && node.dataset.mentionType === 'skill') {
        skills.push({ id: node.dataset.mentionId, label: node.dataset.mentionLabel ?? '' })
        return `/${node.dataset.mentionLabel ?? ''}`
      }
      if (node.dataset.mentionId) {
        mentions.push({ type: node.dataset.mentionType as AgentMention['type'], id: node.dataset.mentionId, label: node.dataset.mentionLabel ?? '' })
        return `@${node.dataset.mentionLabel ?? ''}`
      }
      if (isBlock(node)) return node.dataset.src ? agentBlockMarkdown({ kind: node.dataset.kind as BlockKind, name: node.dataset.name ?? '', src: node.dataset.src, size: node.dataset.size, type: node.dataset.type }) : ''
      if (node.tagName === 'BR') return '\n'
      const formatted = formattingMarkdown(node, walk)
      if (formatted !== undefined) return formatted
      const inner = [...node.childNodes].map(walk).join('')
      return node.tagName === 'DIV' && node !== editor ? `\n${inner}` : inner
    }
    const text = walk(editor).replace(/\u00a0/g, ' ').replace(/^ /, editor.querySelector('[data-agent-quote]') ? '' : ' ').replace(/\n{3,}/g, '\n\n')
    const unique = mentions.filter((item, index) => mentions.findIndex(other => other.type === item.type && other.id === item.id) === index)
    const uniqueSkills = skills.filter((item, index) => skills.findIndex(other => other.id === item.id) === index)
    return { text, mentions: unique, skills: uniqueSkills }
  }, [editorRef])

  const sync = useCallback(() => {
    const editor = editorRef.current
    if (!editor) return // An upload can finish after this composer was replaced.
    const { text, mentions, skills } = read()
    const quoted = Boolean(editor.querySelector('[data-agent-quote]'))
    const found = [...editor.querySelectorAll<HTMLElement>('[data-agent-block]')]
    setEmpty(!text.trim() && !mentions.length && !skills.length && !quoted && !found.length)
    setChips(current => current.filter(chip => chip.el.isConnected))
    // Blocks written in from outside (an edited message, a draft) join the ones pasted here.
    setBlocks(current => {
      const kept = current.filter(block => block.el.isConnected)
      current.filter(block => !block.el.isConnected && block.preview).forEach(block => URL.revokeObjectURL(block.preview!))
      const added = found.filter(el => !kept.some(block => block.el === el)).map((el): InlineBlock => ({ el, id: el.dataset.agentBlock!, kind: el.dataset.kind as BlockKind, name: el.dataset.name ?? '', src: el.dataset.src ?? '', size: Number(el.dataset.size) || 0, type: el.dataset.type ?? '' }))
      return added.length || kept.length !== current.length ? [...kept, ...added] : current
    })
    if (quote && !quoted) { setQuoteEl(null); onQuoteRemove?.() }
    onChange(text, mentions, skills)
  }, [editorRef, onChange, onQuoteRemove, quote, read])

  // The quote chip sits first in the editor with the caret after it's chip from "Ask agent".
  useLayoutEffect(() => {
    const editor = editorRef.current
    if (!editor) return
    const existing = editor.querySelector<HTMLElement>('[data-agent-quote]')
    if (!quote) { if (existing) { existing.remove(); setQuoteEl(null) } return }
    if (existing) { existing.dataset.agentQuote = quote; setQuoteEl(existing); return }
    const chip = document.createElement('span')
    chip.setAttribute('contenteditable', 'false')
    chip.className = styles.quoteChip
    chip.dataset.agentQuote = quote
    editor.insertBefore(chip, editor.firstChild)
    const after = document.createTextNode('\u00a0')
    editor.insertBefore(after, chip.nextSibling)
    setQuoteEl(chip)
    setEmpty(false)
  }, [editorRef, quote])

  // Like the reference app, "Ask agent" on a selection moves the caret into the composer, right after the chip (once it is usable).
  const focusedQuote = useRef<string | undefined>(undefined)
  useLayoutEffect(() => {
    const editor = editorRef.current
    const chip = editor?.querySelector<HTMLElement>('[data-agent-quote]')
    if (!editor || !chip || !quote || disabled || focusedQuote.current === quote) return
    focusedQuote.current = quote
    editor.focus({ preventScroll: true })
    const range = document.createRange()
    range.setStartAfter(chip.nextSibling ?? chip)
    range.collapse(true)
    const selection = window.getSelection()
    selection?.removeAllRanges()
    selection?.addRange(range)
  }, [disabled, editorRef, quote])

  // Mentions handed over by the host (e.g. "Ask Flow" on an "Issue created" toast) become chips, caret after them.
  const seededMentions = useRef<AgentMention[] | undefined>(undefined)
  useLayoutEffect(() => {
    const editor = editorRef.current
    if (!editor || !initialMentions?.length || disabled || seededMentions.current === initialMentions) return
    seededMentions.current = initialMentions
    const added: Chip[] = []
    let after: Text | undefined
    for (const mention of initialMentions) {
      const issue = mention.type === 'issue' ? data.issues.find(item => item.id === mention.id) : undefined
      const option: MentionOption = { ...mention, key: `${mention.type}:${mention.id}`, group: '', detail: issue?.title, icon: issue ? <StatusIcon state={issue.state} size={14}/> : null }
      const chip = document.createElement('span')
      chip.contentEditable = 'false'
      chip.className = styles.chip
      chip.dataset.mentionType = mention.type
      chip.dataset.mentionId = mention.id
      chip.dataset.mentionLabel = mention.label
      after = document.createTextNode(' ')
      editor.append(chip, after)
      added.push({ el: chip, option })
    }
    setChips(current => [...current, ...added])
    editor.focus({ preventScroll: true })
    if (after) {
      const range = document.createRange()
      range.setStart(after, 1)
      range.collapse(true)
      const selection = window.getSelection()
      selection?.removeAllRanges()
      selection?.addRange(range)
    }
    sync()
  }, [data.issues, disabled, editorRef, initialMentions, sync])

  // Clear the editor when the host resets the value (after sending); restore plain drafts on mount.
  useLayoutEffect(() => {
    const editor = editorRef.current
    if (!editor) return
    const quoteChip = editor.querySelector('[data-agent-quote]')
    const typed = quoteChip ? (editor.textContent ?? '').slice((quoteChip.textContent ?? '').length).replace(/^\u00a0/, '') : editor.textContent
    const hasBlocks = Boolean(editor.querySelector('[data-agent-block]'))
    if (!value && (typed || hasBlocks)) {
      // Keep the quote chip: the host drops it (via `quote`) when the message is sent.
      editor.textContent = ''
      if (quoteChip) { editor.append(quoteChip, document.createTextNode('\u00a0')) }
      setChips([]); setBlocks(current => { current.forEach(block => block.preview && URL.revokeObjectURL(block.preview)); return [] }); setEmpty(!quoteChip); setQuery(null)
    }
    else if (value && !typed && !hasBlocks && !editor.querySelector('[data-mention-id]')) {
      const parts = splitSkillTokens(value, data.agentSkills)
      if (splitAgentBlocks(value).some(part => part.type !== 'text')) fillAgentComposer(editor, value)
      else if (parts.some(part => typeof part !== 'string')) {
        // A draft's "/Name" turns back into the skill's chip.
        const added: Chip[] = []
        for (const part of parts) {
          if (typeof part === 'string') { editor.append(document.createTextNode(part)); continue }
          const chip = skillChip(part)
          editor.append(chip.el)
          added.push(chip)
        }
        setChips(current => [...current, ...added])
      }
      else editor.append(document.createTextNode(value))
      setEmpty(false)
    }
  }, [data.agentSkills, editorRef, value])

  const detectQuery = () => {
    const selection = window.getSelection()
    const node = selection?.anchorNode
    if (!selection || !node || node.nodeType !== Node.TEXT_NODE || !editorRef.current?.contains(node)) { setQuery(null); setSlash(null); return }
    const before = (node.textContent ?? '').slice(0, selection.anchorOffset)
    const match = before.match(mentionTriggerBeforeCaret(40))
    setQuery(match ? match[1] : null)
    // "/" at the start of the text or after a space opens the skills and commands menu; Escape keeps that token closed.
    const slashMatch = match ? null : before.match(/(?:^|\s)\/([^\s/]{0,40})$/)
    if (!slashMatch) { dismissedSlash.current = null; setSlash(null); return }
    const start = selection.anchorOffset - slashMatch[1].length - 1
    const dismissed = dismissedSlash.current
    if (dismissed && dismissed.node === node && dismissed.start === start) { setSlash(null); return }
    const range = document.createRange()
    range.setStart(node, start)
    range.setEnd(node, start + 1)
    const box = typeof range.getBoundingClientRect === 'function' ? range.getBoundingClientRect() : editorRef.current!.getBoundingClientRect()
    const middle = box.top + box.height / 2
    const anchor: SlashAnchor = { left: Math.max(8, Math.min(box.left - 4, window.innerWidth - 227 - 8)), top: middle + 16, lineTop: middle - 12 }
    setSlash(current => current && current.node === node && current.start === start && current.query === slashMatch[1] && current.anchor.left === anchor.left && current.anchor.top === anchor.top ? current : { query: slashMatch[1], node: node as Text, start, anchor })
  }

  const skillOption = (skill: Pick<PersonalAgentSkill, 'id' | 'name'>): MentionOption => ({ key: `skill:${skill.id}`, type: 'skill', id: skill.id, label: skill.name, icon: <AgentSkillsIcon size={14}/>, group: '' })

  /** A skill's chip element, as the "/" menu, the "+" menu and a restored draft put it in the message. */
  const skillChip = (skill: Pick<PersonalAgentSkill, 'id' | 'name'>): Chip => {
    const option = skillOption(skill)
    const el = document.createElement('span')
    el.contentEditable = 'false'
    el.className = `${styles.chip} ${styles.skillChip}`
    el.dataset.mentionType = 'skill'
    el.dataset.mentionId = skill.id
    el.dataset.mentionLabel = skill.name
    return { el, option }
  }

  const choose = (option: MentionOption, trigger = '@') => {
    const selection = window.getSelection()
    const node = selection?.anchorNode
    if (!selection || !node || node.nodeType !== Node.TEXT_NODE) return
    const text = node.textContent ?? ''
    const caret = selection.anchorOffset
    const start = text.slice(0, caret).lastIndexOf(trigger)
    if (start < 0) return
    const chip = document.createElement('span')
    chip.contentEditable = 'false'
    chip.className = option.type === 'skill' ? `${styles.chip} ${styles.skillChip}` : styles.chip
    chip.dataset.mentionType = option.type
    chip.dataset.mentionId = option.id
    chip.dataset.mentionLabel = option.label
    const after = document.createTextNode(`\u00a0${text.slice(caret)}`)
    node.textContent = text.slice(0, start)
    const parent = node.parentNode!
    parent.insertBefore(after, node.nextSibling)
    parent.insertBefore(chip, after)
    const range = document.createRange()
    range.setStart(after, 1)
    range.collapse(true)
    selection.removeAllRanges()
    selection.addRange(range)
    setChips(current => [...current, { el: chip, option }])
    setQuery(null)
    setSlash(null)
    sync()
  }

  type PendingUpload = { kind: BlockKind; name: string; size: number; type: string; preview?: string; produce: () => Promise<File>; remote?: boolean }

  const startUpload = useCallback((block: HTMLElement, item: PendingUpload) => {
    const session = currentWriteSession()
    const run = () => {
      setBlocks(current => current.map(entry => entry.el === block ? { ...entry, failed: false } : entry))
      void item.produce().then(ready => {
        session.throwIfAborted()
        const limit = agentUploadLimit(ready)
        if (ready.size > limit) throw new Error(withUploadLimit(t("Files over {size} can't be attached"), limit))
        return onUploadFile!(ready)
      }).then(upload => {
        block.dataset.src = upload.url
        block.dataset.name = upload.name || item.name
        block.dataset.size = String(upload.size)
        block.dataset.type = upload.contentType
        if (item.preview) URL.revokeObjectURL(item.preview)
        setBlocks(current => current.map(entry => entry.el === block ? { ...entry, preview: undefined, failed: false, src: upload.url, name: upload.name || item.name, size: upload.size, type: upload.contentType } : entry))
        sync()
      }).catch((error: unknown) => {
        // A picture fetched from a web page stays, with Retry; a file the user picked is simply dropped.
        if (item.remote && block.isConnected) { setBlocks(current => current.map(entry => entry.el === block ? { ...entry, failed: true } : entry)); return }
        block.remove()
        sync()
        toast.error(error instanceof Error ? error.message : t('Could not upload file'))
      })
    }
    retries.current.set(block, run)
    run()
  }, [onUploadFile, sync, t])

  // Blocks go in after the line holding the caret (at the end without one), followed by a line to type on.
  const insertUploads = useCallback((items: PendingUpload[]) => {
    const editor = editorRef.current
    if (!editor || !onUploadFile || disabled || !items.length) return
    const room = AGENT_UPLOAD_MAX_ITEMS - editor.querySelectorAll('[data-agent-block]').length
    if (items.length > room) toast.error(t('A message can carry up to 8 files'), { id: 'agent-attachment-limit' })
    const selection = window.getSelection()
    const caret = selection?.rangeCount && editor.contains(selection.getRangeAt(0).startContainer) ? selection.getRangeAt(0).startContainer : null
    let line: Node | null = caret ?? editor.lastChild
    while (line && line.parentNode !== editor) line = line.parentNode
    // The empty line after a block is where the next blocks go, ahead of it, so they stack 22px apart.
    const trailing = isEmptyLine(line) && isBlock(line!.previousSibling) ? line as HTMLElement : null
    const before = trailing ?? line?.nextSibling ?? null
    let focus: HTMLElement | null = trailing
    let inserted = false
    for (const item of items.slice(0, Math.max(0, room))) {
      const block = inlineBlock(item.kind, item.name, '', item.size, item.type)
      editor.insertBefore(block, before)
      inserted = true
      setBlocks(current => [...current, { el: block, id: block.dataset.agentBlock!, kind: item.kind, name: item.name, src: '', size: item.size, type: item.type, preview: item.preview }])
      startUpload(block, item)
    }
    if (inserted && !trailing && !isBlock(before)) {
      focus = emptyLine()
      editor.insertBefore(focus, before)
    }
    if (focus) {
      editor.focus({ preventScroll: true })
      const range = document.createRange()
      range.setStart(focus, 0)
      range.collapse(true)
      selection?.removeAllRanges()
      selection?.addRange(range)
      focus.scrollIntoView?.({ block: 'nearest' })
    }
    sync()
  }, [disabled, editorRef, onUploadFile, startUpload, sync, t])

  const insertFiles = useCallback((picked: File[]) => {
    insertUploads(picked.filter(file => agentFileKind(file) !== 'audio').map((file): PendingUpload => {
      const kind = agentFileKind(file) as BlockKind
      return { kind, name: file.name, size: file.size, type: file.type, preview: kind === 'file' ? undefined : URL.createObjectURL(file), produce: () => kind === 'image' ? shrinkAgentImage(file) : Promise.resolve(file) }
    }))
  }, [insertUploads])

  // A picture copied from a web page (html with only an <img>) is downloaded and uploaded like a pasted file.
  const insertRemoteImage = useCallback((src: string) => {
    insertUploads([{
      kind: 'image', name: decodeURIComponent(new URL(src).pathname.split('/').pop() || 'image'), size: 0, type: '', preview: src, remote: true,
      produce: async () => {
        const response = await fetch(src)
        const blob = response.ok ? await response.blob() : undefined
        if (!blob?.type.startsWith('image/')) throw new Error('not an image')
        const name = decodeURIComponent(new URL(src).pathname.split('/').pop() || '') || `image.${blob.type.split('/')[1]?.split('+')[0] || 'png'}`
        return shrinkAgentImage(new File([blob], name, { type: blob.type }))
      },
    }])
  }, [insertUploads])

  useEffect(() => {
    if (!insertFilesRef) return
    insertFilesRef.current = insertFiles
    return () => { insertFilesRef.current = null }
  }, [insertFiles, insertFilesRef])

  const uploading = blocks.some(block => !block.src && !block.failed)
  useEffect(() => { onBusyChange?.(uploading) }, [onBusyChange, uploading])

  const placeCaret = (node: Node, offset?: number) => {
    const selection = window.getSelection()
    const range = document.createRange()
    if (offset === undefined) range.setStartAfter(node); else range.setStart(node, offset)
    range.collapse(true)
    selection?.removeAllRanges()
    selection?.addRange(range)
  }

  /** The caret's range when it is in the composer's own text, else the end of the composer. */
  const pasteRange = () => {
    const editor = editorRef.current!
    const selection = window.getSelection()
    const range = selection?.rangeCount ? selection.getRangeAt(0) : undefined
    const inside = range && editor.contains(range.commonAncestorContainer) && !(range.commonAncestorContainer.parentElement?.closest('[contenteditable=false]') && range.commonAncestorContainer.parentElement.closest('[contenteditable=false]') !== editor)
    if (inside) return range
    const end = document.createRange()
    end.selectNodeContents(editor)
    end.collapse(false)
    return end
  }

  /** Rich text and Markdown go in as elements; a line of lists or code ends with a fresh line to carry on typing. */
  const insertFragment = (fragment: DocumentFragment) => {
    const editor = editorRef.current
    if (!editor) return
    editor.focus({ preventScroll: true })
    const range = pasteRange()
    range.deleteContents()
    const last = fragment.lastChild!
    range.insertNode(fragment)
    if (last instanceof HTMLElement && ['UL', 'OL', 'PRE'].includes(last.tagName)) {
      const line = emptyLine()
      last.after(line)
      placeCaret(line, 0)
    } else placeCaret(last)
    setQuery(null)
    sync()
  }

  const insertChip = (option: MentionOption, replace?: HTMLAnchorElement) => {
    const editor = editorRef.current
    if (!editor || (replace && !editor.contains(replace))) return
    const chip = document.createElement('span')
    chip.contentEditable = 'false'
    chip.className = option.type === 'skill' ? `${styles.chip} ${styles.skillChip}` : styles.chip
    chip.dataset.mentionType = option.type
    chip.dataset.mentionId = option.id
    chip.dataset.mentionLabel = option.label
    if (replace) {
      replace.replaceWith(chip)
      setHint(current => current?.link === replace ? null : current)
    } else {
      editor.focus({ preventScroll: true })
      const range = pasteRange()
      range.deleteContents()
      const after = document.createTextNode(' ')
      range.insertNode(after)
      range.insertNode(chip)
      placeCaret(after, 1)
    }
    setChips(current => [...current, { el: chip, option }])
    sync()
  }

  /** A line with only the link on it can become an embed (the reference app offers it for an otherwise empty paragraph). */
  const aloneOnLine = (link: HTMLElement) => {
    const edge = (node: Node | null, step: 'previousSibling' | 'nextSibling') => {
      for (let current = node; current; current = current[step]) {
        if (current instanceof HTMLElement && (current.tagName === 'BR' || current.tagName === 'DIV')) return true
        if (current.textContent?.trim()) return false
      }
      return true
    }
    return link.parentNode === editorRef.current ? edge(link.previousSibling, 'previousSibling') && edge(link.nextSibling, 'nextSibling') : link.parentElement?.tagName === 'DIV' && link.parentElement.textContent === link.textContent
  }

  const insertLink = (href: string, embed?: EmbedSource) => {
    const editor = editorRef.current
    if (!editor) return
    editor.focus({ preventScroll: true })
    const range = pasteRange()
    range.deleteContents()
    const link = document.createElement('a')
    link.setAttribute('href', href)
    link.textContent = href
    const space = document.createTextNode(' ')
    range.insertNode(space)
    range.insertNode(link)
    placeCaret(space)
    setQuery(null)
    sync()
    setHint({ link, embed: embed && aloneOnLine(link) ? embed : undefined, active: 0 })
    return link
  }

  /** Tab on the link popup: the link's line becomes an embedded player or preview, with a line after it to type on. */
  const acceptEmbed = () => {
    const editor = editorRef.current
    if (!hint?.embed || !editor || !hint.link.isConnected) return
    const { link, embed } = hint
    const src = link.getAttribute('href') ?? ''
    const block = inlineBlock('embed', src, src, 0, embed.provider)
    const line = link.parentNode === editor ? link : link.parentNode!
    if (link.nextSibling instanceof Text && link.nextSibling.data === ' ') link.nextSibling.remove()
    if (line.nextSibling instanceof HTMLBRElement) line.nextSibling.remove()
    line.parentNode!.replaceChild(block, line)
    const next = block.nextSibling
    const target = isEmptyLine(next) ? next as HTMLElement : emptyLine()
    if (target !== next) block.after(target)
    setBlocks(current => [...current, { el: block, id: block.dataset.agentBlock!, kind: 'embed', name: src, src, size: 0, type: embed.provider }])
    setHint(null)
    editor.focus({ preventScroll: true })
    placeCaret(target, 0)
    sync()
  }

  const pasteUrl = (url: Extract<ReturnType<typeof planPaste>, { kind: 'url' }>['url']) => {
    if (url.kind === 'issue') {
      if (new URL(url.href).pathname.split('/')[1] !== encodeURIComponent(data.workspace.urlKey)) { insertLink(url.href); return }
      const option = (issue: Issue): MentionOption => ({ type: 'issue', id: issue.id, label: issue.identifier, key: `issue:${issue.id}`, group: '', detail: issue.title, icon: <StatusIcon state={issue.state} size={14}/> })
      const issue = data.issues.find(item => item.identifier.toUpperCase() === url.identifier)
      if (issue) { insertChip(option(issue)); return }
      const link = insertLink(url.href)
      if (link && data.issueCollectionPaged) {
        void fetchIssueRecord(url.identifier, undefined, data.workspace.urlKey).then(issue => insertChip(option(issue), link)).catch(() => undefined)
      }
      return
    }
    insertLink(url.href, url.embed)
  }

  const removeBlock = (el: HTMLElement) => {
    // The line typed after a lone block goes with it when it is empty.
    const next = el.nextSibling
    if (isEmptyLine(next) && !isBlock(el.previousSibling)) (next as HTMLElement).remove()
    el.remove()
    sync()
  }

  /** Files for the message from the system picker, like the attach shortcut (only with an upload path). */
  const pickFiles = (accept?: string) => {
    const input = document.createElement('input')
    input.type = 'file'
    input.multiple = true
    if (accept) input.accept = accept
    input.addEventListener('change', () => insertFiles([...(input.files ?? [])]))
    input.click()
  }

  const attachKeys = isMacPlatform() ? '⌘ ⇧ U' : 'Ctrl Shift U'
  const slashEntries = useMemo<SlashEntry[]>(() => {
    if (!slash) return []
    const needle = slash.query
    const skills = (needle ? skillList.filter(skill => skillMatches(skill, needle)) : skillList.slice(0, SLASH_SKILL_LIMIT)).map((skill): SlashEntry => ({ kind: 'skill', key: `skill:${skill.id}`, skill }))
    const commands: SlashEntry[] = onUploadFile ? [
      { kind: 'command', key: 'media', label: 'Insert media…', icon: <FlowGlyph name="attach" size={16}/>, group: 1, run: () => pickFiles('image/*,video/*') },
      { kind: 'command', key: 'files', label: 'Attach files…', icon: <FlowGlyph name="attach" size={16}/>, shortcut: attachKeys, group: 1, run: () => pickFiles(AGENT_ATTACHMENT_ACCEPT) },
    ] : []
    return [...skills, ...commands.filter(command => command.kind === 'command' && matchesSearch(needle, [command.label], t, { fuzzy: true }))]
    // eslint-disable-next-line react-hooks/exhaustive-deps -- pickFiles only reads insertFiles, which is stable per upload path
  }, [attachKeys, onUploadFile, skillList, slash, t])

  /** Takes the "/query" token out of the text, caret where it was. */
  const dropSlashToken = () => {
    if (!slash || !slash.node.isConnected) return
    const text = slash.node.textContent ?? ''
    slash.node.textContent = text.slice(0, slash.start) + text.slice(slash.start + 1 + slash.query.length)
    placeCaret(slash.node, slash.start)
    setSlash(null)
    sync()
  }

  const chooseSlash = (entry: SlashEntry) => {
    if (entry.kind === 'skill') { choose(skillOption(entry.skill), '/'); return }
    dropSlashToken()
    entry.run()
  }

  const dismissSlash = () => {
    if (slash) dismissedSlash.current = { node: slash.node, start: slash.start }
    setSlash(null)
  }

  // The "+" menu's Skill submenu puts a skill chip at the caret (the end of the message without one).
  useEffect(() => {
    if (!insertSkillRef) return
    insertSkillRef.current = skill => {
      const editor = editorRef.current
      if (!editor) return
      const present = [...editor.querySelectorAll<HTMLElement>('[data-mention-type="skill"]')].some(chip => chip.dataset.mentionId === skill.id)
      if (present) { editor.focus({ preventScroll: true }); return }
      insertChip(skillOption(skill))
    }
    return () => { insertSkillRef.current = null }
    // eslint-disable-next-line react-hooks/exhaustive-deps -- insertChip and skillOption are rebuilt every render and read refs only
  }, [insertSkillRef, editorRef])

  const onKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    if (event.nativeEvent.isComposing) return
    pasteAsText.current = (event.ctrlKey || event.metaKey) && event.shiftKey && event.key.toLowerCase() === 'v'
    if (hint && !['Shift', 'Control', 'Alt', 'Meta'].includes(event.key)) {
      if (event.key === 'Tab' && !event.shiftKey && hint.embed) { event.preventDefault(); acceptEmbed(); return }
      if (event.key === 'Escape') { event.preventDefault(); event.stopPropagation(); setHint(null); return }
      if ((event.key === 'ArrowDown' || event.key === 'ArrowUp') && hint.embed) { event.preventDefault(); setHint({ ...hint, active: hint.active ? 0 : 1 }); return }
      setHint(null)
    }
    if (slash) {
      if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
        event.preventDefault()
        if (slashEntries.length) setSlashIndex(index => (index + (event.key === 'ArrowDown' ? 1 : -1) + slashEntries.length) % slashEntries.length)
        return
      }
      if (event.key === 'Enter' || event.key === 'Tab') { event.preventDefault(); if (slashEntries[slashIndex]) chooseSlash(slashEntries[slashIndex]); else dismissSlash(); return }
      if (event.key === 'Escape') { event.preventDefault(); event.stopPropagation(); dismissSlash(); return }
    }
    if (query !== null && options.length) {
      if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
        event.preventDefault()
        setActiveIndex(index => (index + (event.key === 'ArrowDown' ? 1 : -1) + options.length) % options.length)
        return
      }
      if (event.key === 'Enter' || event.key === 'Tab') { event.preventDefault(); choose(options[activeIndex]); return }
    }
    if (query !== null && event.key === 'Escape') { event.preventDefault(); event.stopPropagation(); setQuery(null); return }
    // With the menu open and nothing to pick, Enter just closes it rather than sending.
    if (query !== null && event.key === 'Enter') { event.preventDefault(); setQuery(null); return }
    if (event.key === 'Tab' && !event.shiftKey && query === null && onTab?.()) { event.preventDefault(); return }
    if (event.key === 'Enter' && !event.shiftKey) { event.preventDefault(); onSubmit() }
  }

  let lastGroup = ''
  // The menu lives in a portal so scroll containers around the editor cannot clip it. It sits above the editor, positioned
  // on every commit (the editor can move or resize between renders).
  const placeMenu = (menu: HTMLDivElement | null) => {
    const anchor = editorRef.current?.getBoundingClientRect()
    if (!menu || !anchor) return
    menu.style.left = `${Math.max(8, anchor.left - 12)}px`
    menu.style.bottom = `${window.innerHeight - anchor.top + 12}px`
  }
  return <div className={styles.root}>
    {query !== null && createPortal(
      <div className={styles.menu} ref={placeMenu} role="listbox" aria-label={t('Mention')} onMouseDown={event => event.preventDefault()}>
        {options.length ? options.map((option, index) => {
          const heading = option.group !== lastGroup ? option.group : ''
          lastGroup = option.group
          return <div key={option.key}>
            {heading && <div className={styles.group}>{t(heading)}</div>}
            <button type="button" role="option" aria-selected={index === activeIndex} className={styles.option} onMouseMove={() => setActiveIndex(index)} onClick={() => choose(option)}>
              <span className={styles.optionIcon}>{option.icon}</span>
              {option.detail ? <><span className={styles.identifier} data-i18n-ignore>{option.label}</span><span className={styles.title} data-i18n-ignore>{option.detail}</span></> : <span className={styles.title} data-i18n-ignore>{option.label}</span>}
            </button>
          </div>
        }) : (
          <div className={styles.none}><span>{t('No results found')}</span><button type="button" onClick={() => setQuery(null)}>{t('Dismiss')}</button></div>
        )}
      </div>,
      document.body,
    )}
    {slash && <AgentSlashMenu activeIndex={slashIndex} anchor={slash.anchor} entries={slashEntries} onActive={setSlashIndex} onChoose={chooseSlash} onDismiss={dismissSlash} skillHref={skill => agentSkillPath(data.workspace.urlKey, skill.id)}/>}
    {hint && hint.link.isConnected && createPortal(<LinkHint hint={hint} onKeep={() => setHint(null)} onEmbed={acceptEmbed} onActive={active => setHint(current => current && { ...current, active })}/>, document.body)}
    <div
      ref={attachEditor}
      aria-label={ariaLabel}
      aria-multiline="true"
      className={className ? `${styles.editor} ${className}` : styles.editor}
      contentEditable={!disabled}
      aria-disabled={disabled || undefined}
      tabIndex={disabled ? -1 : undefined}
      data-empty={empty || undefined}
      data-placeholder={placeholder}
      role="textbox"
      suppressContentEditableWarning
      onInput={() => { setHint(null); sync(); detectQuery() }}
      onKeyUp={event => { if (!['ArrowDown', 'ArrowUp', 'Enter', 'Tab', 'Escape'].includes(event.key)) detectQuery() }}
      onClick={() => { setHint(null); detectQuery() }}
      onBlur={() => { setQuery(null); setSlash(null); setHint(null) }}
      onKeyDown={disabled ? undefined : onKeyDown}
      onPaste={event => {
        event.preventDefault()
        if (disabled) return
        const files = onPasteFiles || onUploadFile ? pastedAgentFiles(event.clipboardData) : []
        if (onUploadFile) insertFiles(files)
        else if (files.length) onPasteFiles?.(files)
        if (files.length) return
        const plain = event.clipboardData.getData('text/plain')
        // Inside a code block (and for Shift-paste) the text goes in as typed.
        const selection = window.getSelection()
        const inCode = Boolean(selection?.anchorNode && (selection.anchorNode instanceof Element ? selection.anchorNode : selection.anchorNode.parentElement)?.closest('pre'))
        const asText = pasteAsText.current
        pasteAsText.current = false
        const plan = inCode || asText ? { kind: 'text' as const } : planPaste(event.clipboardData, window.location.origin)
        if (plan.kind === 'image' && onUploadFile) insertRemoteImage(plan.src)
        else if (plan.kind === 'url') pasteUrl(plan.url)
        else if (plan.kind === 'fragment') insertFragment(plan.fragment)
        else document.execCommand('insertText', false, plain)
      }}
    />
    {quoteEl && quote && createPortal(<>
      <AgentSelectedTextIcon className={styles.quoteIcon}/>
      <span className={styles.quoteText} data-i18n-ignore>{quote}</span>
    </>, quoteEl, 'agent-quote')}
    {blocks.map(block => {
      const uploadingBlock = !block.src
      const src = block.src || block.preview || ''
      return createPortal(
        block.kind === 'image' ? <AgentInlineImage alt={block.name} editable failed={block.failed} onRemove={() => removeBlock(block.el)} onRetry={() => retries.current.get(block.el)?.()} src={src} uploading={uploadingBlock && !block.failed}/>
          : block.kind === 'embed' ? <AgentInlineEmbed editable onRemove={() => removeBlock(block.el)} src={block.src}/>
          : block.kind === 'video' ? <AgentInlineVideo editable name={block.name} onRemove={() => removeBlock(block.el)} src={src} uploading={uploadingBlock}/>
          : <AgentInlineFile contentType={block.type} editable name={block.name} onRemove={() => removeBlock(block.el)} size={block.size} src={src} uploading={uploadingBlock}/>,
        block.el,
        block.id,
      )
    })}
    {chips.map((chip, index) => createPortal(<>
      <span className={styles.chipIcon}>{chip.option.icon}</span>
      {chip.option.detail ? <><span className={styles.identifier}>{chip.option.label}</span> {chip.option.detail}</> : chip.option.label}
    </>, chip.el, `${chip.option.key}:${index}`))}
  </div>
}

/** How well an issue identifier answers a mention query: the exact identifier, then identifiers starting with it. */
function issueMentionRank(identifier: string, needle: string) {
  const key = identifier.toLocaleLowerCase()
  if (key === needle) return 0
  if (key.startsWith(needle)) return 1
  return 2
}

/** The popup beside a pasted link: "Embed ... (Tab)" when the link can be embedded, always "Keep as link (Esc)". */
function LinkHint({ hint, onKeep, onEmbed, onActive }: { hint: { link: HTMLAnchorElement; embed?: EmbedSource; active: 0 | 1 }; onKeep: () => void; onEmbed: () => void; onActive: (active: 0 | 1) => void }) {
  const { t } = useI18n()
  const rect = hint.link.getBoundingClientRect()
  const left = Math.max(12, Math.min(rect.left, window.innerWidth - 240))
  const row = (index: 0 | 1, icon: ReactNode, label: string, key: string, run: () => void) => (
    <button className={embedStyles.popoverItem} data-active={hint.active === index || undefined} onClick={run} onMouseDown={event => event.preventDefault()} onMouseOver={() => onActive(index)} type="button">
      <span className={embedStyles.popoverIcon}>{icon}</span>
      <span className={embedStyles.popoverLabel}>{label}</span>
      <span className={embedStyles.popoverSpacer}/>
      <kbd className={embedStyles.popoverKey}>{key}</kbd>
    </button>
  )
  return <div className={embedStyles.popover} data-i18n-ignore data-open="true" role="menu" style={{ transform: `translate3d(${Math.round(left)}px, ${Math.round(rect.bottom + 8)}px, 0)` }}>
    {hint.embed && row(0, <PanelBottom size={14}/>, t(hint.embed.label ?? 'Embed'), t('Tab'), onEmbed)}
    {row(1, <Link2 size={14}/>, t('Keep as link'), t('Esc'), onKeep)}
  </div>
}
