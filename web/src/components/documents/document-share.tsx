/**
 * The Share button at the right of a document's header and the popover it opens: who can open the document (people, general
 * access by the team or workspace it lives in), an "Add people…" field to invite, the document's location and "Copy link".
 * It reads and writes `/api/documents/{id}/access`; while that endpoint is absent the button is not shown.
 */
import * as DropdownMenu from '@radix-ui/react-dropdown-menu'
import * as Popover from '@radix-ui/react-popover'
import * as Select from '@radix-ui/react-select'
import { Building2, Check, Lock, X } from 'lucide-react'
import { useMemo, useRef, useState } from 'react'

import { avatarColor } from '@/components/issue/avatar-color'
import { FlowUrlIcon } from '@/components/issue/flow-header-icons'
import { TeamIcon } from '@/components/issue/issue-icons'
import { ScopedFlowTooltip } from '@/components/ui/tooltip'
import { UserAvatar } from '@/components/ui/user-avatar'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { useI18n } from '@/i18n/i18n'
import { ApiError } from '@/lib/api-client'
import { changeDocumentAccess, getDocumentAccess, removeDocumentAccessGrant, type DocumentAccess, type DocumentAccessChange, type DocumentShareRole } from '@/lib/document-access-api'
import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import { toast } from '@/lib/toast'
import type { FlowDocument, Team, User } from '@/types/flow'
import { copyDocumentUrl, moveDocument, viewerTeams, type DocumentActionContext } from './document-actions'
import { activeDocumentMembers, personName, searchPeople } from './document-share-people'
import { useDocumentAccess } from './use-document-access'
import { useShareRoleLabel } from './use-share-role-label'
import './document-share.css'

/** The small filled wedge after a select's value and the location label. */
function ShareChevron({ className, large = false }: { className?: string; large?: boolean }) {
  // The select's wedge is 9x5; the location label's is the larger 13x9 one.
  return large
    ? <svg aria-hidden="true" className={className} focusable="false" height="9" viewBox="0 0 13 9" width="8"><path d="M10.1611 0.314094L5.99463 4.48054L1.82819 0.314094C1.4094 -0.104698 0.732886 -0.104698 0.314094 0.314094C-0.104698 0.732886 -0.104698 1.4094 0.314094 1.82819L5.24295 6.75705C5.66175 7.17584 6.33825 7.17584 6.75705 6.75705L11.6859 1.82819C12.1047 1.4094 12.1047 0.732886 11.6859 0.314094C11.2671 -0.0939598 10.5799 -0.104698 10.1611 0.314094Z" fill="currentColor" transform="translate(0.77832 0.998535)"/></svg>
    : <svg aria-hidden="true" className={className} focusable="false" height="5" viewBox="0 0 9 5" width="9"><path d="M1.915.557a.667.667 0 0 0-.943.943l2.862 2.862a.942.942 0 0 0 1.333 0L8.028 1.5a.667.667 0 0 0-.943-.943L4.5 3.14 1.915.557Z" fill="currentColor"/></svg>
}

const ROLES: DocumentShareRole[] = ['editor', 'commenter', 'viewer']
const ROLE_PHRASE: Record<DocumentShareRole, string> = { editor: 'can edit', commenter: 'can comment on', viewer: 'can view' }

function accessSummary(t: (value: string) => string, access: DocumentAccess, teams: Team[], workspaceName: string) {
  if (access.level === 'restricted') return t('Only people with access can open this document')
  const verb = t(ROLE_PHRASE[access.role ?? 'editor'])
  if (access.level === 'workspace') return t('Everyone in {name} {verb}').replace('{name}', () => workspaceName).replace('{verb}', () => verb)
  const names = teams.filter(team => access.teamIds.includes(team.id)).map(team => team.name)
  return t('Everyone in {name} {verb}').replace('{name}', () => names.join(', ') || t('the team')).replace('{verb}', () => verb)
}

export interface DocumentShareProps {
  ctx: DocumentActionContext
  document: FlowDocument
  /** Controls the popover from outside (the "…" menu's Share…). */
  open?: boolean
  onOpenChange?: (open: boolean) => void
  /** The document's share state, read by the page so its "…" menu knows whether Share… has a popover to open. */
  shareState: ReturnType<typeof useDocumentAccess>
}

