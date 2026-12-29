import type { JSONContent } from '@tiptap/core'
import { render, screen, waitFor } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeIssue } from '@/test/fixtures'
import { stubEditorEnvironment } from '@/test/mention-host-harness'
import { IssueLoadingPreview } from '@/components/issue/issue-loading-preview'
import { ActivityComment } from './rich-comment'

const text = (text: string) => ({ type: 'text', text })
const paragraph = (value: string) => ({ type: 'paragraph', content: [text(value)] })
const table = { type: 'table', content: [{ type: 'tableRow', content: [
  { type: 'tableHeader', content: [paragraph('Heading')] },
  { type: 'tableCell', content: [paragraph('Value')] },
] }] }
const documentWith = (block: JSONContent) => ({ type: 'doc', content: [paragraph('Before'), block, paragraph('After')] })

it.each(['saved comment', 'issue loading preview'])('renders a read-only table and surrounding paragraphs in the %s', async surface => {
  const contentData = documentWith(table)
  const issue = makeIssue({ documentContent: { id: 'body', version: 1, content: '', contentState: '', contentData, updatedAt: '2026-09-02T00:00:00Z' } })
  const { container } = render(surface === 'saved comment'
    ? <ActivityComment body="" data={contentData}/>
    : <IssueLoadingPreview issue={issue} onBack={vi.fn()}/>, { wrapper: I18nProvider })
  const body = await screen.findByRole('document')
  expect(body).toHaveTextContent('BeforeHeadingValueAfter')
  expect(container.querySelector('.flow-table .tableWrapper th')).toHaveTextContent('Heading')
  expect(screen.getByRole('cell', { name: 'Value' })).toBeVisible()
  expect(body).toHaveAttribute('contenteditable', 'false')
  expect(body.querySelector('button')).toBeNull()
})

const item = { type: 'listItem', content: [paragraph('Item')] }
const blocks: [JSONContent, string][] = [
  [paragraph('Plain'), 'p:nth-child(2)'],
  [{ type: 'heading', attrs: { level: 2 }, content: [text('Title')] }, 'h2'],
  [{ type: 'blockquote', content: [paragraph('Quote')] }, 'blockquote p'],
  [{ type: 'bulletList', content: [item] }, 'ul li'],
  [{ type: 'orderedList', content: [item] }, 'ol li'],
  [{ type: 'taskList', content: [{ type: 'taskItem', content: [paragraph('Task')] }] }, 'li input'],
  [{ type: 'horizontalRule' }, 'hr'],
  [{ type: 'codeBlock', content: [text('Code')] }, 'pre code'],
  [{ type: 'details', content: [
    { type: 'detailsSummary', content: [text('Summary')] },
    { type: 'detailsContent', content: [paragraph('Details')] },
  ] }, '[data-type="detailsContent"] p'],
  [{ type: 'image', attrs: { src: '/chart.png' } }, 'img'],
  [{ type: 'file', attrs: { src: '/notes.txt', title: 'Notes' } }, '.description-file'],
  [{ type: 'video', attrs: { src: '/clip.mp4' } }, '.description-video-node'],
  [{ type: 'embed', attrs: { src: '/player', embedUrl: '/player', provider: 'player' } }, '[data-embed-provider]'],
  [{ type: 'mathBlock', content: [text('x^2')] }, '.math-block-source'],
  [{ type: 'callout', content: [paragraph('Note')] }, '[data-callout] p'],
  [{ type: 'diagram', attrs: { source: 'flowchart TD\nA-->B' } }, '.description-diagram-preview'],
]

it.each(blocks.map(([block, selector]) => ({ block, selector })))('keeps surrounding paragraphs in saved comments with $block.type', async ({ block, selector }) => {
  stubEditorEnvironment()
  try {
    const { container } = render(<ActivityComment body="" data={documentWith(block)}/>, { wrapper: I18nProvider })
    expect(container).toHaveTextContent(/^Before.*After$/s)
    await waitFor(() => expect(container.querySelector(selector)).toBeInTheDocument())
    expect(container.querySelector('.description-diagram button, .description-callout button')).toBeNull()
  } finally { vi.unstubAllGlobals() }
})
