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
      expect(fireEvent.keyDown(field, { key, keyCode: 229 })).toBe(true)
      expect(shortcut).not.toHaveBeenCalled()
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
    fireEvent.keyDown(input, { key: 'Escape', keyCode: 229 })
    expect(shortcut).not.toHaveBeenCalled()
    fireEvent.keyDown(input, { key: 'a', isComposing: true })
    expect(shortcut).toHaveBeenCalledOnce()
    view.unmount()
    render(<input/>)
    fireEvent.keyDown(screen.getByRole('textbox'), { key: 'Escape', keyCode: 229 })
    expect(shortcut).toHaveBeenCalledTimes(2)
  } finally {
    window.removeEventListener('keydown', shortcut, true)
  }
})
