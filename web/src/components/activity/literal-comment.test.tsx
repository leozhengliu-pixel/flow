import { Editor } from '@tiptap/core'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { mentionFixture, mentionUrls } from '@/components/editor/mentions/mention-fixtures'
import { MentionShell, stubEditorEnvironment } from '@/test/mention-host-harness'
import { ActivityComment, RichComment } from './rich-comment'

const literal = [
  'Plain', 'two words', '123', 'A1 B2', 'Done.', 'Done. Next step?', 'Yes, please.', "It's ready.",
  'Are we there yet?', 'Really?!', '(looks good)', '[draft]', 'Check [these] first.', 'The [draft] (revised)',
  'We’re ready.', '“Welcome!”', 'Two  spaces.', 'a   b', 'Wait... What?', 'No problem!',
  '中文', '中文，没问题。', '東京です。', '日本語？', '안녕하세요!', '你好，world!', '会議（予定）',
  'مرحبا', 'مرحبا بالعالم؟', 'שלום עולם', 'עברית 123', 'النسخة الثانية.', 'מוכן?',
  'mañana', 'café', 'Cafe\u0301', 'Привет, мир!', 'Είναι έτοιμο?', 'हिन्दी', 'สวัสดี',
  '✅', 'Done ✅', '🎉🎉', 'Looks good 👍🏾', 'Hi 👩‍💻!', '🇫🇷', '❤️', 'A — B',
  'One. Two.', 'Revision 2. Approved!', 'Version 42.', 'Ready [today]?', 'He said “yes.”', '(Great.)', '[Approved.]', 'Hello (again).',
  'Launch plan', 'Project one', 'Discussion entry 150 on the project schedule and current estimates. Can we review it again, please?',
  'The meeting is over. We can go now.', 'Review, revise, repeat.', 'This is fine…', 'See you tomorrow.',
  'One paragraph.\n\nAnother one!', 'First\n\nSecond\n\nThird', 'a\n\n\n\nb',
]
const rich = [
  'example.org', 'Visit example.com.', 'www.example.org', 'a@example.org', 'https://example.org',
  'mailto:a@example.org', 'ftp://example.org', '127.0.0.1', 'TST-1', '(a2-12)', 'see tst-12.', '@Viewer',
  mentionUrls.project, mentionUrls.document, '[Launch plan](/workspace/document/plan-abc)', '[name](local)',
  '![image](local)', '[ref]: link', '**bold**', '_em_', '~~strike~~', '`code`', '<b>html</b>', 'a &amp; b',
  'a\\*b', '\\[escaped]', '1.', '1. item', '2) item', 'a. first', 'aa) nested', 'iii. third', '- item', '* item',
  '+ item', '---', '> quote', '# title', '[] todo', '[ ] todo', '[x] done', '- [x] done', 'smile :) now',
  'a\nb', 'a  \nb', 'a\r\nb', 'a\tb', '    indented', 'first\n\n## next',
]

function doc(...paragraphs: string[]) {
  return { type: 'doc', content: paragraphs.map(text => text
    ? { type: 'paragraph', content: [{ type: 'text', text }] }
    : { type: 'paragraph' }) }
}

it.each(['body', 'data'])('matches the full mounted RichComment DOM for %s and skips only literal editors', source => {
  for (const text of [...literal, ...rich]) {
    const props = source === 'body' ? { body: text } : { body: 'Ignored projection', data: doc(...text.split('\n\n')) }
    // Only a mounted editor needs the additional timeline host.
    const editor = <RichComment {...props} immediate/>
    const view = render(<><section><ActivityComment {...props}/></section><section>{rich.includes(text) ? <div>{editor}</div> : editor}</section></>)
    const [actual, reference] = view.container.children
    expect.soft(actual.isEqualNode(reference), JSON.stringify(text)).toBe(true)
    expect.soft('editor' in actual.querySelector('.ProseMirror')!, JSON.stringify(text)).toBe(rich.includes(text))
    view.unmount()
  }
})

it('renders all saved paragraphs, including empty paragraphs, without mounting editors', () => {
  const mounts = vi.spyOn(Editor.prototype, 'mount')
  try {
    const data = doc('', 'First sentence. Next one?', '', 'Last.', '')
    const { container } = render(<>{Array.from({ length: 100 }, (_, i) => <ActivityComment key={i} body="Other" data={data}/>)}</>)
    expect(container.querySelectorAll('p')).toHaveLength(500)
    expect(container.querySelectorAll('p > br.ProseMirror-trailingBreak')).toHaveLength(300)
    expect(mounts).not.toHaveBeenCalled()
  } finally { mounts.mockRestore() }
})

