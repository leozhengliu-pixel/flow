import userEvent from '@testing-library/user-event'
import { stubEditorEnvironment } from '@/test/mention-host-harness'
import { act, render, renderHook, screen } from '@testing-library/react'
import type { ReactNode } from 'react'
import { describe, expect, it, vi } from 'vitest'
import { OPEN_FLOATING_AGENT_EVENT } from '@/components/agent/agent-floating-request'
import { CREATE_ISSUE_INLINE_EVENT, type InlineIssueRequest } from '@/components/editor/selection-issue'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap } from '@/test/fixtures'
import type { Issue } from '@/types/flow'
import { useDescriptionSelectionActions } from './description-selection-actions'

vi.mock('@/lib/toast', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

describe('issue description selection actions', () => {
  it('keeps later typing on the selected text when the first comment finishes', async ({ onTestFinished }) => {
    stubEditorEnvironment()
    onTestFinished(() => { vi.unstubAllGlobals() })
    const data = makeBootstrap()
    const selection = { from: 1, to: 5, text: 'Note' }
    let finish!: () => void
    const comment = vi.fn().mockImplementationOnce(() => new Promise<void>(done => { finish = done })).mockResolvedValue(undefined)
    function Description() {
      const { actions, panels } = useDescriptionSelectionActions(data.issues[0], data, comment)
      return <><button onClick={() => actions.onComment?.(selection)}>Comment</button>{panels}</>
    }
    const user = userEvent.setup()
    render(<I18nProvider><Description/></I18nProvider>)
    await user.click(screen.getByText('Comment'))
    const editor = await screen.findByRole('textbox', { name: 'Add a comment…' })
    const send = () => user.click(screen.getByLabelText('Submit comment'))
    await user.type(editor, 'First')
    await send()
    expect(comment.mock.calls[0][0]).toBe('First')
    await user.type(editor, 'Second')
    expect(editor).toHaveTextContent('Second')
    await act(async () => finish())
    expect(editor).toBeVisible()
    expect(editor).toHaveTextContent('Second')
    await send()
    expect(comment.mock.calls[1][0]).toBe('Second')
    expect(comment.mock.calls[1][1].selection).toMatchObject(selection)
    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('makes a sub-issue in place (no New issue dialog) and asks the floating chat with the issue as context', () => {
    const data = makeBootstrap()
    const issue = { ...data.issues[0], project: { id: 'project-2', name: 'Beta' } } as Issue
    const wrapper = ({ children }: { children: ReactNode }) => <I18nProvider>{children}</I18nProvider>
    const { result } = renderHook(() => useDescriptionSelectionActions(issue, data, vi.fn()), { wrapper })
    const creates: InlineIssueRequest['input'][] = []
    const chats: unknown[] = []
    const onCreate = (event: Event) => {
      const detail = (event as CustomEvent<InlineIssueRequest>).detail
      creates.push(detail.input)
      detail.result = Promise.resolve({ ...issue, id: 'issue-new', title: detail.input.title } as Issue)
    }
    const onChat = (event: Event) => chats.push((event as CustomEvent).detail)
    window.addEventListener(CREATE_ISSUE_INLINE_EVENT, onCreate)
    window.addEventListener(OPEN_FLOATING_AGENT_EVENT, onChat)
    result.current.actions.onCreateIssue?.({ text: 'Title line\nBody line', from: 1, to: 20 })
    result.current.actions.onAskAgent?.({ text: 'Body line', from: 12, to: 21 })
    window.removeEventListener(CREATE_ISSUE_INLINE_EVENT, onCreate)
    window.removeEventListener(OPEN_FLOATING_AGENT_EVENT, onChat)
    expect(creates).toEqual([expect.objectContaining({ title: 'Title line', description: 'Body line', teamId: issue.team.id, projectId: 'project-2', parentId: issue.id })])
    expect(chats).toEqual([{ quote: 'Body line', issueId: issue.id }])
  })
})
