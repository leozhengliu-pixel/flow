import { simulateMenuExit } from '@/test/menu-exit'
import { act, fireEvent, render, screen, within } from '@testing-library/react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { setRuntimePreferences } from '@/lib/runtime-preferences'
import { VirtuosoMockContext } from 'react-virtuoso'
import { I18nProvider } from '@/i18n/i18n'
import { PeopleProvider } from '@/components/property/people-provider'
import { viewer, teammate } from '@/test/fixtures'
import type { TeamMember, User } from '@/types/flow'
import { ProjectLeadPicker } from './project-lead-picker'
import { ProjectPropertyPicker } from './project-property-picker'
import { ProjectFilterValues } from './projects-page-surface'

beforeEach(() => {
  setRuntimePreferences({})
  localStorage.setItem('flow:locale', 'en-US')
})
afterEach(() => { localStorage.removeItem('flow:locale') })

it('only converts the project directory when opening the lead picker', () => {
  const users = [viewer, teammate]
  const conversions = vi.spyOn(users, 'map')
  render(<I18nProvider><ProjectLeadPicker value={viewer} users={users} onChange={vi.fn()}/></I18nProvider>)
  const trigger = screen.getByRole('combobox', { name: /Change Lead/ })
  expect(trigger).toHaveTextContent(viewer.displayName)
  expect(conversions).not.toHaveBeenCalled()
  fireEvent.click(trigger)
  expect(screen.getByRole('option', { name: teammate.displayName })).toBeVisible()
  expect(conversions).toHaveBeenCalled()
})

it('uses the shared personnel picker with project-team suggestions, search, and clearing',async()=>{
  const change=vi.fn(),invite=vi.fn()
  const teamMembers=[{teamId:'team-1',userId:viewer.id}] as TeamMember[]
  render(<I18nProvider><PeopleProvider users={[viewer,teammate]} teamMembers={teamMembers}><ProjectLeadPicker value={viewer} users={[viewer,teammate]} teamIds={['team-1']} onChange={change} onInvite={invite}/></PeopleProvider></I18nProvider>)
  fireEvent.click(screen.getByRole('combobox',{name:/Change Lead/}))
  const menu=screen.getByRole('dialog')
  expect(menu).toHaveClass('property-command-surface')
  expect(menu).toHaveClass('project-details-sidebar__property-menu','is-lead')
  expect(within(menu).queryByRole('option',{name:'Teammate'})).not.toBeInTheDocument()
  fireEvent.change(within(menu).getByRole('textbox'),{target:{value:teammate.email}})
  fireEvent.keyDown(within(menu).getByRole('textbox'),{key:'Enter'})
  expect(change).toHaveBeenCalledWith(teammate.id)
  fireEvent.click(screen.getByRole('combobox',{name:/Change Lead/}))
  fireEvent.click(screen.getByRole('option',{name:/^No lead/}))
  expect(change).toHaveBeenCalledWith('')
  fireEvent.click(screen.getByRole('combobox',{name:/Change Lead/}))
  fireEvent.click(screen.getByRole('option',{name:/Invite and add/}))
  expect(invite).toHaveBeenCalledOnce()
  expect(change).toHaveBeenCalledTimes(2)
})

it('uses the directory avatar when a project row only supplies a lead ID and name',()=>{
  const user={...viewer,avatarUrl:'https://example.test/lead.png'}
  render(<I18nProvider><PeopleProvider users={[user]}><ProjectPropertyPicker label="Change lead" property="lead" value={user.id} options={[{value:user.id,label:user.displayName}]} onChange={vi.fn()}>Lead</ProjectPropertyPicker></PeopleProvider></I18nProvider>)
  fireEvent.click(screen.getByRole('combobox',{name:'Change lead'}))
  expect(screen.getByRole('option',{name:user.displayName}).querySelector('img')).toHaveAttribute('src',user.avatarUrl)
})

it('shares personnel rendering for lead filters while retaining project counts and bounded rows',async()=>{
  const users=Array.from({length:10000},(_,i)=>({...viewer,id:`u-${i}`,displayName:`Person ${i}`,email:`person${i}@example.test`,avatarUrl:i===9999?'https://example.test/avatar.png':undefined} as User))
  const select=vi.fn()
  // Commit the mock viewport's measurements before counting accessible rows.
  await act(async () => {
    render(<I18nProvider><PeopleProvider users={users}><VirtuosoMockContext.Provider value={{viewportHeight:320,itemHeight:32}}><ProjectFilterValues field="Lead" options={[{id:'',label:'No lead',count:0},...users.map(user=>({id:user.id,label:user.displayName,count:2}))]} onSelect={select}/></VirtuosoMockContext.Provider></PeopleProvider></I18nProvider>)
  })
  const options = screen.getAllByRole('option')
  expect(options.length).toBeGreaterThan(0)
  expect(options.length).toBeLessThan(30)
  fireEvent.change(screen.getByRole('textbox'),{target:{value:'person9999@example.test'}})
  const row=screen.getByRole('option',{name:/Person 9999/})
  expect(row).toHaveTextContent('2 projects')
  expect(row.querySelector('img')).toHaveAttribute('src','https://example.test/avatar.png')
  fireEvent.keyDown(screen.getByRole('textbox'),{key:'Enter'})
  expect(select).toHaveBeenCalledWith({id:'u-9999',label:'Person 9999',count:2})
})

it('prepares only the selected project lead until opening and keeps rows on exit', () => {
  const options = [viewer, teammate].map(user => ({ value: user.id, label: user.displayName }))
  const filters = vi.spyOn(options, 'filter')
  const styles = simulateMenuExit()
  try {
    render(<I18nProvider><ProjectPropertyPicker label="Lead" property="lead" value={teammate.id} options={options} onChange={vi.fn()}>Lead</ProjectPropertyPicker></I18nProvider>)
    expect(filters).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole('combobox'))
    const selected = screen.getByRole('option', { name: teammate.displayName })
    expect(selected).toHaveAttribute('aria-checked', 'true')
    fireEvent.keyDown(screen.getByRole('textbox'), { key: 'Escape' })
    expect(selected.closest('[data-state="closed"]')).toBeTruthy()
  } finally { styles.mockRestore() }
})
