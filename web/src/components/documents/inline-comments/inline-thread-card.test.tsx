import { Editor } from '@tiptap/core'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { editorViewport } from '@/test/editor-viewport'
import { teammate, viewer } from '@/test/fixtures'
import { MentionShell, stubEditorEnvironment } from '@/test/mention-host-harness'
import { mentionFixture } from '@/components/editor/mentions/mention-fixtures'
import { InlineThreadCard } from './inline-thread-card'

it('opens nearby comments once and preserves the reply while reading a long thread', async () => {
  const show = editorViewport()
  stubEditorEnvironment()
  const [root, ...replies] = Array.from({ length: 50 }, (_, i) => ({
    id: String(i), user: teammate, version: 1, createdAt: new Date().toISOString(), body: `**Note ${i}**`, reactions: {},
  }))
  const actions = {
    reply: vi.fn(), edit: vi.fn(), remove: vi.fn(), react: vi.fn(), resolve: vi.fn(),
    toggleThreadSubscription: vi.fn(), copyLink: vi.fn(), newIssue: vi.fn(),
  }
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
