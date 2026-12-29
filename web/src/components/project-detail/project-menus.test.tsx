import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { setViewerCanEditInitiatives } from '@/lib/initiative-permission'
import { makeBootstrap, project, teammate, viewer } from '@/test/fixtures'
import type { Initiative, Project, Subscription } from '@/types/flow'
import { ProjectPropertiesMenu } from './project-properties-menu'
import { ProjectActionsMenu, ProjectNotificationMenu } from './project-header-menus'
import { PULSE_SUBSCRIPTIONS_CHANGED_EVENT, resetPulseSessionChoices, sessionPulseChoice } from '@/lib/pulse-subscriptions'
import { TooltipProvider } from '@/components/ui/tooltip'

const pulseMocks = vi.hoisted(() => ({ setPulseSubscription: vi.fn(), request: vi.fn() }))
vi.mock('@/lib/api', async original => ({ ...await original<typeof import('@/lib/api')>(), setPulseSubscription: pulseMocks.setPulseSubscription }))
vi.mock('@/lib/api-client', async original => ({ ...await original<typeof import('@/lib/api-client')>(), request: pulseMocks.request }))

const initiative = {id:'initiative-1',name:'Platform reliability',status:'active',color:'#4caf80',icon:'Initiative'} as Initiative

function properties(overrides: Partial<Project> = {}) {
  const data = makeBootstrap()
  const save = vi.fn().mockResolvedValue(undefined)
  const updateProject = vi.fn().mockResolvedValue(project)
  const next = {...project,id:'project-2',slugId:'second',name:'Next project',memberIds:[],lead:undefined}
  render(<I18nProvider><ProjectPropertiesMenu project={{...project,...overrides}} projects={[project,next]} projectRelations={[]} initiatives={[initiative]} users={data.users} viewer={viewer} labels={[]} labelGroups={[]} save={save} onUpdateProject={updateProject}/></I18nProvider>)
  return {save,updateProject,next}
}

function actions(pulseSubscribed?: boolean, events = ['projectUpdate']) {
  const callbacks = {onDelete:vi.fn(),onFavorite:vi.fn(),onRemind:vi.fn().mockResolvedValue(undefined),onShowActivity:vi.fn(),onShowHistory:vi.fn(),onShowNotifications:vi.fn(),onSetEvents:vi.fn().mockResolvedValue(undefined),onUpdateSchedule:vi.fn().mockResolvedValue(undefined)}
  render(<I18nProvider><ProjectActionsMenu project={project} favorited={false} subscription={{events} as Subscription} pulseSubscribed={pulseSubscribed} {...callbacks}/></I18nProvider>)
  return callbacks
}

beforeEach(() => { localStorage.clear(); resetPulseSessionChoices(); pulseMocks.setPulseSubscription.mockReset(); pulseMocks.request.mockReset().mockReturnValue(new Promise(() => undefined)); vi.stubGlobal('ResizeObserver',class { observe() {} unobserve() {} disconnect() {} }) })
afterEach(() => vi.unstubAllGlobals())

