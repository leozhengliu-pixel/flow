import { I18nProvider } from '@/i18n/i18n'
import { Editor } from '@tiptap/core'
import { render, screen, waitFor } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { AgentRichText, MessageEditor } from './agent-rich-text'

it('renders ordinary sentences without mounting an editor and keeps numbered lists and links rich', async () => {
  const mounts = vi.spyOn(Editor.prototype, 'mount')
  try {
    const text = 'Updated the plan, as requested. What next?'
    const { rerender } = render(<AgentRichText content={text}/>)
    expect(screen.getByRole('document').textContent).toBe(text)
    expect(mounts).toHaveBeenCalledTimes(0)
    rerender(<AgentRichText content="1. Review the plan."/>)
    expect(await screen.findByRole('listitem')).toHaveTextContent('Review the plan.')
    rerender(<AgentRichText content="Visit www.example.com."/>)
    expect(await screen.findByRole('link')).toHaveTextContent('www.example.com')
  } finally { mounts.mockRestore() }
})

it('keeps explicit email links, reference links and web links while leaving bare user emails as text', async () => {
  const content = 'Contact bare@example.com, [support](mailto:help@example.com), [mail][address] or [website](https://example.com).\n\n[address]: mailto:ref@example.com'
  const { rerender } = render(<AgentRichText autoLinkEmails={false} content={content}/>)
  await waitFor(() => expect(screen.getByRole('link', { name: 'support' })).toHaveAttribute('href', 'mailto:help@example.com'))
  expect(screen.getByRole('link', { name: 'mail' })).toHaveAttribute('href', 'mailto:ref@example.com')
  expect(screen.getByRole('link', { name: 'website' })).toHaveAttribute('href', 'https://example.com')
  expect(document.querySelector('a[href="mailto:bare@example.com"]')).toBeNull()
  rerender(<AgentRichText autoLinkEmails={false} content="[updated](mailto:new@example.com) plain@example.com"/>)
  await waitFor(() => expect(screen.getByRole('link', { name: 'updated' })).toHaveAttribute('href', 'mailto:new@example.com'))
  expect(document.querySelector('a[href="mailto:plain@example.com"]')).toBeNull()
})

it('renders literal text without an editor and switches to rich content as the message grows', async () => {
  const mounts = vi.spyOn(Editor.prototype, 'mount')
  try {
    const { rerender } = render(<AgentRichText content="Question 1"/>)
    expect(screen.getByRole('document')).toHaveTextContent('Question 1')
    expect(mounts).not.toHaveBeenCalled()
    rerender(<AgentRichText content="Question 1 **more**"/>)
    expect((await screen.findByText('more')).tagName).toBe('STRONG')
    expect(mounts).toHaveBeenCalledTimes(1)
  } finally { mounts.mockRestore() }
})

it('matches full Markdown list structure and selectable text across ordered markers', async () => {
  const markers = ['A', 'a', 'IV', 'ii', 'aa', 'OK', 'XII', 'Dr', 'Done', 'iV', 'xlIX', 'MMXXVI', '999', '١',
    ...Array.from('ABCDEFGHIJKLMNOPQRSTUVWXYZ', letter => letter + 'z')]
  const inputs = [...markers.map(marker => marker + '. Step'), 'A. Next', 'a. Test', '1. step', 'text\n', 'XII. Plan', 'Dr. Smith', 'A.', '1.', '2) step',
    'Done.  ', 'Done.\u00a0Now', 'שלום עולם!', 'مرحبا بك.', 'www.example.com', 'example.org', '@Ada', 'Ada', 'OK 👍',
    'What next?', 'Next, please.', 'Smith -- Jones', '(c) ...', '"quoted"', '1,234.56', 'ＴＥＳＴ！', 'A? B!', 'Thanks.']
  const view = render(<>{inputs.map(text => <section key={text}>
    <AgentRichText content={text}/><MessageEditor content={text} autoLinkEmails className="reference" ariaLabel="Reference"/>
  </section>)}</>)
  await waitFor(() => expect(view.container.querySelectorAll('.ProseMirror')).toHaveLength(2 * inputs.length))
  function structure(element: Element) {
    const range = document.createRange()
    range.selectNodeContents(element)
    return [element.textContent, range.toString(), [...element.querySelectorAll('p,ul,ol,li,a,strong,em,code,br')].map(node => [node.tagName, node.getAttribute('href')])]
  }
  view.container.querySelectorAll('section').forEach((section, index) => {
    const [actual, reference] = section.querySelectorAll('[role=document]')
    expect.soft(structure(actual), inputs[index]).toEqual(structure(reference))
  })
})

it('names both plain and formatted messages in Chinese', async ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  render(<I18nProvider><AgentRichText content="你好"/><AgentRichText content="**你好**"/></I18nProvider>)
  await screen.findByRole('strong')
  expect(screen.getAllByRole('document', { name: 'AI 消息' })).toHaveLength(2)
})
