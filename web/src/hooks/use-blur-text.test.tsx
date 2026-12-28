import { I18nProvider } from '@/i18n/i18n'
import { act, fireEvent, render, screen } from '@testing-library/react'
import { expect, it, vi } from 'vitest'

import { useBlurText } from './use-blur-text'

function Field({ value, save }: { value: string; save: (next: string) => Promise<unknown> }) {
  return <input aria-label="Name" {...useBlurText(value, save)}/>
}

const leave = (field: HTMLElement, text?: string) => {
  fireEvent.focus(field)
  if (text !== undefined) fireEvent.change(field, { target: { value: text } })
  fireEvent.blur(field)
}

it('follows a teammate after two equal edits share one save', async () => {
  let finish = () => {}
  const save = vi.fn(() => new Promise<void>(resolve => { finish = resolve }))
  const view = render(<Field value="Start" save={save}/>)
  const field = screen.getByRole('textbox', { name: 'Name' })
  leave(field, 'Alpha')
  leave(field, 'Alpha ')
  expect(save).toHaveBeenCalledExactlyOnceWith('Alpha')
  view.rerender(<Field value="Alpha" save={save}/>)
  await act(async () => finish())
  expect(field).toHaveValue('Alpha')
  view.rerender(<Field value="Teammate" save={save}/>)
  expect(field).toHaveValue('Teammate')
  leave(field)
  expect(save).toHaveBeenCalledOnce()
})

it('keeps newer typing and retries a refused save that covered two edits', async () => {
  let refuse = () => {}
  const save = vi.fn(() => new Promise<void>((_, reject) => { refuse = () => reject(new Error('refused')) }))
  render(<Field value="Start" save={save}/>)
  const field = screen.getByRole('textbox', { name: 'Name' })
  leave(field, 'Alpha')
  leave(field, 'Alpha ')
  await act(async () => refuse())
  expect(field).toHaveValue('Alpha ')
  leave(field)
  expect(save).toHaveBeenCalledTimes(2)
  fireEvent.change(field, { target: { value: 'Alpha beta' } })
  await act(async () => refuse())
  expect(field).toHaveValue('Alpha beta')
})

it('keeps an inline rename focused during composition', async () => {
  const save = vi.fn().mockResolvedValue(undefined)
  function Rename() {
    return <textarea {...useBlurText('Start', save, { blurOnEnter: true, escape: 'cancel' })}/>
  }
  render(<I18nProvider><Rename/></I18nProvider>)
  const input = screen.getByRole('textbox')
  input.focus()
  fireEvent.change(input, { target: { value: '名前' } })
  fireEvent.keyDown(input, { key: 'Escape', keyCode: 229, isComposing: true })
  fireEvent.keyDown(input, { key: 'Enter', keyCode: 229, isComposing: true })
  expect(input).toHaveFocus()
  expect(input).toHaveValue('名前')
  expect(save).not.toHaveBeenCalled()
  await act(async () => { fireEvent.keyDown(input, { key: 'Enter' }) })
  expect(save).toHaveBeenCalledExactlyOnceWith('名前')
})
