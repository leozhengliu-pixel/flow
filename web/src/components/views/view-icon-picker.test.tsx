import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'

import { ViewIconPicker } from './view-icon-picker'

describe('ViewIconPicker', () => {
  it('opens the reference app compact palette and changes the selected icon', async () => {
    const user = userEvent.setup()
    const onChange = vi.fn()
    render(<I18nProvider><ViewIconPicker ariaLabel="Document icon" color="#8b8b90" icon="Page" onChange={onChange}/></I18nProvider>)

    await user.click(screen.getByRole('button', { name: 'Document icon' }))
    expect(screen.getByRole('tab', { name: 'Icons' })).toHaveAttribute('aria-selected', 'true')
    // #8b8b90 is not one of the nine swatches, so the colour row opens on the custom colour.
    expect(screen.getByRole('button', { name: 'Selected color #8b8b90' })).toBeVisible()
    expect(screen.getByRole('textbox', { name: 'HEX color' })).toHaveValue('#8b8b90')
    expect(screen.getByRole('textbox', { name: 'Search icons…' })).toBeVisible()

    await user.click(screen.getByRole('button', { name: 'Automation' }))
    expect(onChange).toHaveBeenCalledWith({ icon: 'Automation', color: '#8b8b90' })
  })

  it('keeps focus in icon search during composition', async () => {
    const user = userEvent.setup()
    render(<I18nProvider><ViewIconPicker ariaLabel="Document icon" color="#95a2b3" icon="Page" onChange={vi.fn()}/></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Document icon' }))
    const input = screen.getByRole('textbox', { name: 'Search icons…' })
    await user.type(input, 'Automation')
    fireEvent.keyDown(input, { key: 'ArrowDown', isComposing: true })
    expect(input).toHaveFocus()
    fireEvent.keyDown(input, { key: 'ArrowDown' })
    expect(screen.getByRole('button', { name: 'Automation' })).toHaveFocus()
  })

  it('expands the custom color editor from the rainbow swatch', async () => {
    const user = userEvent.setup()
    render(<I18nProvider><ViewIconPicker ariaLabel="Document icon" color="#95a2b3" icon="Page" onChange={vi.fn()}/></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Document icon' }))
    expect(screen.getByRole('radio', { name: 'Dark Grey' })).toHaveAttribute('aria-checked', 'true')
    await user.click(screen.getByRole('button', { name: 'Set custom color' }))
    expect(screen.getByRole('textbox', { name: 'HEX color' })).toBeVisible()
  })

  it('keeps the swatch row fixed, moves the ✓ and saves the colour at once', async () => {
    const user = userEvent.setup()
    const onChange = vi.fn()
    const { rerender } = render(<I18nProvider><ViewIconPicker ariaLabel="Project icon" color="#eb5757" icon="Project" onChange={onChange}/></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Project icon' }))
    const names = () => screen.getAllByRole('radio').map(swatch => swatch.getAttribute('aria-label'))
    expect(names()).toEqual(['Grey', 'Dark Grey', 'Purple', 'Teal', 'Green', 'Yellow', 'Orange', 'Pink', 'Red'])
    await user.click(screen.getByRole('radio', { name: 'Yellow' }))
    expect(onChange).toHaveBeenCalledWith({ icon: 'Project', color: '#f2c94c' })
    rerender(<I18nProvider><ViewIconPicker ariaLabel="Project icon" color="#f2c94c" icon="Project" onChange={onChange}/></I18nProvider>)
    expect(names()).toEqual(['Grey', 'Dark Grey', 'Purple', 'Teal', 'Green', 'Yellow', 'Orange', 'Pink', 'Red'])
    expect(screen.getByRole('radio', { name: 'Yellow' })).toHaveAttribute('aria-checked', 'true')
    expect(screen.getByRole('radio', { name: 'Red' })).toHaveAttribute('aria-checked', 'false')
    expect(screen.getByRole('textbox', { name: 'Search icons…' })).toBeVisible()
  })
})

it('restores the original color when a HEX preview ends at the starting value', async () => {
  const user = userEvent.setup(), onChange = vi.fn()
  render(<I18nProvider><ViewIconPicker color="#112233" icon="Page" onChange={onChange}/></I18nProvider>)
  await user.click(screen.getByRole('button', { name: 'Choose icon' }))
  await waitFor(() => expect(screen.getByLabelText('Search icons…')).toHaveFocus())
  const hex = screen.getByLabelText('HEX color')
  await user.clear(hex)
  await user.keyboard('#abcdef')
  await user.clear(hex)
  await user.keyboard('#123{Enter}')
  await user.tab()
  expect(onChange).not.toHaveBeenCalled()
  await user.click(screen.getByRole('button', { name: 'Rocket' }))
  expect(onChange).toHaveBeenCalledExactlyOnceWith({ icon: 'Rocket', color: '#112233' })
})

it.each([true, false])('keeps typed HEX digits through incoming colors, complete %s', async complete => {
  const user = userEvent.setup(), onChange = vi.fn()
  const page = (color: string) => <I18nProvider><ViewIconPicker color={color} icon="Page" onChange={onChange}/></I18nProvider>
  const { rerender } = render(page('#123456'))
  await user.click(screen.getByRole('button', { name: 'Choose icon' }))
  const hex = screen.getByLabelText('HEX color')
  await waitFor(() => expect(screen.getByLabelText('Search icons…')).toHaveFocus())
  await user.clear(hex)
  await user.keyboard(complete ? '#ab' : '#abcd12{Backspace}{Backspace}{Backspace}{Backspace}')
  expect(hex).toHaveValue('#ab')
  rerender(page('#654321'))
  expect(hex).toHaveFocus()
  expect(hex).toHaveValue('#ab')
  expect(onChange).not.toHaveBeenCalled()
  if (complete) await user.keyboard('cdef{Enter}')
  await user.tab()
  expect(hex).toHaveValue(complete ? '#abcdef' : '#654321')
  if (complete) expect(onChange).toHaveBeenCalledExactlyOnceWith({ icon: 'Page', color: '#abcdef' })
  else expect(onChange).not.toHaveBeenCalled()
})

it.each(['pointercancel', 'lostpointercapture', 'pointerup'])('ends a color drag once on %s', async end => {
  const user = userEvent.setup(), onChange = vi.fn()
  const page = (color: string) => <I18nProvider><ViewIconPicker color={color} icon="Page" onChange={onChange}/></I18nProvider>
  const { rerender } = render(page('#123456'))
  await user.click(screen.getByRole('button', { name: 'Choose icon' }))
  await waitFor(() => expect(screen.getByLabelText('Search icons…')).toHaveFocus())
  const hex = screen.getByLabelText('HEX color') as HTMLInputElement
  const pad = screen.getByLabelText('Saturation and brightness')
  vi.spyOn(pad, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, 0, 100, 100))
  const pointer = { pointerId: 1, clientX: 50, clientY: 30, bubbles: true }
  if (end === 'pointerup') await user.click(hex)
  fireEvent.pointerDown(pad, pointer)
  const preview = hex.value
  expect(preview).not.toBe('#123456')
  rerender(page('#654321'))
  if (end === 'pointerup') fireEvent.blur(hex)
  expect(onChange).not.toHaveBeenCalled()
  fireEvent(pad, new PointerEvent(end, pointer))
  fireEvent.lostPointerCapture(pad, pointer)
  await user.click(hex)
  await user.tab()
  const color = end === 'pointerup' ? preview : '#654321'
  expect(hex).toHaveValue(color)
  if (end === 'pointerup') expect(onChange).toHaveBeenCalledExactlyOnceWith({ icon: 'Page', color })
  else expect(onChange).not.toHaveBeenCalled()
  await user.click(screen.getByRole('button', { name: 'Rocket' }))
  expect(onChange).toHaveBeenLastCalledWith({ icon: 'Rocket', color })
})
