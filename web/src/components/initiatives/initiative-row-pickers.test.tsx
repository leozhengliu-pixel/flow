import * as Popover from '@radix-ui/react-popover'
import { act, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { ProjectPropertyPicker } from '@/components/projects-page/project-property-picker'
import { teammate, viewer } from '@/test/fixtures'
import type { Initiative } from '@/types/flow'
import { InitiativeProperties } from './initiative-shared'

vi.mock('@radix-ui/react-popover', async original => {
  const actual = await original<typeof import('@radix-ui/react-popover')>()
  return { ...actual, Root: vi.fn(actual.Root) }
})

const initiative = { status: 'active', priority: 2, priorityLabel: 'High', owner: viewer } as Initiative

it('mounts no closed property popovers for new initiative and roadmap rows', () => {
  vi.mocked(Popover.Root).mockClear()
  render(<I18nProvider>
    {(['status', 'priority', 'owner', 'leadTeam', 'target'] as const).map(only =>
      <InitiativeProperties key={only} compact only={only} initiative={initiative} users={[viewer]} onUpdate={vi.fn()}/>)}
    {(['status', 'priority', 'lead'] as const).map(property =>
      <ProjectPropertyPicker key={property} property={property} label={property} value="" options={[]} onChange={vi.fn()}>{property}</ProjectPropertyPicker>)}
  </I18nProvider>)
  expect(screen.getAllByRole('combobox')).toHaveLength(3)
  expect(screen.getAllByRole('button')).toHaveLength(5)
  expect(Popover.Root).not.toHaveBeenCalled()
})

it.each(['mouse', 'keyboard'])('offers current people on first %s use of owner and lead', async input => {
  const user = userEvent.setup()
  const onUpdate = vi.fn(), onChange = vi.fn()
  const row = (name: string) => {
    const users = [viewer, { ...teammate, displayName: name }]
    return <I18nProvider>
      <InitiativeProperties compact only="owner" initiative={initiative} users={users} onUpdate={onUpdate}/>
      <ProjectPropertyPicker property="lead" label="Lead" value={viewer.id} onChange={onChange}
        options={users.map(person => ({ value: person.id, label: person.displayName }))}>Lead</ProjectPropertyPicker>
    </I18nProvider>
  }
  const view = render(row('Old name'))
  view.rerender(row('New name'))
  for (const button of [screen.getByRole('button'), screen.getByRole('combobox')]) {
    if (input === 'mouse') await user.click(button)
    else {
      act(() => button.focus())
      await user.keyboard('{Enter}')
    }
    expect(screen.queryByText('Old name')).toBeNull()
    expect(screen.getByRole('option', { name: /Viewer/ })).toHaveAttribute('aria-checked', 'true')
    await user.click(screen.getByRole('option', { name: /New name/ }))
  }
  expect(onUpdate).toHaveBeenCalledWith({ ownerId: teammate.id })
  expect(onChange).toHaveBeenCalledWith(teammate.id)
})

it.each(['mouse', 'keyboard'])('opens the refreshed target quarter on first %s use', async input => {
  const user = userEvent.setup()
  const picker = (targetDate: string) => <I18nProvider><InitiativeProperties compact only="target" users={[]}
    initiative={{ ...initiative, targetDate, targetDateResolution: 'quarter' }} onUpdate={vi.fn()}/></I18nProvider>
  const view = render(picker('2027-01-01'))
  view.rerender(picker('2027-07-01'))
  const button = screen.getByRole('button', { name: 'Change initiative target date' })
  if (input === 'mouse') await user.click(button)
  else {
    act(() => button.focus())
    await user.keyboard('{Enter}')
  }
  expect(screen.getByRole('textbox')).toHaveValue('Q3 2027')
})

it('keeps the owner trigger in sync with its open picker after a directory rename', async () => {
  const show = (user: typeof viewer) => <I18nProvider>
    <InitiativeProperties initiative={initiative} compact only="owner" users={[user]} onUpdate={vi.fn()}/>
  </I18nProvider>
  const { rerender } = render(show(viewer))
  await userEvent.click(screen.getByRole('button', { name: viewer.displayName }))
  rerender(show({ ...viewer, displayName: 'New lead', avatarUrl: '/new.png' }))
  expect(screen.getByRole('option', { name: /New lead/ })).toHaveAttribute('aria-checked', 'true')
  const button = document.querySelector('button[data-property=owner]')!
  expect(button).toHaveTextContent('New lead')
  expect(button.querySelector('img')).toHaveAttribute('src', '/new.png')
})

it('mounts the compact target calendar already open on first activation', async () => {
  render(<I18nProvider><InitiativeProperties compact only="target" initiative={initiative} users={[]} onUpdate={vi.fn()}/></I18nProvider>)
  vi.mocked(Popover.Root).mockClear()
  const button = screen.getByRole('button', { name: 'Change initiative target date' })
  await userEvent.click(button)
  expect(screen.getByRole('dialog')).toBeVisible()
  expect(vi.mocked(Popover.Root).mock.calls[0][0].open).toBe(true)
  expect(button).toHaveAttribute('aria-expanded', 'true')
})