export function DocumentShare({ ctx, document, open: controlledOpen, onOpenChange, shareState }: DocumentShareProps) {
  const { t } = useI18n()
  const [localOpen, setLocalOpen] = useState(false)
  const open = controlledOpen ?? localOpen
  const phone = usePhoneLayout()
  const { state, refresh, replace } = shareState
  const setOpen = (next: boolean) => { setLocalOpen(next); onOpenChange?.(next); if (next) void refresh() }
  if (state.status === 'unsupported') return null
  const access = state.access
  const restricted = access?.level === 'restricted'
  const summary = access ? accessSummary(t, access, ctx.data.teams, ctx.data.workspace.name) : undefined
  const trigger = <Popover.Trigger asChild>
    <button aria-label={t('Share')} className="document-share-button" data-open={open ? '' : undefined} type="button">
      {restricted ? <Lock aria-hidden="true" size={14}/> : <Building2 aria-hidden="true" size={14}/>}
      <span className="document-share-button__label">{t('Share')}</span>
    </button>
  </Popover.Trigger>
  return <Popover.Root open={open} onOpenChange={setOpen}>
    <ScopedFlowTooltip disabled={open || phone} label={summary ?? t('Share')}>{trigger}</ScopedFlowTooltip>
    <Popover.Portal>
      <Popover.Content align="end" aria-label={access?.canManage === false ? t('People with access') : t('Share')} className="document-share-popover" data-popper-device-pixels="" collisionPadding={phone ? { left: 16, right: 15 } : 10} data-flow-motion="floating" onCloseAutoFocus={event => event.preventDefault()} sideOffset={4}>
        <SharePanel access={access} ctx={ctx} document={document} onChange={replace} onRetry={() => void refresh()} status={state.status}/>
      </Popover.Content>
    </Popover.Portal>
  </Popover.Root>
}

type Panel = { access?: DocumentAccess; ctx: DocumentActionContext; document: FlowDocument; status: 'loading' | 'ready' | 'error'; onChange: (access: DocumentAccess) => void; onRetry: () => void }