describe('project properties menus', () => {
  it('matches the reference app\'s item order and shortcut hints', async () => {
    const user = userEvent.setup(); properties()
    await user.click(screen.getByRole('button',{name:'More project properties'}))
    const menu = screen.getByRole('menu')
    expect(menu).toHaveClass('project-action-menu--properties')
    expect(within(menu).getAllByRole('menuitem').map(item => item.textContent)).toEqual(['MembersP then M▶','LabelsP then L▶','InitiativesP then N▶','Connect existing Slack channel…'])
    expect(screen.queryByRole('menuitem',{name:'Start date…'})).not.toBeInTheDocument()
    expect(screen.queryByRole('menuitem',{name:'Dependencies'})).not.toBeInTheDocument()
  })

  it('only offers initiatives when the workspace has one', async () => {
    const user = userEvent.setup(); const data = makeBootstrap()
    render(<I18nProvider><ProjectPropertiesMenu project={project} projects={[project]} projectRelations={[]} initiatives={[]} users={data.users} viewer={viewer} labels={[]} labelGroups={[]} save={vi.fn()} onUpdateProject={vi.fn()}/></I18nProvider>)
    await user.click(screen.getByRole('button',{name:'More project properties'}))
    const items = within(screen.getByRole('menu')).getAllByRole('menuitem').map(item => item.textContent)
    expect(items.some(item => item?.startsWith('Initiatives'))).toBe(false)
    // The reference app has no Customer request… entry here: the overview always shows the Customers row.
    expect(items).not.toContain('Customer request…')
  })

  it('leaves initiatives out when the viewer may not edit them', async () => {
    setViewerCanEditInitiatives(false)
    onTestFinished(() => setViewerCanEditInitiatives(true))
    const user = userEvent.setup(); properties()
    await user.click(screen.getByRole('button',{name:'More project properties'}))
    expect(within(screen.getByRole('menu')).queryByRole('menuitem',{name:/Initiatives/})).toBeNull()
  })

  it('opens the shared members picker on hover', async () => {
    const user = userEvent.setup(); const {save} = properties()
    await user.click(screen.getByRole('button',{name:'More project properties'}))
    await user.hover(screen.getByRole('menuitem',{name:/Members/}))
    const input = await screen.findByRole('textbox',{name:'Change members…'})
    expect(screen.queryByText('Users from the project team')).toBeNull()
    await user.type(input,teammate.displayName)
    await user.click(screen.getByRole('option',{name:new RegExp(teammate.displayName)}))
    expect(save).toHaveBeenCalledWith({memberIds:[viewer.id,teammate.id]})
    expect(screen.getByRole('textbox',{name:'Change members…'})).toBeVisible()
  })

  it('does not offer adding properties which are already present', async () => {
    const user = userEvent.setup(); properties({memberIds:[viewer.id,teammate.id]})
    await user.click(screen.getByRole('button',{name:'More project properties'}))
    expect(screen.queryByRole('menuitem',{name:/Members/})).not.toBeInTheDocument()
    expect(screen.getByRole('menuitem',{name:/Labels/})).toBeVisible()
  })

  it('clears the lead when removing that person from project members', async () => {
    const user = userEvent.setup(); const {save} = properties({memberIds:[]})
    await user.click(screen.getByRole('button',{name:'More project properties'}))
    await user.hover(screen.getByRole('menuitem',{name:'Members'}))
    await user.click(await screen.findByRole('option',{name:/Viewer/}))
    expect(save).toHaveBeenCalledWith({memberIds:[],leadId:''})
  })

  it('searches and toggles initiatives through the shared multi-select picker', async () => {
    const user = userEvent.setup(); const {save} = properties()
    await user.click(screen.getByRole('button',{name:'More project properties'}))
    await user.hover(screen.getByRole('menuitem',{name:/Initiatives/}))
    const input = await screen.findByRole('textbox',{name:'Change initiatives…'})
    await user.type(input,'reliability')
    expect(screen.queryByText('No options')).not.toBeInTheDocument()
    await user.click(screen.getByRole('option',{name:initiative.name}))
    expect(save).toHaveBeenCalledWith({initiatives:[initiative.id]})
    await user.keyboard('{ArrowLeft}')
    await waitFor(() => expect(screen.queryByRole('textbox',{name:'Change initiatives…'})).not.toBeInTheDocument())
    expect(screen.getByRole('menuitem',{name:/Labels/})).toBeVisible()
  })
})