it('keeps marks, attributes, selection quotes and references on the editor path after an update', async () => {
  stubEditorEnvironment()
  try {
    const workspace = mentionFixture()
    const show = (data: Record<string, unknown>) => <MentionShell data={workspace}><ActivityComment body="Same" data={data}/></MentionShell>
    const saved = { ...doc('Same'), attrs: {}, marks: [] }
    const view = render(show(saved))
    const mounted = () => 'editor' in view.container.querySelector('.ProseMirror')!
    expect(mounted()).toBe(false)
    view.rerender(show({ ...saved, selection: { text: 'Excerpt' } }))
    expect(screen.getByRole('button', { name: 'Excerpt' })).toBeVisible()
    view.rerender(show(saved))
    expect(mounted()).toBe(false)
    view.rerender(show({ type: 'doc', content: [{ ...saved.content[0], attrs: { textAlign: 'center' } }] }))
    expect(mounted()).toBe(true)
    view.rerender(show(saved))
    const marked = { type: 'text', text: 'Same', marks: [{ type: 'bold' }] }
    view.rerender(show({ type: 'doc', content: [{ type: 'paragraph', content: [marked] }] }))
    expect(view.container.querySelector('strong')).toHaveTextContent('Same')
    view.rerender(show(saved))
    const link = { ...marked, marks: [{ type: 'link', attrs: { href: mentionUrls.document } }] }
    view.rerender(show({ type: 'doc', content: [{ type: 'paragraph', content: [link] }] }))
    expect(screen.getByRole('link', { name: 'Same' })).toHaveAttribute('href', mentionUrls.document)
    view.rerender(show(saved))
    view.rerender(show(doc('TST-1 and @Viewer')))
    await waitFor(() => expect(view.container.querySelectorAll('[data-mention-kind]')).toHaveLength(2))
    view.rerender(show(saved))
    expect(mounted()).toBe(false)
    expect(view.container).toHaveTextContent('Same')
  } finally { vi.unstubAllGlobals() }
})

it.each([0, 2])('copies the same text and marked clipboard HTML through paragraph %i', last => {
  const data = doc('First.', '', 'Last.')
  const { container } = render(<><ActivityComment body="First." data={data}/><RichComment body="First." data={data} immediate/></>)
  const copy = (root: Element) => {
    const paragraphs = root.querySelectorAll('p')
    const range = document.createRange()
    range.setStart(paragraphs[0].firstChild!, 1)
    range.setEnd(paragraphs[last].firstChild!, 4)
    const selection = document.getSelection()!
    selection.removeAllRanges()
    selection.addRange(range)
    const editor = (root as HTMLElement & { editor?: Editor }).editor
    editor?.commands.setTextSelection({ from: 2, to: last ? 15 : 5 })
    const board = new Map<string, string>()
    const event = new Event('copy', { bubbles: true, cancelable: true })
    Object.defineProperty(event, 'clipboardData', { value: {
      setData: board.set.bind(board), getData: board.get.bind(board), clearData: board.clear.bind(board),
    } })
    paragraphs[0].dispatchEvent(event)
    selection.removeAllRanges()
    return board
  }
  const [actual, reference] = container.querySelectorAll('.ProseMirror')
  const expected = copy(reference)
  expect(expected.get('text/plain')).toBe(last ? 'irst.\n\n\n\nLast' : 'irs')
  expect(expected.get('text/html')).toContain('data-flow-doc')
  expect(copy(actual)).toEqual(expected)
})

it('checks joined text and every paragraph before using the literal view', () => {
  const split = (...parts: string[]) => ({ type: 'paragraph', content: parts.map(text => ({ type: 'text', text })) })
  const show = (...parts: string[]) => <ActivityComment body="Projection." data={{ type: 'doc', content: [split('Plain.'), split(...parts)] }}/>
  const view = render(show('Split', ' sentence.'))
  expect(view.container.querySelectorAll('p')[1].childNodes).toHaveLength(1)
  expect(view.container).toHaveTextContent('Split sentence.')
  expect(view.container.querySelector('.ProseMirror')).not.toHaveProperty('editor')
  for (const pair of [['TST', '-1'], ['example.', 'org'], ['[text]', '(link)']]) {
    view.rerender(show(...pair))
    expect(view.container.querySelector('.ProseMirror')).toHaveProperty('editor')
    view.rerender(show('Plain.'))
  }
})

it('uses one host around the plain document for both text and saved paragraphs', () => {
  const { container } = render(<><ActivityComment body="Plain"/><ActivityComment body="" data={doc('Update')}/></>)
  expect(container.querySelectorAll(':scope > div > [role=document] > p')).toHaveLength(2)
})

it.each([
  ['First.', 'Last.'], ['مرحبا بالعالم؟', 'التالي.'],
])('selects just the triple-clicked paragraph and copies its marked HTML for %s', (first, last) => {
  for (const props of [{ body: first + '\n\n' + last }, { body: '', data: doc(first, '', last) }]) {
    const view = render(<ActivityComment {...props}/>)
    const selection = document.getSelection()!
    const paragraphs = view.container.querySelectorAll('p')
    for (const p of paragraphs) {
      const click = { button: 0, detail: 3 }
      expect(fireEvent.mouseDown(p, click)).toBe(true)
      // Simulate the browser selecting through the following paragraph boundary.
      const start = p.textContent ? p.firstChild! : p
      const next = p.nextElementSibling
      selection.setBaseAndExtent(start, 0, next ?? start, next ? 0 : p.textContent.length)
      fireEvent.mouseUp(p, click)
      fireEvent.click(p, click)
      expect(selection.toString()).toBe(p.textContent)
      expect(selection.focusNode).toBe(start)
      expect(selection.focusOffset).toBe(p.textContent.length)
      const board = new Map<string, string>()
      const taken = !fireEvent.copy(p, { clipboardData: { setData: board.set.bind(board) } })
      expect(taken).toBe(Boolean(p.textContent))
      if (taken) {
        expect(board.get('text/plain')).toBe(p.textContent)
        expect(board.get('text/html')).toBe(`<span data-flow-doc=""></span><p data-pm-slice="1 1 []">${p.textContent}</p>`)
      }
    }
    selection.removeAllRanges()
    view.unmount()
  }
})

