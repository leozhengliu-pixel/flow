import { matchesSearch, normalizeSearchText } from '@/lib/search-match'
import { useI18n } from '@/i18n/i18n'
import * as Popover from '@radix-ui/react-popover'
import { Search, SmilePlus } from 'lucide-react'
import { useMemo, useState, type ReactNode, type Ref } from 'react'

const frequentlyUsed = ['👍', '👌', '🙏', '😂', '❤️', '👀', '✅', '🙂', '😃', '😄', '😀', '🤔', '😅', '⚠️', '😕', '❌', '🙌', '🎉']
const groups = [
  { id: 'people', name: 'Smileys & People', emojis: ['😀','😃','😄','😁','😆','😅','🤣','😂','🙂','🙃','🫠','😉','😊','😇','🥰','😍','🤩','😘','😗','☺️','😚','😙','🥲','😋','😛','😜','🤪','😝','🤑','🤗','🤭','🫢','🫣','🤫','🤔','🫡','🤐','🤨','😐','😑','😶','🫥','😶‍🌫️','😏','😒','🙄','😬','😮‍💨','🤥','😌','😔','😪','🤤','😴','😷','🤒','🤕','🤢','🤮','🤧','🥵','🥶','🥴','😵','😵‍💫','🤯','🥳','😎','🤓','🧐','😕','🙁','☹️','😮','😯','😲','😳'] },
  { id: 'gestures', name: 'Gestures', zhName: '手势', emojis: ['👍','👎','👌','🤌','🤏','✌️','🤞','🫰','🤟','🤘','🤙','👈','👉','👆','👇','☝️','✋','🤚','🖐️','🖖','👋','🤝','👏','🙌','🫶','🙏'] },
  { id: 'objects', name: 'Objects & Symbols', zhName: '物品与符号', emojis: ['❤️','🧡','💛','💚','💙','💜','🖤','🤍','💔','❣️','💕','💯','💥','💫','💦','🔥','✨','🎉','🎊','✅','❌','⚠️','🚀','👀','💡','📌','🔒'] },
]

const emojiNames: Record<string, string> = { '👍':'thumbs up +1 like', '👌':'ok hand', '🙏':'pray thanks', '😂':'joy laugh', '❤️':'heart love', '👀':'eyes look', '✅':'white check mark done', '🤔':'thinking face', '⚠️':'warning', '❌':'x close', '🙌':'raised hands', '🎉':'tada party', '🚀':'rocket', '🔥':'fire', '💡':'idea' }

const chineseEmojiNames: Record<string, string> = { '👍':'点赞', '👌':'好的', '🙏':'感谢', '😂':'笑哭', '❤️':'爱心', '👀':'眼睛', '✅':'已完成', '🤔':'思考', '⚠️':'警告', '❌':'叉号', '🙌':'举双手', '🎉':'庆祝', '🚀':'火箭', '🔥':'火焰', '💡':'灵感' }

// Number unnamed glyphs once in catalog order, independent of shortcuts and search results.
const numbered = groups.flatMap(group => group.emojis).filter(emoji => !emojiNames[emoji])

export function EmojiPicker({ children, contentRef, label = 'Add reaction', align = 'start', onSelect }: { children?: ReactNode; contentRef?: Ref<HTMLDivElement>; label?: string; align?: 'start'|'center'|'end'; onSelect: (emoji: string) => void | Promise<void> }) {
  const [open, setOpen] = useState(false), [query, setQuery] = useState('')
  const choose = async (emoji: string) => {
    try { await onSelect(emoji) } finally { setOpen(false); setQuery('') }
  }
  return <Popover.Root open={open} onOpenChange={value => { setOpen(value); if (!value) setQuery('') }}>
    <Popover.Trigger asChild>{children ?? <button type="button" aria-label={label}><SmilePlus size={14}/>{label}</button>}</Popover.Trigger>
    <Popover.Portal><Popover.Content data-flow-motion="floating" className="emoji-picker" aria-label={label} ref={contentRef} side="bottom" align={align} sideOffset={4} collisionPadding={10} onOpenAutoFocus={event => event.preventDefault()}
      onCloseAutoFocus={event => {
        if (document.activeElement?.closest('.emoji-picker')) event.preventDefault()
      }}>
      <div className="emoji-search"><Search size={13}/><input autoFocus value={query} onChange={event => setQuery(event.target.value)} placeholder="Search emoji…" aria-label="Search emoji…"/></div>
      <div className="emoji-scroll">
        <EmojiGroups query={query.trim()} onSelect={emoji => void choose(emoji)}/>
      </div>
    </Popover.Content></Popover.Portal>
  </Popover.Root>
}

function EmojiGroups({ query, onSelect }: { query: string; onSelect: (emoji: string) => void }) {
  const { locale, t } = useI18n()
  const titles = useMemo(() => {
    const names = { ...(locale === 'zh-CN' ? chineseEmojiNames : emojiNames) }
    const template = t('emoji {number}')
    numbered.forEach((emoji, index) => { names[emoji] = template.replace('{number}', () => String(index + 1)) })
    return names
  }, [locale, t])
  const visibleGroups = useMemo(() => {
    const sections = query ? groups : [{ id: 'frequent', name: 'Frequently used', emojis: frequentlyUsed }, ...groups]
    const needle = normalizeSearchText(query)
    const exact = needle && numbered.find(emoji => normalizeSearchText(titles[emoji]) === needle)
    return sections.map(group => ({
      id: group.id,
      name: locale === 'zh-CN' && group.zhName ? group.zhName : t(group.name),
      items: group.emojis.map(emoji => ({ emoji, title: titles[emoji] }))
        .filter(({ emoji, title }) => exact ? emoji === exact : matchesSearch(query, [emoji, emojiNames[emoji], title])),
    })).filter(group => group.items.length)
  }, [locale, query, t, titles])
  if (!visibleGroups.length) return <div className="emoji-empty">No emoji found</div>
  return visibleGroups.map(group => <section key={group.id} className="emoji-group"><h4>{group.name}</h4><div>
    {group.items.map(({ emoji, title }) => <Popover.Close asChild key={emoji}><button type="button" data-i18n-ignore aria-label={title} title={title} onClick={() => onSelect(emoji)}>{emoji}</button></Popover.Close>)}
  </div></section>)
}

export function ReactionPills({ reactions = {}, viewerId, onToggle }: { reactions?: Record<string,string[]>; viewerId: string; onToggle: (emoji:string)=>void|Promise<void> }) {
  if (!Object.keys(reactions).length) return null
  return <div className="reaction-pills">{Object.entries(reactions).map(([emoji, users]) => <button type="button" key={emoji} aria-pressed={users.includes(viewerId)} title={`${users.length} reaction${users.length === 1 ? '' : 's'}`} onClick={() => void onToggle(emoji)}><span>{emoji}</span>{users.length}</button>)}</div>
}
