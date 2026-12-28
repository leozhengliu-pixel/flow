import { fireEvent, render, screen } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from './i18n'

it.each(['Enter', 'ArrowUp', 'ArrowDown', 'ArrowLeft', 'ArrowRight', 'Tab', 'Escape', '1', 'Backspace'])(
  'leaves %s to composition in text fields and editors', key => {
    const shortcut = vi.fn()
    render(<I18nProvider><div onKeyDownCapture={shortcut}>
      <input/><textarea/><div contentEditable suppressContentEditableWarning><span>文</span></div>
      <button>Action</button>
    </div></I18nProvider>)
    for (const field of [...screen.getAllByRole('textbox'), screen.getByText('文')]) {
      shortcut.mockClear()
      expect(fireEvent.keyDown(field, { key, isComposing: true })).toBe(true)
      fireEvent.compositionStart(field)
      expect(fireEvent.keyDown(field, { key, keyCode: 229 })).toBe(true)
      fireEvent.compositionEnd(field)
      expect(fireEvent.keyDown(field, { key, keyCode: 229 })).toBe(true)
      expect(shortcut).not.toHaveBeenCalled()
      fireEvent.keyDown(field, { key, keyCode: 229 })
      expect(shortcut).toHaveBeenCalledOnce()
      shortcut.mockClear()
      fireEvent.keyDown(field, { key })
      expect(shortcut).toHaveBeenCalledOnce()
    }
    shortcut.mockClear()
    fireEvent.keyDown(screen.getByRole('button'), { key, isComposing: true })
    expect(shortcut).toHaveBeenCalledOnce()
  },
)

it('protects composition before window shortcuts and releases the listener on unmount', () => {
  const view = render(<I18nProvider><input/></I18nProvider>)
  const shortcut = vi.fn()
  window.addEventListener('keydown', shortcut, true)
  try {
    const input = screen.getByRole('textbox')
    fireEvent.keyDown(input, { key: 'Escape', isComposing: true })
    expect(shortcut).not.toHaveBeenCalled()
    fireEvent.keyDown(input, { key: 'a', isComposing: true })
    expect(shortcut).toHaveBeenCalledOnce()
    view.unmount()
    render(<input/>)
    fireEvent.keyDown(screen.getByRole('textbox'), { key: 'Escape', isComposing: true })
    expect(shortcut).toHaveBeenCalledTimes(2)
  } finally {
    window.removeEventListener('keydown', shortcut, true)
  }
})

it('leaves 229 keys outside a composition to the field, as phone keyboards send them', async () => {
  const shortcut = vi.fn()
  render(<I18nProvider><div onKeyDown={shortcut}><input aria-label="A"/><input aria-label="B"/></div></I18nProvider>)
  const [a, b] = screen.getAllByRole('textbox')
  for (const key of ['Enter', 'Backspace', 'ArrowDown']) fireEvent.keyDown(a, { key, keyCode: 229 })
  expect(shortcut).toHaveBeenCalledTimes(3)
  fireEvent.compositionStart(a)
  fireEvent.compositionEnd(a)
  fireEvent.keyDown(b, { key: 'Enter', keyCode: 229 })
  expect(shortcut).toHaveBeenCalledTimes(4)
  fireEvent.compositionStart(a)
  fireEvent.compositionEnd(a)
  await new Promise(resolve => setTimeout(resolve, 80))
  fireEvent.keyDown(a, { key: 'Enter', keyCode: 229 })
  expect(shortcut).toHaveBeenCalledTimes(5)
})

it('keeps only start and keydown while idle and clears an interrupted composition', () => {
  const add = vi.spyOn(window, 'addEventListener'), remove = vi.spyOn(window, 'removeEventListener')
  const shortcut = vi.fn()
  try {
    const view = render(<I18nProvider><input onKeyDown={shortcut}/></I18nProvider>)
    const field = screen.getByRole('textbox')
    const count = () => add.mock.calls.filter(([type, listener, capture], i) =>
      capture === true && ['compositionstart', 'compositionend', 'focusout', 'keydown'].includes(type)
      && !remove.mock.calls.some(([name, fn], j) => name === type && listener === fn
        && remove.mock.invocationCallOrder[j] > add.mock.invocationCallOrder[i])).length
    expect(count()).toBe(2)
    fireEvent.compositionStart(field)
    expect(count()).toBe(4)
    fireEvent.focusOut(field)
    fireEvent.keyDown(field, { key: 'Enter', keyCode: 229 })
    expect(shortcut).toHaveBeenCalledOnce()
    expect(count()).toBe(2)
    fireEvent.compositionStart(field)
    expect(count()).toBe(4)
    fireEvent.compositionEnd(field)
    expect(count()).toBe(2)
    view.unmount()
    expect(count()).toBe(0)
  } finally { add.mockRestore(); remove.mockRestore() }
})

it('passes a 229 Enter after a quick refocus of the composing field', () => {
  const key = vi.fn()
  render(<I18nProvider><input onKeyDown={key}/></I18nProvider>)
  const field = screen.getByRole('textbox')
  field.focus()
  fireEvent.compositionStart(field)
  fireEvent.compositionEnd(field)
  field.blur()
  field.focus()
  fireEvent.keyDown(field, { key: 'Enter', keyCode: 229 })
  expect(key).toHaveBeenCalledOnce()
})