describe('project header menu', () => {
  it('filters project actions by typing immediately after a standalone click', async () => {
    const user = userEvent.setup()
    actions()
    const trigger = screen.getByRole('button', { name: 'Project actions' })
    fireEvent.click(trigger, { detail: 0 })
    const filter = screen.getByRole('textbox', { name: 'Filter project actions' })
    await user.keyboard('fav')
    expect(filter).toHaveValue('fav')
    expect(filter).toHaveFocus()
    const [favorite] = screen.getAllByRole('menuitem')
    expect(favorite).toHaveTextContent('Favorite')
    expect(screen.queryByRole('menuitem', { name: 'Copy' })).not.toBeInTheDocument()
    await user.keyboard('{ArrowDown}')
    expect(favorite).toHaveFocus()
    await user.keyboard('{Escape}')
    await waitFor(() => expect(trigger).toHaveFocus())
  })

  it('filters translated actions without orphan separators and copies the title', async () => {
    const user = userEvent.setup(); actions()
    const write = vi.spyOn(navigator.clipboard,'writeText').mockResolvedValue()
    await user.click(screen.getByRole('button',{name:'Project actions'}))
    await user.type(screen.getByRole('textbox',{name:'Filter project actions'}),'Copy')
    expect(screen.queryByRole('separator')).not.toBeInTheDocument()
    await user.hover(screen.getByRole('menuitem',{name:'Copy'}))
    await user.click(await screen.findByRole('menuitem',{name:'Copy title'}))
    expect(write).toHaveBeenCalledWith(project.name)
  })

  it('toggles individual subscriptions while preserving other event types', async () => {
    const user = userEvent.setup(); const {onSetEvents} = actions()
    await user.click(screen.getByRole('button',{name:'Project actions'}))
    await user.hover(screen.getByRole('menuitem',{name:'Subscribe'}))
    const row = await screen.findByRole('menuitemcheckbox',{name:'An issue is added to the project'})
    await user.click(row)
    expect(onSetEvents).toHaveBeenLastCalledWith(['projectUpdate','issueAdded'])
    expect(row).toHaveAttribute('aria-checked','true')
    await user.click(row)
    expect(onSetEvents).toHaveBeenLastCalledWith(['projectUpdate'])
    expect(row).toHaveAttribute('aria-checked','false')
  })

  it('opens an update schedule dialog rather than the notification popover', async () => {
    const user = userEvent.setup(); const {onShowNotifications,onUpdateSchedule} = actions()
    await user.click(screen.getByRole('button',{name:'Project actions'}))
    await user.click(screen.getByRole('menuitem',{name:'Change update schedule…'}))
    const dialog = await screen.findByRole('dialog',{name:'Update schedule'})
    expect(onShowNotifications).not.toHaveBeenCalled()
    await user.click(within(dialog).getByRole('button',{name:'Save'}))
    expect(onUpdateSchedule).toHaveBeenCalledWith(expect.objectContaining({mode:'default'}))
  })

  it('saves a custom update cadence and its weekday and local time', async () => {
    const user = userEvent.setup(); const {onUpdateSchedule} = actions()
    await user.click(screen.getByRole('button',{name:'Project actions'}))
    await user.click(screen.getByRole('menuitem',{name:'Change update schedule…'}))
    await user.click(screen.getByRole('radio',{name:'Custom schedule'}))
    await user.click(screen.getByRole('combobox',{name:'Frequency'}))
    await user.click(screen.getByRole('option',{name:'Every 3 weeks'}))
    await user.click(screen.getByRole('combobox',{name:'Day of week'}))
    await user.click(screen.getByRole('option',{name:'Monday'}))
    await user.click(screen.getByRole('button',{name:'Save'}))
    expect(onUpdateSchedule).toHaveBeenCalledWith(expect.objectContaining({mode:'custom',frequencyDays:21,weekday:1,hour:14}))
  })

  it('matches the reference app project actions without an insights item', async () => {
    const user = userEvent.setup(); actions()
    await user.click(screen.getByRole('button',{name:'Project actions'}))
    const labels = screen.getAllByRole('menuitem').map(item => item.querySelector('.project-menu-label')?.textContent ?? item.textContent)
    expect(labels).toEqual(['Copy','Favorite','Subscribe','Remind me','Change update schedule…','Show description history','Show updates and activity','Delete'])
    expect(screen.queryByRole('menuitem',{name:/project insights/})).not.toBeInTheDocument()
  })

  it('subscribes to project updates in Pulse through the Pulse API, apart from inbox events', async () => {
    const user = userEvent.setup(); const {onSetEvents} = actions(true)
    pulseMocks.setPulseSubscription.mockResolvedValue({subscribed:false})
    await user.click(screen.getByRole('button',{name:'Project actions'}))
    await user.hover(screen.getByRole('menuitem',{name:'Subscribe'}))
    expect(await screen.findByText('Pulse updates')).toBeVisible()
    const pulse = screen.getByRole('menuitemcheckbox',{name:'Subscribe to project updates'})
    expect(pulse).toHaveAttribute('aria-checked','true')
    await user.click(pulse)
    await waitFor(() => expect(screen.getByRole('menuitemcheckbox',{name:'Subscribe to project updates'})).toHaveAttribute('aria-checked','false'))
    expect(pulseMocks.setPulseSubscription).toHaveBeenCalledWith('project',project.id,false)
    expect(onSetEvents).not.toHaveBeenCalled()
    await user.click(screen.getByRole('menuitemcheckbox',{name:'An issue is added to the project'}))
    expect(onSetEvents).toHaveBeenLastCalledWith(['projectUpdate','issueAdded'])
  })

  function headerMenus(events: string[], pulseSubscribed = events.includes('pulse')) {
    const user = userEvent.setup()
    const { onSetEvents } = actions(pulseSubscribed, events)
    function Bell() {
      const [open, setOpen] = useState(false)
      return <ProjectNotificationMenu open={open} onOpenChange={setOpen} project={project} subscription={{ events } as Subscription} pulseSubscribed={pulseSubscribed} onSetEvents={onSetEvents} onUpdate={vi.fn()}/>
    }
    render(<I18nProvider><TooltipProvider><Bell/></TooltipProvider></I18nProvider>)
    const open = async (menu: string) => {
      const bell = menu === 'bell'
      await user.click(screen.getByRole('button', { name: bell ? 'Setup project notifications' : 'Project actions' }))
      if (!bell) await user.hover(screen.getByRole('menuitem', { name: 'Subscribe' }))
      const role = bell ? 'checkbox' : 'menuitemcheckbox'
      const pulse = await screen.findByRole(role, { name: 'Subscribe to project updates' })
      const inbox = screen.getByRole(role, { name: 'An issue is added to the project' })
      return { pulse, inbox }
    }
    return { open, user, onSetEvents }
  }

  it.each(['bell', 'actions'])('keeps the other menu’s confirmed Pulse choice when saving Inbox events in %s', async menu => {
    const optOut = menu === 'bell'
    const { open, user, onSetEvents } = headerMenus(optOut ? ['projectUpdate', 'pulse'] : ['projectUpdate'])
    pulseMocks.setPulseSubscription.mockResolvedValue({ subscribed: !optOut })
    const first = await open(optOut ? 'actions' : 'bell')
    await user.click(first.pulse)
    expect(pulseMocks.setPulseSubscription).toHaveBeenCalledWith('project', project.id, !optOut)
    await user.keyboard('{Escape}')
    const { pulse, inbox } = await open(menu)
    expect(pulse).toHaveAttribute('aria-checked', String(!optOut))
    await user.click(inbox)
    expect(onSetEvents).toHaveBeenCalledExactlyOnceWith(optOut ? ['projectUpdate', 'issueAdded'] : ['projectUpdate', 'issueAdded', 'pulse'])
  })

  it.each([true, false])('preserves stored Pulse events without making a default explicit (stored %s)', async stored => {
    const events = stored ? ['projectUpdate', 'pulse'] : ['projectUpdate']
    const { open, user, onSetEvents } = headerMenus(events, true)
    const { inbox } = await open('bell')
    await user.click(inbox)
    expect(onSetEvents).toHaveBeenCalledExactlyOnceWith([...events, 'issueAdded'])
  })

  function openBell(subscribed: boolean) {
    const onSetEvents = vi.fn().mockResolvedValue(undefined)
    const menu = (pulseSubscribed: boolean) => <I18nProvider><TooltipProvider><ProjectNotificationMenu open onOpenChange={vi.fn()} project={project} pulseSubscribed={pulseSubscribed} onSetEvents={onSetEvents} onUpdate={vi.fn()}/></TooltipProvider></I18nProvider>
    const { rerender } = render(menu(subscribed))
    return { onSetEvents, pulse: screen.getByRole('checkbox', { name: 'Subscribe to project updates' }), preference: (next: boolean) => rerender(menu(next)) }
  }

  it('uses the newer Project actions opt-out when the bell reopens before its next read', async () => {
    const { open, user, onSetEvents } = headerMenus(['projectUpdate'])
    pulseMocks.request.mockResolvedValueOnce({ subscribed: true, explicit: true })
      .mockResolvedValueOnce({ subscribed: false, explicit: true })
    expect((await open('bell')).pulse).toBeChecked()
    await user.keyboard('{Escape}')
    expect((await open('actions')).pulse).not.toBeChecked()
    await user.keyboard('{Escape}')
    const { pulse, inbox } = await open('bell')
    expect(pulseMocks.request).toHaveBeenCalledTimes(3)
    expect(sessionPulseChoice('project', project.id)).toBeUndefined()
    expect.soft(pulse).not.toBeChecked()
    await user.click(inbox)
    expect(onSetEvents).toHaveBeenCalledExactlyOnceWith(['projectUpdate', 'issueAdded'])
  })

  it('keeps a refreshed Pulse opt-out after a read-only visit to the bell', async () => {
    const onSetEvents = vi.fn().mockResolvedValue(undefined)
    const menu = (open: boolean, subscribed: boolean) => {
      const subscription = { events: subscribed ? ['projectUpdate', 'pulse'] : ['projectUpdate'], optOutEvents: subscribed ? [] : ['pulse'] } as Subscription
      return <I18nProvider><TooltipProvider><ProjectNotificationMenu open={open} onOpenChange={vi.fn()} project={project}
        subscription={subscription} pulseSubscribed={subscribed} onSetEvents={onSetEvents} onUpdate={vi.fn()}/></TooltipProvider></I18nProvider>
    }
    let reply!: (state: { subscribed: boolean; explicit: boolean }) => void
    pulseMocks.request.mockReturnValueOnce(new Promise(resolve => { reply = resolve }))
    const { rerender } = render(menu(true, true))
    await act(async () => reply({ subscribed: true, explicit: true }))
    expect(screen.getByRole('checkbox', { name: 'Subscribe to project updates' })).toBeChecked()
    rerender(menu(false, true))
    rerender(menu(false, false))
    expect.soft(sessionPulseChoice('project', project.id)).toBeUndefined()
    rerender(menu(true, false))
    expect(screen.getByRole('checkbox', { name: 'Subscribe to project updates' })).not.toBeChecked()
    await userEvent.click(screen.getByRole('checkbox', { name: 'An issue is added to the project' }))
    expect(onSetEvents).toHaveBeenCalledExactlyOnceWith(['projectUpdate', 'issueAdded'])
  })

  it('uses an explicit bell read for Inbox without saving a session choice', async () => {
    pulseMocks.request.mockResolvedValueOnce({ subscribed: true, explicit: true })
    const { pulse, onSetEvents } = openBell(false)
    await waitFor(() => expect(pulse).toBeChecked())
    await userEvent.click(screen.getByRole('checkbox', { name: 'An issue is added to the project' }))
    expect(onSetEvents).toHaveBeenCalledExactlyOnceWith(['issueAdded', 'pulse'])
    expect(sessionPulseChoice('project', project.id)).toBeUndefined()
  })

  it('uses a fresh explicit Pulse opt-out for the next Inbox change', async () => {
    const { pulse, preference, onSetEvents } = openBell(false)
    pulseMocks.setPulseSubscription.mockResolvedValue({ subscribed: true })
    await userEvent.click(pulse)
    expect(pulse).toBeChecked()
    pulseMocks.request.mockResolvedValue({ subscribed: true, explicit: true })
    await act(async () => preference(true))
    pulseMocks.request.mockResolvedValue({ subscribed: false, explicit: true })
    await act(async () => preference(false))
    expect(pulse).not.toBeChecked()
    await userEvent.click(screen.getByRole('checkbox', { name: 'An issue is added to the project' }))
    expect(onSetEvents).toHaveBeenCalledExactlyOnceWith(['issueAdded'])
  })

  it('updates the cached bell choice on an explicit read while preserving a pending toggle', async () => {
    const { open, user } = headerMenus(['projectUpdate'])
    pulseMocks.setPulseSubscription.mockResolvedValueOnce({ subscribed: true })
    await user.click((await open('bell')).pulse)
    await user.keyboard('{Escape}')
    pulseMocks.request.mockResolvedValueOnce({ subscribed: false, explicit: true })
    const { pulse } = await open('bell')
    await waitFor(() => expect(pulse).not.toBeChecked())
    let reply!: (value: { subscribed: boolean; explicit: boolean }) => void
    pulseMocks.request.mockReturnValueOnce(new Promise(resolve => { reply = resolve }))
    await user.keyboard('{Escape}')
    const actions = await open('actions')
    let finish!: (value: { subscribed: boolean }) => void
    pulseMocks.setPulseSubscription.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    await user.click(actions.pulse)
    await act(async () => reply({ subscribed: false, explicit: true }))
    expect(actions.pulse).toBeChecked()
    await act(async () => finish({ subscribed: true }))
  })

  it('keeps a Pulse confirmation newer than the explicit read', async () => {
    let reply!: (value: { subscribed: boolean; explicit: boolean }) => void
    pulseMocks.request.mockReturnValue(new Promise(resolve => { reply = resolve }))
    const { pulse, onSetEvents } = openBell(false)
    pulseMocks.setPulseSubscription.mockResolvedValue({ subscribed: true })
    await userEvent.click(pulse)
    await act(async () => reply({ subscribed: false, explicit: true }))
    expect(pulse).toBeChecked()
    await userEvent.click(screen.getByRole('checkbox', { name: 'An issue is added to the project' }))
    expect(onSetEvents).toHaveBeenCalledExactlyOnceWith(['pulse', 'issueAdded'])
  })

  it('keeps a newer Pulse choice from Project actions when the bell save fails', async () => {
    const { open, user } = headerMenus(['projectUpdate'])
    let fail!: (error: Error) => void
    pulseMocks.setPulseSubscription
      .mockResolvedValueOnce({ subscribed: true })
      .mockReturnValueOnce(new Promise((_, reject) => { fail = reject }))
      .mockResolvedValueOnce({ subscribed: false })
    const bell = await open('bell')
    await user.click(bell.pulse)
    expect(bell.pulse).toBeChecked()
    await user.click(bell.pulse)
    expect(bell.pulse).toBeDisabled()
    await user.keyboard('{Escape}')
    const actions = await open('actions')
    expect(actions.pulse).toBeChecked()
    await user.click(actions.pulse)
    expect(actions.pulse).not.toBeChecked()
    expect(pulseMocks.setPulseSubscription).toHaveBeenNthCalledWith(3, 'project', project.id, false)
    await user.keyboard('{Escape}')
    await act(async () => fail(new Error('Offline')))
    pulseMocks.request.mockResolvedValue({ subscribed: false })
    const reopened = await open('bell')
    expect(reopened.pulse).toBeEnabled()
    expect(reopened.pulse).not.toBeChecked()
  })

  it('refreshes the open project bell when the Pulse preference changes and ignores late reads', async () => {
    const replies: ((state: { subscribed: boolean }) => void)[] = []
    pulseMocks.request.mockImplementation(() => new Promise(resolve => replies.push(resolve)))
    const { pulse, preference } = openBell(true)
    await act(async () => replies[0]({ subscribed: true }))
    preference(false)
    expect(pulse).not.toBeChecked()
    expect(replies).toHaveLength(2)
    preference(true)
    expect(pulse).toBeChecked()
    preference(false)
    expect(replies).toHaveLength(4)
    await act(async () => replies[3]({ subscribed: false }))
    await act(async () => replies[2]({ subscribed: true }))
    await act(async () => replies[1]({ subscribed: true }))
    expect(pulse).not.toBeChecked()
  })

  it('keeps a pending project bell toggle ahead of refreshed preferences and reads', async () => {
    const user = userEvent.setup()
    let finish!: (state: { subscribed: boolean }) => void
    pulseMocks.setPulseSubscription.mockReturnValue(new Promise(resolve => { finish = resolve }))
    pulseMocks.request.mockResolvedValue({ subscribed: true })
    const { pulse, preference } = openBell(false)
    await waitFor(() => expect(pulse).toBeChecked())
    await user.click(pulse)
    await act(async () => preference(true))
    act(() => {
      window.dispatchEvent(new CustomEvent(PULSE_SUBSCRIPTIONS_CHANGED_EVENT, { detail: { type: 'project', id: project.id, subscribed: true } }))
    })
    expect(pulse).toBeDisabled()
    expect(pulse).not.toBeChecked()
    await act(async () => finish({ subscribed: false }))
    expect(pulse).toBeEnabled()
    expect(pulse).not.toBeChecked()
    await act(async () => preference(false))
    await act(async () => preference(true))
    expect(pulse).toBeChecked()
  })

  it('rolls back the Pulse checkbox in the notification popover when saving fails', async () => {
    const user = userEvent.setup()
    pulseMocks.setPulseSubscription.mockRejectedValue(new Error('Offline'))
    const toastError = vi.spyOn((await import('@/lib/toast')).toast, 'error')
    render(<I18nProvider><TooltipProvider><ProjectNotificationMenu open onOpenChange={vi.fn()} project={project} subscription={{events:['pulse']} as Subscription} onSetEvents={vi.fn()} onUpdate={vi.fn()}/></TooltipProvider></I18nProvider>)
    const pulse = screen.getByRole('checkbox',{name:'Subscribe to project updates'})
    expect(pulse).toBeChecked()
    expect(pulseMocks.request).toHaveBeenCalledWith(`/api/pulse/subscriptions/project/${project.id}`,expect.anything())
    await user.click(pulse)
    await waitFor(() => expect(toastError).toHaveBeenCalledWith('Could not update Pulse subscription',{description:'Offline'}))
    expect(pulseMocks.setPulseSubscription).toHaveBeenCalledWith('project',project.id,false)
    expect(screen.getByRole('checkbox',{name:'Subscribe to project updates'})).toBeChecked()
  })
})
