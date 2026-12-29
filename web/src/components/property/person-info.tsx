import * as Tooltip from '@radix-ui/react-tooltip'
import { Slot } from '@radix-ui/react-slot'
import { useId, useImperativeHandle, useLayoutEffect, useRef, useState, type HTMLAttributes, type ReactElement, type Ref } from 'react'
import { flushSync } from 'react-dom'
import { UserAvatar } from '@/components/ui/user-avatar'
import { useI18n } from '@/i18n/i18n'
import { useCurrentTimeMs } from '@/hooks/use-current-time'
import { directoryPerson, personDisplayName, personIdentifier, type PersonIdentity } from '@/lib/people'
import { usePeopleDirectory } from './people-context'
import './person-info.css'

export function PersonIdentityDetails({ person }: { person: PersonIdentity }) {
  const { t } = useI18n()
  const directory = usePeopleDirectory()
  const now = useCurrentTimeMs()
  const user = { ...person, ...directoryPerson(directory.users, person.id) }
  const identifier = personIdentifier(user)
  if (!identifier && !user.email && !user.jobTitle && !user.outOfOfficeUntil) return null
  return <dl className="person-identity-details">
    {identifier && <div><dt>{t('User ID')}</dt><dd data-i18n-ignore>{identifier}</dd></div>}
    {user.email && <div><dt>{t('Email')}</dt><dd data-i18n-ignore>{user.email}</dd></div>}
    {user.jobTitle && <div><dt>{t('Job title')}</dt><dd data-i18n-ignore>{user.jobTitle}</dd></div>}
    {user.outOfOfficeUntil&&new Date(user.outOfOfficeUntil).getTime()>now&&<div><dt>{t('Availability')}</dt><dd>{t('Out of office')} · {new Date(user.outOfOfficeUntil).toLocaleString()}</dd></div>}
  </dl>
}

export function PersonInfo({ person }: { person: PersonIdentity }) {
  const { t } = useI18n()
  const directory = usePeopleDirectory()
  const user = { ...person, ...directoryPerson(directory.users, person.id) }
  const name = personDisplayName(user) || t('Unknown user')
  const member = directory.members.get(user.id)
  const badge = member?.status === 'suspended' ? 'Suspended' : user.active === false ? 'Inactive' : member?.role === 'owner' ? 'Owner' : member?.role === 'admin' ? 'Admin' : member?.role === 'guest' ? 'Guest' : undefined
  const teams = directory.teams.get(user.id)
  const projects = directory.projects.get(user.id)
  return <div className="person-info"><header><UserAvatar className="person-info-avatar" avatarUrl={user.avatarUrl} name={name} userId={user.id}/><div><strong data-i18n-ignore>{name}</strong>{user.name && user.name !== user.id && user.name !== name && <span data-i18n-ignore>{user.name}</span>}{badge && <small className="person-info-badge">{t(badge)}</small>}</div></header><PersonIdentityDetails person={user}/>{(teams?.length || projects?.length) ? <dl className="person-identity-details">{teams?.length ? <div><dt>{t('Teams')}</dt><dd data-i18n-ignore>{teams.join(', ')}</dd></div> : null}{projects?.length ? <div><dt>{t('Projects')}</dt><dd data-i18n-ignore>{projects.join(', ')}</dd></div> : null}</dl> : null}{directory.workspaceName && <footer data-i18n-ignore>{directory.workspaceName}</footer>}</div>
}

type TriggerHandlers = HTMLAttributes<HTMLElement>

// Keep the row mounted. Give the tooltip its existing DOM node and forward the
// first event as soon as the trigger is ready, even if the pointer stops moving.
function PersonAnchor({ anchor, connect, ref, ...props }: {
  anchor: HTMLElement
  connect: (handlers: TriggerHandlers) => () => void
  ref?: Ref<HTMLElement>
} & TriggerHandlers) {
  useImperativeHandle(ref, () => anchor, [anchor])
  useLayoutEffect(() => connect(props))
  return null
}

export function PersonHover({ children, person, side = 'right', userId }: { children: ReactElement; person?: PersonIdentity; side?: 'top' | 'right' | 'bottom' | 'left'; userId?: string }) {
  const directory = usePeopleDirectory()
  const user = person ?? (userId ? directoryPerson(directory.users, userId) : undefined)
  const id = useId()
  const handlers = useRef<TriggerHandlers>({})
  const first = useRef<((handlers: TriggerHandlers) => void) | undefined>(undefined)
  const press = useRef<AbortController | undefined>(undefined)
  useLayoutEffect(() => () => press.current?.abort(), [])
  const [anchor, setAnchor] = useState<HTMLElement>()
  const [open, setOpen] = useState(false)
  if (!user) return children

  const connect = (props: TriggerHandlers) => {
    handlers.current = props
    const start = first.current
    first.current = undefined
    start?.(props)
    return () => { handlers.current = {} }
  }
  const activate = (target: HTMLElement, send: (handlers: TriggerHandlers) => void) => {
    if (anchor === target) send(handlers.current)
    else {
      first.current = send
      setAnchor(target)
    }
  }
  return <>
    <Slot
      aria-describedby={open ? id : undefined}
      onPointerMove={event => {
        if (event.pointerType === 'touch' || event.defaultPrevented) return
        // Start the delay after Strict Mode has replayed mount effects.
        const target = event.currentTarget
        if (anchor !== target) flushSync(() => setAnchor(target))
        handlers.current.onPointerMove?.(event)
      }}
      onPointerLeave={event => {
        handlers.current.onPointerLeave?.(event)
        if (!open) setAnchor(undefined)
      }}
      onPointerDown={event => {
        handlers.current.onPointerDown?.(event)
        press.current?.abort()
        const controller = press.current = new AbortController()
        const finish = (end: Event) => {
          controller.abort()
          // The tooltip clears its pressed state only on pointerup.
          if (end.type !== 'pointerup') { setAnchor(undefined); setOpen(false) }
        }
        const options = { capture: true, signal: controller.signal }
        document.addEventListener('pointerup', finish, options)
        document.addEventListener('pointercancel', finish, options)
        window.addEventListener('blur', finish, options)
      }}
      onFocus={event => {
        if ((!press.current || press.current.signal.aborted) && !event.defaultPrevented) activate(event.currentTarget, h => h.onFocus?.(event))
      }}
      onBlur={event => { first.current = undefined; handlers.current.onBlur?.(event) }}
      onClick={event => handlers.current.onClick?.(event)}
    >{children}</Slot>
    {anchor && <Tooltip.Provider delayDuration={350} skipDelayDuration={150}>
      <Tooltip.Root onOpenChange={setOpen}>
        <Tooltip.Trigger asChild><PersonAnchor anchor={anchor} connect={connect}/></Tooltip.Trigger>
        <Tooltip.Portal>
          <Tooltip.Content id={id} data-flow-motion="tooltip" className="person-info-surface" side={side} align="start" sideOffset={6} collisionPadding={8}>
            <PersonInfo person={user}/>
          </Tooltip.Content>
        </Tooltip.Portal>
      </Tooltip.Root>
    </Tooltip.Provider>}
  </>
}
