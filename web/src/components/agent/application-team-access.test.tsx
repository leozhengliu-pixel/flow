import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap } from '@/test/fixtures'
import { closedTeamIds, withClosedTeams } from '@/lib/oauth-consent'
import { ApplicationTeamAccess } from './application-team-access'

it('distinguishes dynamic public access from explicit private grants', async () => {
  localStorage.setItem('flow:locale', 'en-US')
  const user = userEvent.setup()
  const teams = makeBootstrap().teams
  const privateTeam = { ...teams[0], id: 'private', name: 'Private team', private: true }
  const onChange = vi.fn()
  render(<I18nProvider><ApplicationTeamAccess teams={[...teams, privateTeam]} value={{ allPublicTeams: false, teamIds: [] }} onChange={onChange}/></I18nProvider>)
  await user.click(screen.getByRole('radio', { name: 'All public teams' }))
  expect(onChange).toHaveBeenLastCalledWith({ allPublicTeams: true, teamIds: [] })
  expect(screen.queryByRole('checkbox', { name: 'Private team' })).toBeNull()
  await user.click(screen.getByRole('radio', { name: 'All public teams and select other teams…' }))
  expect(screen.queryByRole('checkbox', { name: 'Test team' })).toBeNull()
  await user.click(screen.getByRole('checkbox', { name: 'Private team' }))
  expect(onChange).toHaveBeenLastCalledWith({ allPublicTeams: true, teamIds: ['private'] })
})

it('offers the teams that all public teams leave out', async () => {
  localStorage.setItem('flow:locale', 'en-US')
  const user = userEvent.setup()
  const [open] = makeBootstrap().teams
  const team = (id: string, patch = {}) => ({ ...open, id, name: id, private: false, ...patch })
  const teams = [team('open'), team('members'), team('owners'), team('restricted'), team('private', { private: true }), team('below private'), team('below members'), team('below unknown')]
  const setting = (patch = {}) => ({ access: 'public' as const, membershipRestriction: 'open' as const, ...patch })
  const closed = closedTeamIds(teams, {
    open: setting(), members: setting({ membershipRestriction: 'members' }), owners: setting({ membershipRestriction: 'owners' }), restricted: setting({ access: 'restricted' }),
    'below private': setting({ parentTeamId: 'private' }), 'below members': setting({ parentTeamId: 'members' }), 'below unknown': setting({ parentTeamId: 'hidden' }),
  })
  expect(closedTeamIds([team('members'), team('restricted')], {
    members: setting({ membershipRestriction: 'Members' }), restricted: setting({ access: 'RESTRICTED' }),
  })).toEqual(['members', 'restricted'])
  expect(closed).toEqual(['members', 'owners', 'restricted', 'private', 'below private', 'below unknown'])
  const onChange = vi.fn()
  render(<I18nProvider><ApplicationTeamAccess teams={withClosedTeams(teams, closed)} value={{ allPublicTeams: true, teamIds: ['members'] }} onChange={onChange}/></I18nProvider>)
  expect(screen.getAllByRole('checkbox').map(item => item.parentElement?.textContent)).toEqual(closed)
  expect(screen.getByRole('checkbox', { name: 'members' })).toBeChecked()
  expect(onChange).not.toHaveBeenCalled()
  await user.click(screen.getByRole('checkbox', { name: 'owners' }))
  expect(onChange).toHaveBeenLastCalledWith({ allPublicTeams: true, teamIds: ['members', 'owners'] })
})