function SharePanel({ access, ctx, document, status, onChange, onRetry }: Panel) {
  const { t } = useI18n()
  const roleLabel = useShareRoleLabel()
  const { data } = ctx
  const [query, setQuery] = useState('')
  const [picked, setPicked] = useState<User[]>([])
  const [role, setRole] = useState<DocumentShareRole>('editor')
  const [activeId, setActiveId] = useState<string>()
  const [busy, setBusy] = useState(false)
  const [lockedHeight, setLockedHeight] = useState<number>()
  const listRef = useRef<HTMLDivElement>(null)
  const canManage = Boolean(access?.canManage)
  const guestIds = useMemo(() => new Set((data.members ?? []).filter(member => member.role === 'guest').map(member => member.user.id)), [data.members])
  const people = useMemo(() => {
    const byId = new Map(data.users.map(user => [user.id, user] as const))
    const eligible = activeDocumentMembers({ users: data.users, members: data.members })
    const grants = (access?.permissions ?? []).filter(permission => permission.subjectType === 'user')
    const owner = grants.find(permission => permission.role === 'owner')
    return {
      byId, eligible, candidates: new Map(eligible.map(user => [user.id, user])),
      owner: owner ? byId.get(String(owner.subjectId)) ?? (String(owner.subjectId) === document.creator.id ? document.creator : undefined) : undefined,
      others: grants.filter(permission => permission.role !== 'owner').flatMap(permission => { const user = byId.get(String(permission.subjectId)); return user ? [{ permission, user }] : [] }),
    }
  }, [access, data.members, data.users, document.creator])
  const accessIds = useMemo(() => {
    const map = new Map<string, string>()
    for (const row of people.others) map.set(row.user.id, t('Already has access'))
    if (people.owner) map.set(people.owner.id, t('Owner'))
    return map
  }, [people, t])
  const invalid = new Set(picked.filter(({ id }) => !people.candidates.has(id) || guestIds.has(id) || accessIds.has(id)).map(user => user.id))
  const typing = query.trim() !== ''
  const results = useMemo(() => searchPeople(people.eligible, guestIds, accessIds, new Set(picked.map(user => user.id)), query), [accessIds, people.eligible, guestIds, picked, query])
  const anyResult = results.members.length + results.invited.length + results.guests.length > 0
  const activeUser = results.members.find(user => user.id === activeId) ?? results.members[0]
  const loading = status === 'loading' && !access

  const write = async (input: DocumentAccessChange, failure: string, success?: string) => {
    if (busy) return false
    setBusy(true)
    try {
      onChange(await changeDocumentAccess(document.id, input))
      if (success) toast.success(success)
      return true
    } catch (error) {
      toast.error(t(failure), { description: error instanceof ApiError && error.message ? error.message : undefined })
      return false
    } finally { setBusy(false) }
  }
  const share = async () => {
    if (!canManage || !picked.length || invalid.size) return
    const names = picked.map(user => personName(people.candidates.get(user.id)!)).join(', ')
    const ok = await write({ grants: picked.map(user => ({ subjectType: 'user', subjectId: user.id, role })) }, 'Couldn’t share document', t('Shared with {names}').replace('{names}', () => names))
    if (ok) { setPicked([]); setQuery(''); setLockedHeight(undefined) }
  }
  const choose = (user: User) => { setPicked(current => [...current, user]); setQuery(''); setLockedHeight(undefined); setActiveId(undefined) }
  const onQuery = (value: string) => {
    if (query.trim() === '' && value.trim() !== '') setLockedHeight(listRef.current?.offsetHeight)
    else if (value.trim() === '') setLockedHeight(undefined)
    setQuery(value)
    setActiveId(undefined)
  }
  const onKeyDown = (event: React.KeyboardEvent<HTMLInputElement>) => {
    if (event.nativeEvent.isComposing) return
    if (event.key === 'Backspace' && query === '' && picked.length) setPicked(current => current.slice(0, -1))
    else if (event.key === 'Enter') {
      if (event.repeat) { event.preventDefault(); return }
      if (picked.length && (event.metaKey || event.ctrlKey || query === '')) { event.preventDefault(); void share() }
      else if (typing && activeUser) { event.preventDefault(); choose(activeUser) }
    } else if ((event.key === 'ArrowDown' || event.key === 'ArrowUp') && results.members.length) {
      event.preventDefault()
      const index = results.members.findIndex(user => user.id === activeUser?.id) + (event.key === 'ArrowDown' ? 1 : -1)
      setActiveId(results.members[Math.min(Math.max(index, 0), results.members.length - 1)].id)
    } else if (event.key === 'Escape' && (typing || picked.length)) { event.preventDefault(); event.stopPropagation(); if (typing) { setQuery(''); setLockedHeight(undefined) } else setPicked([]) }
  }
  const changeRole = async (user: User, next: DocumentShareRole) => {
    await write({ grants: [{ subjectType: 'user', subjectId: user.id, role: next }] }, 'Couldn’t change role', t('{name} {verb}').replace('{name}', () => personName(user)).replace('{verb}', () => t(ROLE_PHRASE[next])))
  }
  const removePerson = async (permissionId: string, user: User) => {
    if (busy) return
    setBusy(true)
    try {
      await removeDocumentAccessGrant(document.id, permissionId)
      if (access) onChange({ ...access, permissions: access.permissions.filter(item => item.id !== permissionId) })
      toast.success(t('Removed {name}').replace('{name}', () => personName(user)))
    }
    catch { toast.error(t('Couldn’t stop sharing document'), { description: personName(user) }) }
    finally { setBusy(false) }
  }
  const generalRows = (() => {
    if (!access) return []
    const rows: Array<{ key: string; label: string; icon: React.ReactNode; value: DocumentShareRole; ariaLabel: string; apply: (next: DocumentShareRole) => Promise<unknown>; grant?: string }> = []
    const teamGrants = access.permissions.filter(permission => permission.subjectType === 'team')
    if (access.level === 'team') {
      const filing = data.teams.filter(team => access.teamIds.includes(team.id))
      const label = filing.length > 1 ? t('Everyone in {count} teams').replace('{count}', () => String(filing.length)) : t('Everyone in {name}').replace('{name}', () => filing[0]?.name ?? t('the team'))
      rows.push({ key: 'level', label, icon: filing.length === 1 ? <TeamIcon size={16} team={filing[0]}/> : <TeamIcon size={16}/>, value: access.role ?? 'editor', ariaLabel: t('Access for {name}').replace('{name}', () => label), apply: next => write({ level: 'team', role: next }, 'Couldn’t change access') })
    } else if (access.level === 'workspace') {
      const label = t('Everyone in {name}').replace('{name}', () => data.workspace.name)
      rows.push({ key: 'level', label, icon: <Building2 aria-hidden="true" size={16}/>, value: access.role ?? 'editor', ariaLabel: t('Access for {name}').replace('{name}', () => label), apply: next => write({ level: 'workspace', role: next }, 'Couldn’t change access') })
    }
    for (const grant of teamGrants) {
      if (access.level === 'team' && access.teamIds.includes(String(grant.subjectId))) continue
      const team = data.teams.find(item => item.id === grant.subjectId)
      if (!team || grant.role === 'owner') continue
      const label = t('Everyone in {name}').replace('{name}', () => team.name)
      rows.push({ key: grant.id, label, icon: <TeamIcon size={16} team={team}/>, value: grant.role as DocumentShareRole, ariaLabel: t('Access for {name}').replace('{name}', () => label), apply: next => write({ grants: [{ subjectType: 'team', subjectId: team.id, role: next }] }, 'Couldn’t change access'), grant: grant.id })
    }
    return rows
  })()

  return <>
    {canManage || !access ? <div className="document-share-add">
      <div className={`document-share-field${picked.length ? ' has-chips' : ''}`} onMouseDown={event => { if (event.target === event.currentTarget) { event.preventDefault(); (event.currentTarget.querySelector('input') as HTMLInputElement | null)?.focus() } }}>
        <div className="document-share-entries">
          {picked.map(user => people.byId.get(user.id) ?? user).map(user => <span className="document-share-chip" key={user.id} title={`${personName(user)} (${user.email})`}>
            <UserAvatar avatarUrl={user.avatarUrl} className="document-share-avatar" color={avatarColor(user.id)} name={personName(user)}/>
            <span>{personName(user)}</span>
            {invalid.has(user.id) && <strong role="alert">{t('Can’t add')}</strong>}
            <button aria-label={t('Remove {name}').replace('{name}', () => personName(user))} onClick={() => setPicked(current => current.filter(item => item.id !== user.id))} type="button"><X aria-hidden="true" size={12}/></button>
          </span>)}
          <input aria-activedescendant={activeUser && typing ? `document-share-person-${activeUser.id}` : undefined} aria-autocomplete="list" aria-controls={anyResult && typing ? 'document-share-people' : undefined} aria-expanded={anyResult && typing} aria-label={t('Add people')} autoComplete="off" autoFocus disabled={!access} id="document-share-add-people" onChange={event => onQuery(event.target.value)} onKeyDown={onKeyDown} placeholder={picked.length ? '' : t('Add people…')} role="combobox" spellCheck={false} type="text" value={query}/>
        </div>
        {picked.length ? <RoleSelect label={t('Role for added people')} onChange={value => setRole(value as DocumentShareRole)} value={role}/> : null}
      </div>
      {picked.length ? <button className="document-share-submit" disabled={busy || invalid.size > 0} onClick={() => void share()} type="button">{t('Share')}</button> : null}
    </div> : null}
    <div className="document-share-body" ref={listRef} style={lockedHeight !== undefined ? { minHeight: lockedHeight } : undefined}>
      {typing
        ? anyResult
          ? <div aria-label={t('People')} className="document-share-results" id="document-share-people" role="listbox">
            {results.members.map(user => <PersonOption active={user.id === activeUser?.id} key={user.id} onHover={() => setActiveId(user.id)} onPick={() => choose(user)} user={user}/>)}
            {results.invited.map(({ user, note }) => <PersonOption disabled key={user.id} note={note} user={user}/>)}
            {results.guests.length ? <div role="group"><div className="document-share-heading">{t('Guests can’t be added')}</div>{results.guests.map(user => <PersonOption disabled key={user.id} reason={t('Guests can’t be added to this document')} user={user}/>)}</div> : null}
          </div>
          : <p className="document-share-empty">{data.users.length ? (data.users.some(user => user.active && !user.app && !accessIds.has(user.id) && !picked.some(item => item.id === user.id)) ? t('No matching people') : t('Everyone already has access')) : t('Loading people…')}</p>
        : loading ? <p className="document-share-empty" role="status">{t('Loading people…')}</p>
          : status === 'error' && !access ? <div className="document-share-empty document-share-error" role="alert"><span>{t('Couldn’t load')}</span><button onClick={onRetry} type="button">{t('Retry')}</button></div>
            : access ? <>
              {(people.owner || people.others.length) ? <>
                <div className="document-share-heading" role="group">{t('People with access')}</div>
                <ul aria-label={t('People with access')} className="document-share-list">
                  {people.owner ? <li><span className="document-share-person"><UserAvatar avatarUrl={people.owner.avatarUrl} className="document-share-avatar" color={avatarColor(people.owner.id)} name={personName(people.owner)}/><span data-i18n-ignore>{personName(people.owner)}{people.owner.id === data.viewer.id && !canManage ? <em> {t('(you)')}</em> : null}</span></span><span className={`document-share-static${canManage && people.others.length ? ' beside-select' : ''}`}>{t('Owner')}</span></li> : null}
                  {people.others.map(({ permission, user }) => <li data-user-id={user.id} key={permission.id}>
                    <span className="document-share-person"><UserAvatar avatarUrl={user.avatarUrl} className="document-share-avatar" color={avatarColor(user.id)} name={personName(user)}/><span data-i18n-ignore>{personName(user)}{user.id === data.viewer.id && !canManage ? <em> {t('(you)')}</em> : null}</span></span>
                    {canManage
                      ? <RoleSelect label={t('Role of {name}').replace('{name}', () => personName(user))} onChange={value => value === 'remove' ? void removePerson(permission.id, user) : void changeRole(user, value as DocumentShareRole)} removable value={permission.role === 'owner' ? 'editor' : permission.role}/>
                      : <span className="document-share-static" data-i18n-ignore>{roleLabel(permission.role === 'owner' ? 'editor' : permission.role)}</span>}
                  </li>)}
                </ul>
              </> : null}
              {generalRows.length ? <>
                <div className="document-share-heading document-share-heading--general" role="group">{t('General access')}</div>
                <ul className="document-share-list">
                  {generalRows.map(row => <li key={row.key}>
                    <span className="document-share-person document-share-person--general">{row.icon}<span data-i18n-ignore>{row.label}</span></span>
                    {access.canManage ? <RoleSelect label={row.ariaLabel} onChange={value => void row.apply(value as DocumentShareRole)} value={row.value}/> : <span className="document-share-static" data-i18n-ignore>{roleLabel(row.value)}</span>}
                  </li>)}
                </ul>
              </> : null}
            </> : null}
    </div>
    <div className="document-share-footer">
      <LocationMenu access={access} canManage={canManage} ctx={ctx} document={document} onChange={onChange} write={write}/>
      <button className="document-share-copy" onClick={() => void copyDocumentUrl(ctx, document)} type="button"><FlowUrlIcon aria-hidden="true"/>{t('Copy link')}</button>
    </div>
  </>
}

