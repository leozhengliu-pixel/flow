import { act, fireEvent, render, screen } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import type { Editor } from '@tiptap/react'
import { stubEditorEnvironment } from '@/test/mention-host-harness'
import { I18nProvider } from '@/i18n/i18n'
import { IssueTitleEditor } from './issue-title-editor'

it('uses the new title when TipTap replaces an editor that was destroyed while hidden', async () => {
  const editorRef = vi.fn<(editor: Editor | null) => void>()
  const onChange = vi.fn()
  const view = (value: string) => <I18nProvider><IssueTitleEditor value={value} onChange={onChange} editorRef={editorRef}/></I18nProvider>
  const { rerender } = render(view('Original title'))
  expect(await screen.findByLabelText('Issue title')).toHaveTextContent('Original title')
  const editor = editorRef.mock.lastCall?.[0]
  expect(editor).toBeTruthy()
  editor!.destroy()
  rerender(view('Updated title'))
  expect(await screen.findByLabelText('Issue title')).toHaveTextContent('Updated title')
  expect(onChange).not.toHaveBeenCalled()
})

it.for(['confirmed', 'idle', 'on blur', 'after undo'])('keeps title history local to the current text (%s)', async (scenario, { onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const editorRef = vi.fn<(editor: Editor | null) => void>()
  const onChange = vi.fn()
  const view = (value: string) => <I18nProvider><IssueTitleEditor value={value} onChange={onChange} editorRef={editorRef}/></I18nProvider>
  const { rerender } = render(view('Original'))
  const box = await screen.findByLabelText('Issue title')
  const editor = editorRef.mock.lastCall![0]!
  act(() => { box.focus(); editor.chain().selectAll().insertContent('Mine').run(); box.blur() })
  expect(onChange).toHaveBeenCalledExactlyOnceWith('Mine')
  rerender(view('Mine'))
  if (scenario === 'confirmed') {
    act(() => { box.focus(); editor.commands.undo() })
    expect(box).toHaveTextContent('Original')
    expect(onChange).toHaveBeenLastCalledWith('Original')
    return
  }
  if (scenario === 'after undo') {
    act(() => { box.focus(); editor.commands.undo(); box.blur() })
    rerender(view('Original'))
  }
  onChange.mockClear()
  if (scenario === 'on blur') act(() => box.focus())
  rerender(view('Foreign'))
  if (scenario === 'on blur') {
    expect(box).toHaveTextContent('Mine')
    act(() => box.blur())
  }
  expect(box).toHaveTextContent('Foreign')
  act(() => { box.focus(); editor.commands.undo() })
  expect(box).toHaveTextContent('Foreign')
  act(() => { editor.commands.redo() })
  expect(box).toHaveTextContent('Foreign')
  expect(onChange).not.toHaveBeenCalled()
  act(() => { editor.chain().selectAll().insertContent('Next').run(); editor.commands.undo() })
  expect(box).toHaveTextContent('Foreign')
})

it('keeps Enter in the issue title during composition', async () => {
  const onEnter = vi.fn()
  render(<I18nProvider><IssueTitleEditor value="東京" onChange={vi.fn()} onEnter={onEnter}/></I18nProvider>)
  const title = await screen.findByLabelText('Issue title')
  fireEvent.keyDown(title, { key: 'Enter', keyCode: 229, isComposing: true })
  expect(onEnter).not.toHaveBeenCalled()
  fireEvent.keyDown(title, { key: 'Enter' })
  expect(onEnter).toHaveBeenCalledOnce()
})
