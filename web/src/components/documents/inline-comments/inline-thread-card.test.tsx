import { Editor } from '@tiptap/core'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { editorViewport } from '@/test/editor-viewport'
import { teammate, viewer } from '@/test/fixtures'
import { MentionShell, stubEditorEnvironment } from '@/test/mention-host-harness'
import { mentionFixture } from '@/components/editor/mentions/mention-fixtures'
import { InlineThreadCard } from './inline-thread-card'

function threadActions() {
  return {
    reply: vi.fn(), edit: vi.fn(), remove: vi.fn(), react: vi.fn(), resolve: vi.fn(),
    toggleThreadSubscription: vi.fn(), copyLink: vi.fn(), newIssue: vi.fn(),
  }
}

it('keeps later typing in a document comment while an earlier edit saves', async ({ onTestFinished }) => {
  stubEditorEnvironment()
  onTestFinished(() => { vi.unstubAllGlobals() })
  const data = mentionFixture()
  const root = { id: 'root', user: viewer, version: 1, createdAt: new Date().toISOString(), body: 'Original', reactions: {} }
  const actions = threadActions()
  let finish!: () => void
  actions.edit.mockReturnValueOnce(new Promise<void>(resolve => { finish = resolve })).mockResolvedValue(undefined)
  const card = (comment: typeof root) => <MentionShell data={data}>
    <InlineThreadCard thread={{ root: comment, replies: [], anchorId: 'selection' }} viewer={viewer} users={data.users}
      active canComment canModerate={false} muted={false} actions={actions} onActivate={vi.fn()}/>
  </MentionShell>
  const { rerender } = render(card(root))
  await userEvent.click(screen.getByLabelText('Comment options'))
  await userEvent.click(await screen.findByRole('menuitem', { name: 'Edit' }))
  const box = await screen.findByRole('textbox', { name: 'Edit comment…' }) as HTMLElement & { editor: Editor }
  const send = within(box.closest<HTMLElement>('.composer')!).getByLabelText('Submit comment')
  act(() => { box.editor.commands.setContent('First') })
  fireEvent.click(send)
  expect(actions.edit).toHaveBeenCalledWith(root, 'First', expect.anything())
  act(() => { box.editor.commands.setContent('Later') })
  await act(async () => { finish() })
  const saved = { ...root, body: 'First', version: 2 }
  rerender(card(saved))
  expect(box).toBeInTheDocument()
  expect(box).toHaveTextContent('Later')
  fireEvent.click(send)
  expect(actions.edit).toHaveBeenLastCalledWith(saved, 'Later', expect.anything())
  await waitFor(() => expect(box).not.toBeInTheDocument())
})

it('opens nearby comments once and preserves the reply while reading a long thread', async () => {
  const show = editorViewport()
  stubEditorEnvironment()
  const [root, ...replies] = Array.from({ length: 50 }, (_, i) => ({
    id: String(i), user: teammate, version: 1, createdAt: new Date().toISOString(), body: `**Note ${i}**`, reactions: {},
  }))
  const actions = threadActions()
  const mounts = vi.spyOn(Editor.prototype, 'mount')
  try {
    const data = mentionFixture()
    render(<MentionShell data={data}>
      <InlineThreadCard thread={{ root, replies, anchorId: 'selection' }} viewer={viewer} users={data.users}
        active canComment canModerate={false} muted={false} actions={actions} onActivate={vi.fn()}/>
    </MentionShell>)
    const box = await screen.findByRole('textbox')
    expect(mounts).toHaveBeenCalledTimes(1)
    expect(screen.getByText('Note 49').tagName).toBe('STRONG')
    const reader = userEvent.setup()
    await reader.click(box)
    await reader.keyboard('unsent')
    const first = document.getElementById('comment-0')!
    const last = document.getElementById('comment-49')!
    show([first])
    show([last])
    show([first])
    expect(mounts).toHaveBeenCalledTimes(3)
    expect(last.querySelector('[role=document]')).toHaveAccessibleName('Comment')
    expect(box).toHaveFocus()
    expect(box).toHaveTextContent('unsent')
  } finally {
    mounts.mockRestore()
    vi.unstubAllGlobals()
  }
})