function PersonOption({ user, active = false, disabled = false, note, reason, onPick, onHover }: { user: User; active?: boolean; disabled?: boolean; note?: string; reason?: string; onPick?: () => void; onHover?: () => void }) {
  return <div aria-disabled={disabled || undefined} aria-selected={active} className={`document-share-option${active ? ' is-active' : ''}${disabled ? ' is-disabled' : ''}`} id={`document-share-person-${user.id}`} onClick={() => { if (!disabled) onPick?.() }} onMouseMove={() => { if (!disabled && !active) onHover?.() }} onMouseDown={event => event.preventDefault()} role="option" title={reason}>
    <UserAvatar avatarUrl={user.avatarUrl} className="document-share-avatar" color={avatarColor(user.id)} name={personName(user)}/>
    <span className="document-share-option__names" data-i18n-ignore><span>{personName(user)}</span><span className="document-share-option__email">{user.email}</span></span>
    {note ? <span className="document-share-static">{note}</span> : null}
  </div>
}

function RoleSelect({ value, onChange, label, removable = false }: { value: string; onChange: (value: string) => void; label: string; removable?: boolean }) {
  const { t } = useI18n()
  const roleLabel = useShareRoleLabel()
  return <Select.Root onValueChange={onChange} value={value}>
    <Select.Trigger aria-label={label} className="document-share-select">
      <Select.Value><span data-i18n-ignore>{ROLES.includes(value as DocumentShareRole) ? roleLabel(value as DocumentShareRole) : value}</span></Select.Value>
      <Select.Icon asChild><ShareChevron className="document-share-chevron"/></Select.Icon>
    </Select.Trigger>
    <Select.Portal>
      <Select.Content className="document-share-select-menu" data-flow-motion="floating" position="item-aligned">
        <Select.Viewport>
          {ROLES.map(role => <Select.Item className="document-share-select-item" key={role} value={role}><Select.ItemText><span data-i18n-ignore>{roleLabel(role)}</span></Select.ItemText><Select.ItemIndicator><Check aria-hidden="true" size={14}/></Select.ItemIndicator></Select.Item>)}
          {removable ? <><Select.Separator className="document-share-select-separator"/><Select.Item className="document-share-select-item" value="remove"><Select.ItemText>{t('Remove')}</Select.ItemText></Select.Item></> : null}
        </Select.Viewport>
      </Select.Content>
    </Select.Portal>
  </Select.Root>
}