it.each([{ body: 'Last.' }, { body: '', data: doc('First.', 'Last.') }])('copies only the final paragraph before a reply for %j', props => {
  const { container } = render(<><ActivityComment {...props}/><article><span>TE</span></article></>)
  const last = container.querySelector('p:last-child')!
  const selection = document.getSelection()!
  const click = { button: 0, detail: 3 }
  fireEvent.mouseDown(last, click)
  // The browser can end the paragraph selection at the start of the next avatar.
  selection.setBaseAndExtent(last.firstChild!, 0, container.querySelector('article span')!, 0)
  fireEvent.mouseUp(last, click)
  const board = new Map<string, string>()
  fireEvent.copy(last, { clipboardData: { setData: board.set.bind(board) } })
  expect(board.get('text/plain')).toBe('Last.')
  expect(board.get('text/html')).toBe('<span data-flow-doc=""></span><p data-pm-slice="1 1 []">Last.</p>')
  selection.removeAllRanges()
})

it.each([false, true])('keeps the browser selection through a triple-click drag (backwards %s)', backwards => {
  const { container } = render(<ActivityComment body={'First.\n\nMiddle.\n\nLast.'}/>)
  const [first, , last] = container.querySelectorAll('p')
  const [start, end] = backwards ? [last, first] : [first, last]
  const selection = document.getSelection()!
  const click = { button: 0, detail: 3 }
  expect(fireEvent.mouseDown(start, click)).toBe(true)
  fireEvent.mouseMove(end, { buttons: 1 })
  selection.setBaseAndExtent(start.firstChild!, backwards ? start.textContent.length : 0,
    end.firstChild!, backwards ? 0 : end.textContent.length)
  fireEvent.mouseUp(end, click)
  fireEvent.click(start.parentElement!, click)
  expect(selection.anchorNode).toBe(start.firstChild)
  expect(selection.focusNode).toBe(end.firstChild)
  const board = new Map<string, string>()
  fireEvent.copy(start, { clipboardData: { setData: board.set.bind(board) } })
  expect(board.get('text/plain')).toBe('First.\n\nMiddle.\n\nLast.')
  selection.removeAllRanges()
})

it.each(['drag', 'partial', 'right click'])('leaves the native paragraph endpoint alone after a %s', action => {
  const { container } = render(<ActivityComment body={'First.\n\nLast.'}/>)
  const [first, last] = container.querySelectorAll('p')
  const selection = document.getSelection()!
  const click = { button: action === 'right click' ? 2 : 0, detail: 3 }
  expect(fireEvent.mouseDown(first, click)).toBe(true)
  if (action === 'drag') fireEvent.mouseMove(first, { buttons: 1, clientX: 20 })
  const offset = action === 'partial' ? 2 : 0
  selection.setBaseAndExtent(first.firstChild!, 0, last.firstChild!, offset)
  fireEvent.mouseUp(first, click)
  expect(selection.focusNode).toBe(last.firstChild)
  expect(selection.focusOffset).toBe(offset)
  selection.removeAllRanges()
})

it('releases both triple-click listeners on window blur before unmount', () => {
  const { container, unmount } = render(<ActivityComment body={'First.\n\nLast.'}/>)
  const listen = vi.spyOn(document, 'addEventListener')
  try {
    fireEvent.mouseDown(container.querySelector('p')!, { button: 0, detail: 3 })
    const signals = listen.mock.calls.flatMap(([type, , options]) =>
      (type === 'mouseup' || type === 'mousemove') && typeof options === 'object' && options.capture ? [options.signal] : [])
    expect(signals.map(signal => signal?.aborted)).toEqual([false, false])
    fireEvent.blur(window)
    expect(signals.map(signal => signal?.aborted)).toEqual([true, true])
    unmount()
  } finally {
    listen.mockRestore()
    fireEvent.mouseUp(document)
  }
})

it('leaves word-only body selection and copying to the browser', () => {
  const { container } = render(<ActivityComment body="Simple words"/>)
  const p = container.querySelector('p')!
  const selection = document.getSelection()!
  selection.selectAllChildren(p)
  expect(fireEvent.mouseDown(p, { button: 0, detail: 3 })).toBe(true)
  expect(fireEvent.copy(p, { clipboardData: { setData: vi.fn() } })).toBe(true)
  selection.removeAllRanges()
})
