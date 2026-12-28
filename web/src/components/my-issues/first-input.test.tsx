import { controlAnimationFrames } from '@/test/animation-frames'
import { useState } from 'react'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { PropertyMenu } from '@/components/property/property-menu'
import { createIssueDisplayOptions } from './my-issues-display-defaults'
import { MyIssuesDisplayMenu } from './my-issues-display-menu'

const layout = vi.hoisted(() => ({ phone: false }))
vi.mock('@/hooks/use-phone-layout', () => ({ usePhoneLayout: () => layout.phone }))
vi.mock('@/hooks/use-desktop-layout', () => ({ useDesktopLayout: () => !layout.phone }))

function Display() {
  const [open, setOpen] = useState(false)
  return <MyIssuesDisplayMenu phoneIssueMenu={layout.phone} desktopIssueMenu={!layout.phone} open={open}
    onOpenChange={setOpen} options={createIssueDisplayOptions({ grouping: 'status' })} onChange={vi.fn()}/>
}

function mount(phone: boolean, control: 'Display' | 'Priority') {
  layout.phone = phone
  const change = vi.fn()
  render(<I18nProvider>{control === 'Display' ? <Display/> :
    <PropertyMenu label="Priority" ariaLabel="Priority" triggerRole="combobox" tooltip="Set priority"
      options={present => present ? [{ id: '1', label: 'Urgent', ariaLabel: 'Urgent' }, { id: '2', label: 'High', ariaLabel: 'High' }] : []}
      onChange={change}/>}</I18nProvider>, { reactStrictMode: true })
  const trigger = screen.getByLabelText(control === 'Display' ? 'Display options' : 'Priority')
  expect(trigger).toHaveAttribute('aria-haspopup', 'dialog')
  expect(trigger).toHaveAttribute('aria-expanded', 'false')
  return { trigger, change }
}

describe.each(['desktop', 'phone'])('first input on %s', device => {
  const phone = device === 'phone'
  it.each(['{Enter}', ' ', '{ArrowDown}', 'click'])('opens the property picker with %s and restores focus', async key => {
    const user = userEvent.setup()
    const { trigger, change } = mount(phone, 'Priority')
    if (key === 'click') fireEvent.click(trigger, { detail: 0 })
    else {
      await user.tab({ shift: true })
      expect(trigger).toHaveFocus()
      await user.keyboard(key)
    }
    expect(screen.getByRole('option', { name: 'Urgent' })).toBeVisible()
    await waitFor(() => expect(screen.getByRole('textbox')).toHaveFocus())
    await user.keyboard('{Escape}')
    expect(change).not.toHaveBeenCalled()
    expect(trigger).toHaveAttribute('aria-expanded', 'false')
    if (key !== 'click') await waitFor(() => expect(trigger).toHaveFocus())
  })

  it.each(['Priority', 'Display'] as const)('does not activate %s on a mouse release outside', control => {
    const { trigger, change } = mount(phone, control)
    fireEvent.pointerDown(trigger, { pointerType: 'mouse', button: 0, buttons: 1 })
    act(() => trigger.focus())
    fireEvent.pointerMove(document.body, { pointerType: 'mouse', buttons: 1 })
    fireEvent.pointerUp(document.body, { pointerType: 'mouse', button: 0 })
    expect(trigger).toHaveAttribute('aria-expanded', 'false')
    expect(change).not.toHaveBeenCalled()
  })

  it.each(['ArrowUp', 'ArrowDown', 'Enter', ' ', 'click', 'touch', 'pen'])('opens Grouping with %s and closes one layer per Escape', async input => {
    const user = userEvent.setup()
    const { trigger } = mount(phone, 'Display')
    fireEvent.click(trigger, { detail: 0 })
    const group = screen.getByRole('combobox', { name: 'Grouping' })
    expect(group).toHaveAttribute('aria-expanded', 'false')
    if (input === 'click') fireEvent.click(group, { detail: 0 })
    else if (input === 'touch' || input === 'pen') {
      fireEvent.pointerDown(group, { button: 0, pointerType: input })
      fireEvent.pointerUp(group, { button: 0, pointerType: input })
      fireEvent.click(group)
    } else {
      act(() => group.focus())
      fireEvent.keyDown(group, { key: input })
    }
    expect(screen.getByRole('option', { name: 'Priority' })).toBeVisible()
    expect(group).toHaveAttribute('aria-controls', screen.getByRole('listbox').id)
    await user.keyboard('{Escape}')
    await waitFor(() => expect(group).toHaveFocus())
    expect(group).toHaveAttribute('aria-expanded', 'false')
    expect(trigger).toHaveAttribute('aria-expanded', 'true')
    await user.keyboard('{Escape}')
    await waitFor(() => expect(trigger).toHaveFocus())
    expect(trigger).toHaveAttribute('aria-expanded', 'false')
  })
})

it('moves the initial highlight on the first ArrowDown before search receives focus', () => {
  const nextFrame = controlAnimationFrames()
  const { trigger } = mount(false, 'Priority')
  act(() => trigger.focus())
  fireEvent.click(trigger, { detail: 0 })
  expect(trigger).toHaveFocus()
  expect(screen.getByRole('option', { name: 'Urgent' })).toHaveAttribute('aria-selected', 'true')
  fireEvent.keyDown(trigger, { key: 'ArrowDown' })
  nextFrame()
  expect(screen.getByRole('textbox')).toHaveFocus()
  expect(screen.getByRole('option', { name: 'High' })).toHaveAttribute('aria-selected', 'true')
})

it.each([false, true])('keeps the first Display hint after touch cancellation (phone %s)', async phone => {
  const { trigger } = mount(phone, 'Display')
  fireEvent.pointerDown(trigger, { pointerType: 'touch', pointerId: 1 })
  fireEvent.pointerCancel(trigger, { pointerType: 'touch', pointerId: 1 })
  await userEvent.tab()
  expect(trigger).toHaveFocus()
  expect(screen.queryByRole('tooltip')).toHaveTextContent('Show display options')
})

it.each([false, true])('opens the current Display trigger after a keyboard focus and Space (phone %s)', async phone => {
  const user = userEvent.setup()
  const { trigger } = mount(phone, 'Display')
  await user.tab({ shift: true })
  expect(trigger).toHaveFocus()
  expect(screen.getByRole('tooltip')).toHaveTextContent('Show display options')
  await user.keyboard(' ')
  expect(screen.getByRole('dialog', { name: 'Display options' })).toBeVisible()
  expect(screen.queryByRole('tooltip')).toBeNull()
  await user.keyboard('{Escape}')
  await waitFor(() => expect(trigger).toHaveFocus())
})

it.each(['touch', 'pen'])('selects once from the phone property sheet on first %s input', async pointerType => {
  const { trigger, change } = mount(true, 'Priority')
  fireEvent.pointerDown(trigger, { pointerType })
  fireEvent.pointerUp(trigger, { pointerType })
  fireEvent.click(trigger)
  fireEvent.click(screen.getByRole('option', { name: 'High' }))
  expect(change).toHaveBeenCalledExactlyOnceWith('2')
  expect(trigger).toHaveAttribute('aria-expanded', 'false')
})