/** The button at the left of the footer: where the document lives (its team, the workspace, or private) and a menu to change it. */
function LocationMenu({ access, canManage, ctx, document, onChange, write }: { access?: DocumentAccess; canManage: boolean; ctx: DocumentActionContext; document: FlowDocument; onChange: (access: DocumentAccess) => void; write: (input: DocumentAccessChange, failure: string, success?: string) => Promise<boolean> }) {
  const { t } = useI18n()
  const { data } = ctx
  const teams = viewerTeams(data)
  const filing = access?.level === 'team' ? data.teams.filter(team => access.teamIds.includes(team.id)) : data.teams.filter(team => document.teamIds.includes(team.id))
  const location = access?.level === 'restricted' ? { name: t('Private'), icon: <Lock aria-hidden="true" size={16}/> }
    : access?.level === 'workspace' ? { name: t('Workspace'), icon: <Building2 aria-hidden="true" size={16}/> }
      : { name: filing.length > 1 ? t('{count} teams').replace('{count}', () => String(filing.length)) : filing[0]?.name ?? t('Workspace'), icon: filing.length === 1 ? <TeamIcon size={16} team={filing[0]}/> : <Building2 aria-hidden="true" size={16}/> }
  if (!access) return <span/>
  const label = t('Move document, currently in {name}').replace('{name}', () => location.name)
  if (!canManage) return <span className="document-share-location is-static">{location.icon}<span data-i18n-ignore>{location.name}</span></span>
  return <DropdownMenu.Root>
    <DropdownMenu.Trigger asChild><button aria-label={label} className="document-share-location" type="button">{location.icon}<span data-i18n-ignore>{location.name}</span><ShareChevron className="document-share-location-chevron" large/></button></DropdownMenu.Trigger>
    <DropdownMenu.Portal>
      <DropdownMenu.Content align="start" className="document-share-location-menu" data-flow-motion="floating" sideOffset={4}>
        <DropdownMenu.Item className="document-share-location-item" disabled={access.level === 'restricted' || !access.canRestrict} onSelect={() => void write({ level: 'restricted' }, 'Couldn’t change access')}><Lock aria-hidden="true" size={14}/><span>{t('Private')}</span><small>{t('Only visible to you')}</small></DropdownMenu.Item>
        <DropdownMenu.Item className="document-share-location-item" disabled={access.level === 'workspace'} onSelect={() => void write({ level: 'workspace' }, 'Couldn’t change access')}><Building2 aria-hidden="true" size={14}/><span>{t('Workspace')}</span></DropdownMenu.Item>
        {teams.length ? <DropdownMenu.Label className="document-share-location-heading">{t('My teams')}</DropdownMenu.Label> : null}
        {teams.map(team => <DropdownMenu.Item className="document-share-location-item" key={team.id} onSelect={() => { void moveDocument(ctx, document, { type: 'team', id: team.id }).then(moved => { if (moved) refreshAfterConfirmedWrite(() => getDocumentAccess(document.id).then(onChange)) }) }}><TeamIcon size={14} team={team}/><span data-i18n-ignore>{team.name}</span><small data-i18n-ignore>{team.key}</small>{filing.some(item => item.id === team.id) ? <Check aria-hidden="true" className="document-share-location-check" size={14}/> : null}</DropdownMenu.Item>)}
      </DropdownMenu.Content>
    </DropdownMenu.Portal>
  </DropdownMenu.Root>
}
