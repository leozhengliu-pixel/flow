import { Editor } from '@tiptap/core'
import { render, screen, waitFor } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { AgentRichText } from './agent-rich-text'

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
