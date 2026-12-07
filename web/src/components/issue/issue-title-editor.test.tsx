import { render, screen } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import type { Editor } from '@tiptap/react'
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
